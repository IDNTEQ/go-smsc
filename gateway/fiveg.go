package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/sbi"
	"github.com/idnteq/go-smsc/smpp"
)

// The 5G module makes go-smsc an SMS-GMSC and SMS-IWMSC of a 5G core with
// service based SMS (TS 23.540): it registers with the NRF, finds the nodes
// that serve a subscriber at the UDM, delivers MT SMS to an IP-SM-GW or SMSF
// (MtForwardSm) and takes MO SMS from them (MoForwardSm). To the router it is
// the next hop "5g", which answers after the delivery like a network gateway
// on SMPP (ss7-gateway): the same result codes, failure details, alerts and
// delivery reports, so retries, alerts and receipts work as for MAP.
// docs/5g.md describes it.

// MOHandler takes an MO deliver_sm and reports whether a client took it at
// once (Router.RouteMO).
type MOHandler func(d *smpp.Deliver) (delivered bool, err error)

// FiveG is the 5G service based SMS module.
type FiveG struct {
	cfg    FiveGConfig
	gmsc   sbi.Consumer
	iwmsc  sbi.Consumer
	client *sbi.Client
	tokens *sbi.TokenVerifier // of requests to the SBI server; nil without OAuth2
	nrf    *sbi.NRF
	pol    *DeliveryPolicy
	logger *zap.Logger
	m      *fiveGMetrics

	receipts smpp.DeliverHandler     // receipts go to the router
	mo       MOHandler               // MO goes to the router
	alert    atomic.Pointer[alertFn] // a handset is reachable again

	window   chan struct{}
	inflight [3]atomic.Int64 // by sbi.MTTarget
	seq      atomic.Uint64
	idPrefix string
	mr       atomic.Uint32

	disc  discoveryCache
	ids   idCache
	peers peerTable
	subs  eeSubscriptions
	nfs   []*nfRegistration

	nrfCheck [2]chan struct{}   // one per registration: ask the NRF now whether it knows us
	nrfStop  context.CancelFunc // ends the registration loops
	nrfWG    sync.WaitGroup

	server   *http.Server
	listener net.Listener
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	running  atomic.Bool
}

type alertFn func(*smpp.Alert)

// NewFiveG builds the module. NF instance ids missing from cfg are made once
// and kept in the store. receipts takes delivery receipts and mo the MO
// messages (both the router's). reg registers its metrics; nil does not.
func NewFiveG(cfg FiveGConfig, store *MessageStore, receipts smpp.DeliverHandler, mo MOHandler, reg prometheus.Registerer, logger *zap.Logger) (*FiveG, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !cfg.Enabled() {
		return nil, errors.New("5G module: GW_5G_SBI_ADDR is not set")
	}
	if err := cfg.instanceIDs(store); err != nil {
		return nil, err
	}
	verifier, err := cfg.tokenVerifier()
	if err != nil {
		return nil, err
	}
	clientTLS, err := cfg.clientTLS()
	if err != nil {
		return nil, err
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := &FiveG{
		cfg:      cfg,
		gmsc:     sbi.Consumer{NFType: sbi.NFTypeSMSGMSC, NFInstanceID: cfg.GMSCInstanceID},
		iwmsc:    sbi.Consumer{NFType: sbi.NFTypeSMSIWMSC, NFInstanceID: cfg.IWMSCInstanceID},
		client:   sbi.NewClient(sbi.ClientOptions{TLS: clientTLS, Timeout: cfg.Timeout}),
		tokens:   verifier,
		pol:      cfg.poolConfig().policy(),
		logger:   logger,
		m:        newFiveGMetrics(reg),
		receipts: receipts,
		mo:       mo,
		window:   make(chan struct{}, cfg.Window),
		idPrefix: "5g-" + hex.EncodeToString(b) + "-",
		ctx:      ctx,
		cancel:   cancel,
	}
	g.disc.entries = map[string]discovered{}
	g.ids.m = map[string]string{}
	g.peers.m = map[string]*peerStat{}
	g.subs.byGPSI = map[string]*eeSub{}
	g.subs.byToken = map[string]*eeSub{}
	if cfg.NRFURI != "" {
		for i := range g.nrfCheck {
			g.nrfCheck[i] = make(chan struct{}, 1)
		}
		g.nrf = &sbi.NRF{Root: strings.TrimSuffix(cfg.NRFURI, "/"), Client: g.client}
		if cfg.OAuth2 {
			// Token requests themselves go without a token.
			ts := sbi.NewTokenSource(func() string { return g.nrf.Root }, sbi.NewClient(sbi.ClientOptions{TLS: clientTLS, Timeout: cfg.Timeout}))
			ts.OnError = func(error) { g.checkNRF() }
			g.client.SetTokens(ts)
		}
	}
	return g, nil
}

// instanceIDs fills the NF instance ids that are not configured from the
// store, making and storing new ones the first time.
func (c *FiveGConfig) instanceIDs(store *MessageStore) error {
	key := "5g:nf-instance-ids"
	if store != nil { // each instance is a network function of its own
		key += ":" + store.instance
	}
	var stored struct{ GMSC, IWMSC string }
	if store != nil {
		if err := store.GetJSON(key, &stored); err != nil && !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("5G NF instance ids: %w", err)
		}
	}
	changed := false
	for _, p := range []struct{ cfg, stored *string }{{&c.GMSCInstanceID, &stored.GMSC}, {&c.IWMSCInstanceID, &stored.IWMSC}} {
		if *p.cfg != "" {
			continue
		}
		if *p.stored == "" {
			id, err := newUUID()
			if err != nil {
				return err
			}
			*p.stored, changed = id, true
		}
		*p.cfg = *p.stored
	}
	if changed && store != nil {
		if err := store.SetJSON(key, stored); err != nil {
			return fmt.Errorf("5G NF instance ids: %w", err)
		}
	}
	return nil
}

// newUUID returns a random (version 4) UUID.
func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0F | 0x40
	b[8] = b[8]&0x3F | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

// Policy is the delivery policy of the "5g" pool.
func (g *FiveG) Policy() *DeliveryPolicy { return g.pol }

// Slots is how many messages the module delivers at the same time.
func (g *FiveG) Slots() int { return g.cfg.Window }

// SetAlertHandler sets where "the handset is back" goes (Router.HandleAlert).
func (g *FiveG) SetAlertHandler(f func(*smpp.Alert)) {
	af := alertFn(f)
	g.alert.Store(&af)
}

// Start opens the SBI server and registers with the NRF.
func (g *FiveG) Start() error {
	tlsCfg, err := g.cfg.serverTLS()
	if err != nil {
		return fmt.Errorf("5G SBI server: %w", err)
	}
	if tlsCfg == nil {
		if err := g.checkPlaintext(); err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", g.cfg.SBIAddr)
	if err != nil {
		return fmt.Errorf("5G SBI server: %w", err)
	}
	var p http.Protocols
	if tlsCfg != nil {
		p.SetHTTP2(true)
	} else {
		p.SetUnencryptedHTTP2(true) // h2c with prior knowledge (TS 29.500 5.2.1)
	}
	g.server = &http.Server{
		Handler:           g.routes(),
		Protocols:         &p,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second, // the whole request, body included
		IdleTimeout:       5 * time.Minute,
		ErrorLog:          zap.NewStdLog(g.logger),
	}
	g.listener = ln
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		var err error
		if tlsCfg != nil {
			err = g.server.ServeTLS(ln, "", "")
		} else {
			err = g.server.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			g.logger.Error("5G SBI server stopped", zap.Error(err))
		}
	}()
	g.running.Store(true)
	g.logger.Info("5G SBI server listening", zap.String("addr", ln.Addr().String()), zap.Bool("tls", tlsCfg != nil), zap.Strings("auth", g.cfg.auth()),
		zap.String("api_root", g.cfg.sbiRoot()), zap.String("gmsc_instance", g.cfg.GMSCInstanceID), zap.String("iwmsc_instance", g.cfg.IWMSCInstanceID))
	if g.cfg.SBIOpen {
		g.logger.Warn("GW_5G_SBI_OPEN: the 5G SBI server takes requests from anyone who reaches it; only the 5G core may reach it")
	}
	if g.nrf != nil {
		g.startNRF()
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		g.sweepLoop()
	}()
	return nil
}

// checkPlaintext refuses an h2c listener outside loopback and
// GW_5G_PLAINTEXT_CIDRS.
func (g *FiveG) checkPlaintext() error {
	host, _, _ := net.SplitHostPort(g.cfg.SBIAddr)
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return nil
	}
	if ip != nil {
		for _, c := range g.cfg.PlaintextCIDRs {
			if _, n, err := net.ParseCIDR(c); err == nil && n.Contains(ip) {
				return nil
			}
		}
	}
	return fmt.Errorf("5G SBI server %q without TLS: h2c needs a loopback address or one in GW_5G_PLAINTEXT_CIDRS (set GW_5G_TLS_CERT and GW_5G_TLS_KEY otherwise)", g.cfg.SBIAddr)
}

// Addr is the SBI server's listening address.
func (g *FiveG) Addr() net.Addr {
	if g.listener == nil {
		return nil
	}
	return g.listener.Addr()
}

// Stop deregisters from the NRF, removes the event subscriptions at the UDM,
// and closes the server. Deliveries in progress end with their answers or
// their context.
func (g *FiveG) Stop() {
	if !g.running.Swap(false) {
		return
	}
	step := func(d time.Duration, f func(context.Context)) {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		f(ctx)
	}
	// No new requests first; those in progress may finish (an MO goes to the
	// router, which is still there), else they are cut.
	if g.server != nil {
		step(5*time.Second, func(ctx context.Context) {
			if err := g.server.Shutdown(ctx); err != nil {
				_ = g.server.Close()
			}
		})
	}
	step(3*time.Second, g.unsubscribeAll)
	step(3*time.Second, g.stopNRF)
	g.cancel()
	g.wg.Wait()
	g.client.CloseIdle()
}

// Submitter returns the "5g" pool.
func (g *FiveG) Submitter() Submitter { return fiveGSubmitter{g} }

type fiveGSubmitter struct{ g *FiveG }

// SubmitRaw delivers an MT message; see SubmitPath.
func (s fiveGSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	resp, _, err := s.SubmitPath(body)
	return resp, err
}

// SubmitPath delivers an MT message and answers when the delivery has ended,
// with the path it took.
func (s fiveGSubmitter) SubmitPath(body []byte) (*smpp.SubmitResponse, string, error) {
	return s.g.submit(body)
}

// ActiveConnections is the number of peer NFs whose last request got an answer.
func (s fiveGSubmitter) ActiveConnections() int { return s.g.peers.up() }

// IsHealthy is true while the module runs: whether a subscriber can be
// served is decided per message.
func (s fiveGSubmitter) IsHealthy() bool { return s.g.running.Load() }

// Window reports the deliveries in progress and GW_5G_WINDOW.
func (s fiveGSubmitter) Window() (used, size int) { return len(s.g.window), cap(s.g.window) }

// Close is a no-op; the module is stopped with FiveG.Stop.
func (s fiveGSubmitter) Close() error { return nil }

// ---- peers ----

// discoveryCache keeps NRF discovery answers for their validity period.
type discoveryCache struct {
	mu      sync.Mutex
	entries map[string]discovered
}

type discovered struct {
	root, id string
	expires  time.Time
}

const maxDiscovered = 10000

func (d *discoveryCache) get(key string) (discovered, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.entries[key]
	if !ok || time.Now().After(e.expires) {
		return discovered{}, false
	}
	return e, true
}

func (d *discoveryCache) put(key string, e discovered) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.entries) >= maxDiscovered {
		clear(d.entries)
	}
	d.entries[key] = e
}

// errNoPeer: no apiRoot is known for a peer.
var errNoPeer = errors.New("no address for the peer")

// discover asks the NRF for an NF of type t offering service, by instance
// id or by GPSI, and caches the answer.
func (g *FiveG) discover(ctx context.Context, c sbi.Consumer, t, service, instanceID, gpsi, supi string) (string, string, error) {
	if g.nrf == nil {
		return "", "", errNoPeer
	}
	key := strings.Join([]string{t, service, instanceID, gpsi, supi}, "|")
	if e, ok := g.disc.get(key); ok {
		return e.root, e.id, nil
	}
	q := sbi.DiscoveryQuery{TargetNFType: t, RequesterNFType: c.NFType, ServiceNames: []string{service}, TargetInstanceID: instanceID, GPSI: gpsi, SUPI: supi}
	start := time.Now()
	res, err := g.nrf.Discover(ctx, c, q)
	g.peers.seen(sbi.NFTypeNRF, "", g.nrf.Root, "config", time.Since(start), err)
	g.m.request("Nnrf_NFDiscovery", err)
	if err != nil {
		g.checkNRF()
		return "", "", err
	}
	root, id := res.BestRoot(service, g.cfg.PeerScheme)
	if root == "" {
		g.checkNRF() // an NRF that restarted knows nobody
		return "", "", fmt.Errorf("%w: the NRF found no %s offering %s", errNoPeer, t, service)
	}
	validity := time.Duration(res.ValidityPeriod) * time.Second
	if validity <= 0 {
		validity = time.Minute
	}
	g.disc.put(key, discovered{root: root, id: id, expires: time.Now().Add(validity)})
	return root, id, nil
}

// udmRoot is the apiRoot of the UDM serving the subscriber (gpsi or supi)
// for service.
func (g *FiveG) udmRoot(ctx context.Context, c sbi.Consumer, service, gpsi, supi string) (string, string, error) {
	if g.cfg.UDMURI != "" {
		return strings.TrimSuffix(g.cfg.UDMURI, "/"), "config", nil
	}
	root, _, err := g.discover(ctx, c, sbi.NFTypeUDM, service, "", gpsi, supi)
	return root, "nrf", err
}

// target is a node that can take an MT SMS for the subscriber, from the
// routing information.
type target struct {
	kind       sbi.MTTarget
	instanceID string
	access     string // 3gpp or non3gpp for an SMSF
	host       string // FQDN or address the UDM gave, when there is no instance id
}

func (t target) String() string {
	s := t.kind.String()
	if t.access != "" {
		s += "/" + t.access
	}
	switch {
	case t.instanceID != "":
		s += "/" + t.instanceID
	case t.host != "":
		s += "/" + t.host
	}
	return s
}

// peerRoot finds the apiRoot of a target: a static peer with its instance
// id, the NRF by instance id, the address the UDM gave, a static peer of its
// type, in this order.
func (g *FiveG) peerRoot(ctx context.Context, t target) (root, source string, err error) {
	nfType, service := t.kind.NFType(), t.kind.Service()
	if t.instanceID != "" {
		for _, p := range g.cfg.Peers {
			if p.NFType == nfType && strings.EqualFold(p.InstanceID, t.instanceID) {
				return p.Root, "config", nil
			}
		}
		if g.nrf != nil {
			root, _, err := g.discover(ctx, g.gmsc, nfType, service, t.instanceID, "", "")
			if err == nil {
				return root, "nrf", nil
			}
			if !errors.Is(err, errNoPeer) {
				return "", "", err
			}
		}
	}
	if t.host != "" {
		return sbi.HostRoot(g.cfg.PeerScheme, t.host, g.cfg.PeerPort), "udm", nil
	}
	for _, p := range g.cfg.Peers {
		if p.NFType == nfType && p.InstanceID == "" {
			return p.Root, "config", nil
		}
	}
	return "", "", fmt.Errorf("%w: %s", errNoPeer, t)
}

// peerTable keeps what the admin page shows about each peer.
type peerTable struct {
	mu sync.Mutex
	m  map[string]*peerStat
}

// peerStat is a peer NF as the admin page shows it.
type peerStat struct {
	NFType     string    `json:"nf_type"`
	InstanceID string    `json:"instance_id,omitempty"`
	Root       string    `json:"api_root"`
	Source     string    `json:"source"` // config, nrf or udm
	Requests   uint64    `json:"requests"`
	Errors     uint64    `json:"errors"`
	LastOK     time.Time `json:"last_ok,omitzero"`
	LastError  time.Time `json:"last_error_at,omitzero"`
	LastErrMsg string    `json:"last_error,omitempty"`
	LatencyMs  float64   `json:"latency_ms"`
}

func (p *peerTable) seen(nfType, instanceID, root, source string, took time.Duration, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := nfType + "|" + root
	s := p.m[key]
	if s == nil {
		if len(p.m) >= 1000 {
			return
		}
		s = &peerStat{NFType: nfType, Root: root}
		p.m[key] = s
	}
	if instanceID != "" {
		s.InstanceID = instanceID
	}
	s.Source = source
	s.Requests++
	// An HTTP answer, even an error, shows the peer is there.
	if err != nil && sbi.AsError(err) == nil {
		s.Errors++
		s.LastError = time.Now()
		s.LastErrMsg = err.Error()
		return
	}
	s.LastOK = time.Now()
	ms := float64(took.Microseconds()) / 1000
	if s.LatencyMs == 0 {
		s.LatencyMs = ms
	} else {
		s.LatencyMs = 0.8*s.LatencyMs + 0.2*ms
	}
	if err != nil {
		s.LastErrMsg = err.Error()
	}
}

// up counts the peers whose last request got an answer.
func (p *peerTable) up() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, s := range p.m {
		if !s.LastOK.IsZero() && !s.LastOK.Before(s.LastError) {
			n++
		}
	}
	return n
}

func (p *peerTable) list() []peerStat {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]peerStat, 0, len(p.m))
	for _, s := range p.m {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b peerStat) int {
		return strings.Compare(a.NFType+a.Root, b.NFType+b.Root)
	})
	return out
}

// idCache maps SUPI to MSISDN, learnt from routing answers and the UDM.
type idCache struct {
	mu sync.Mutex
	m  map[string]string
}

const maxIDs = 100000

func (c *idCache) put(supi, msisdn string) {
	if supi == "" || msisdn == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= maxIDs {
		clear(c.m)
	}
	c.m[supi] = msisdn
}

func (c *idCache) get(supi string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[supi]
	return v, ok
}

// ---- metrics ----

type fiveGMetrics struct {
	requests      *prometheus.CounterVec // op, result
	mt            *prometheus.CounterVec // target, outcome
	mo            *prometheus.CounterVec // outcome
	notifications *prometheus.CounterVec // event
	subscriptions prometheus.Gauge
	registered    *prometheus.GaugeVec // nf_type

	// read by the admin page
	counts sync.Map // string -> *atomic.Uint64
}

func newFiveGMetrics(reg prometheus.Registerer) *fiveGMetrics {
	m := &fiveGMetrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_5g_requests_total",
			Help: "SBI requests of the 5G module by operation and result (ok, the HTTP status, or transport)",
		}, []string{"op", "result"}),
		mt: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_5g_mt_total",
			Help: "MT SMS attempts of the 5G module by node type (smsf, ipsmgw, smsrouter, udm) and outcome",
		}, []string{"target", "outcome"}),
		mo: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_5g_mo_total",
			Help: "MoForwardSm requests by outcome",
		}, []string{"outcome"}),
		notifications: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_5g_notifications_total",
			Help: "UDM event notifications by event type",
		}, []string{"event"}),
		subscriptions: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_5g_ee_subscriptions",
			Help: "UDM event exposure subscriptions waiting for a handset to come back",
		}),
		registered: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "smscgw_5g_nrf_registered",
			Help: "Whether the NF instance is registered with the NRF (1) or not (0)",
		}, []string{"nf_type"}),
	}
	if reg != nil {
		reg.MustRegister(m.requests, m.mt, m.mo, m.notifications, m.subscriptions, m.registered)
	}
	return m
}

func (m *fiveGMetrics) inc(key string) {
	v, _ := m.counts.LoadOrStore(key, new(atomic.Uint64))
	v.(*atomic.Uint64).Add(1)
}

func (m *fiveGMetrics) request(op string, err error) {
	res := "ok"
	if e := sbi.AsError(err); e != nil {
		res = strconv.Itoa(e.Status)
	} else if err != nil {
		res = "transport"
	}
	m.requests.WithLabelValues(op, res).Inc()
}

func (m *fiveGMetrics) mtOutcome(target, outcome string) {
	m.mt.WithLabelValues(target, outcome).Inc()
	m.inc("mt|" + target + "|" + outcome)
}

func (m *fiveGMetrics) moOutcome(outcome string) {
	m.mo.WithLabelValues(outcome).Inc()
	m.inc("mo|" + outcome)
}

func (m *fiveGMetrics) snapshot() map[string]uint64 {
	out := map[string]uint64{}
	m.counts.Range(func(k, v any) bool {
		out[k.(string)] = v.(*atomic.Uint64).Load()
		return true
	})
	return out
}
