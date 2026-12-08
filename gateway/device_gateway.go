package gateway

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// The device gateway lets a handset app (a phone emulator for a SIM in a
// PC/SC reader) act as the southbound SMSC for one MSISDN over a WebSocket:
// MT submits for the device's number go to the app as SMS-DELIVER TPDUs, its
// RP-ACK / RP-ERROR comes back as a delivery receipt with the
// SMS-DELIVER-REPORT in vendor TLV 0x1400, the card's SMS-SUBMITs come back
// as MO deliver_sm, and BIP channels the card opens can be tunnelled to
// allow-listed targets. The protocol is docs/device-protocol.md.

// DevicePoolName is the reserved pool name of the device gateway in MT routes.
const DevicePoolName = "device"

// deviceSubprotocol is the WebSocket subprotocol of protocol version 1.
const deviceSubprotocol = "smsc-device.v1"

// DevicePath is the HTTP path of the device WebSocket endpoint.
const DevicePath = "/device/v1"

// DeviceConfig configures the device gateway. The first group comes from
// GW_DEVICE_* variables; the rest are protocol limits announced in welcome.
type DeviceConfig struct {
	Addrs          []string      // GW_DEVICE_ADDR; empty = gateway off
	TLSCertFile    string        // GW_DEVICE_TLS_CERT
	TLSKeyFile     string        // GW_DEVICE_TLS_KEY
	PlaintextCIDRs []string      // GW_DEVICE_PLAINTEXT_CIDRS
	SCAddress      string        // GW_DEVICE_SC_ADDRESS
	MTTimeout      time.Duration // GW_DEVICE_MT_TIMEOUT
	Hold           time.Duration // GW_DEVICE_HOLD
	TunnelTargets  []string      // GW_DEVICE_TUNNEL_TARGETS
	TunnelDefault  string        // GW_DEVICE_TUNNEL_DEFAULT
	TunnelRedirect bool          // GW_DEVICE_TUNNEL_REDIRECT
	BIPIdle        time.Duration // GW_DEVICE_BIP_IDLE

	Heartbeat         time.Duration // WebSocket ping interval
	HelloTimeout      time.Duration // first message deadline
	MaxFrame          int           // bytes per frame
	MTQueue           int           // MTs queued behind the one in flight
	MOPerMinute       int
	BIPChannels       int
	BIPWindow         int // unacknowledged bytes per channel and direction
	BIPChunk          int // bytes per bip.data
	BIPBytesPerSecond int // per device, both directions
	FramesPerSecond   int
	FrameRateGrace    time.Duration // how long the frame rate may be exceeded
	AuthFailures      int           // failed authentications per minute and address
	DialTimeout       time.Duration
	ExpiryCheck       time.Duration // how often live tokens are checked for expiry
	ReceiptWait       time.Duration // max wait for the router to store a correlation
}

// withDefaults fills unset values with the protocol defaults.
func (c DeviceConfig) withDefaults() DeviceConfig {
	setD := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	setI := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	setD(&c.MTTimeout, 30*time.Second)
	setD(&c.Hold, 60*time.Second)
	setD(&c.BIPIdle, 5*time.Minute)
	setD(&c.Heartbeat, 20*time.Second)
	setD(&c.HelloTimeout, 10*time.Second)
	setI(&c.MaxFrame, 65536)
	setI(&c.MTQueue, 16)
	setI(&c.MOPerMinute, 30)
	setI(&c.BIPChannels, 7)
	setI(&c.BIPWindow, 65536)
	setI(&c.BIPChunk, 4096)
	setI(&c.BIPBytesPerSecond, 262144)
	setI(&c.FramesPerSecond, 100)
	setD(&c.FrameRateGrace, 5*time.Second)
	setI(&c.AuthFailures, 10)
	setD(&c.DialTimeout, 10*time.Second)
	setD(&c.ExpiryCheck, 30*time.Second)
	setD(&c.ReceiptWait, 5*time.Second)
	if c.BIPChannels > 7 {
		c.BIPChannels = 7
	}
	return c
}

// DeviceGateway is the WebSocket server for handset apps and the "device"
// route's Submitter.
type DeviceGateway struct {
	cfg       DeviceConfig
	store     *DeviceStore
	handler   smpp.DeliverHandler
	metrics   *Metrics
	logger    *zap.Logger
	tlsConfig *tls.Config
	plainNets []*net.IPNet
	targets   []string // allowed tunnel targets (incl. the default)

	mu        sync.Mutex
	sessions  map[string]*deviceSession // by device id
	pending   map[string]*mtEntry       // by SMSC message id, until settled
	authFails map[string][]time.Time    // remote IP -> recent failures

	servers   []*http.Server
	listeners []net.Listener
	ctx       context.Context
	cancel    context.CancelFunc
	stopped   bool           // guarded by mu
	receipts  sync.WaitGroup // receipts on their way to the router
	msgSeq    atomic.Uint64
	msgPrefix string
}

// NewDeviceGateway checks cfg and returns a gateway that sends receipts and
// MO messages to handler (the router's HandleDeliver). It refuses plaintext
// listen addresses outside loopback and GW_DEVICE_PLAINTEXT_CIDRS.
func NewDeviceGateway(cfg DeviceConfig, store *DeviceStore, handler smpp.DeliverHandler, metrics *Metrics, logger *zap.Logger) (*DeviceGateway, error) {
	cfg = cfg.withDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	g := &DeviceGateway{
		ctx:       ctx,
		cancel:    cancel,
		cfg:       cfg,
		store:     store,
		handler:   handler,
		metrics:   metrics,
		logger:    logger,
		sessions:  map[string]*deviceSession{},
		pending:   map[string]*mtEntry{},
		authFails: map[string][]time.Time{},
	}
	if len(cfg.Addrs) == 0 {
		return nil, errors.New("device gateway: no listen address")
	}
	tlsCfg, err := LoadTLSConfig(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("device gateway: %w", err)
	}
	g.tlsConfig = tlsCfg
	for _, c := range cfg.PlaintextCIDRs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("device gateway: GW_DEVICE_PLAINTEXT_CIDRS: %w", err)
		}
		g.plainNets = append(g.plainNets, n)
	}
	if tlsCfg == nil {
		for _, a := range cfg.Addrs {
			host, _, err := net.SplitHostPort(strings.TrimSpace(a))
			if err != nil {
				return nil, fmt.Errorf("device gateway: listen address %q: %w", a, err)
			}
			ip := net.ParseIP(host)
			if ip == nil || !g.plaintextAllowed(ip) {
				return nil, fmt.Errorf("device gateway: %q without TLS: plaintext needs a loopback address or one in GW_DEVICE_PLAINTEXT_CIDRS", a)
			}
		}
	}
	for _, t := range append(append([]string(nil), cfg.TunnelTargets...), cfg.TunnelDefault) {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, err := splitTarget(t); err != nil {
			return nil, fmt.Errorf("device gateway: tunnel target %q: %w", t, err)
		}
		if !containsString(g.targets, t) {
			g.targets = append(g.targets, t)
		}
	}
	g.cfg.TunnelDefault = strings.TrimSpace(cfg.TunnelDefault)
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	g.msgPrefix = "dev-" + hex.EncodeToString(b) + "-"
	return g, nil
}

func splitTarget(t string) (int, error) {
	_, p, err := net.SplitHostPort(t)
	if err != nil {
		return 0, err
	}
	port, err := strconv.Atoi(p)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("bad port %q", p)
	}
	return port, nil
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// plaintextAllowed reports whether ws:// is allowed for ip.
func (g *DeviceGateway) plaintextAllowed(ip net.IP) bool {
	if ip.IsLoopback() {
		return true
	}
	for _, n := range g.plainNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// Start opens the listeners and serves device connections.
func (g *DeviceGateway) Start() error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+DevicePath, g.serveDevice)
	for _, a := range g.cfg.Addrs {
		ln, err := net.Listen("tcp", strings.TrimSpace(a))
		if err != nil {
			g.Stop()
			return fmt.Errorf("device gateway: listen %s: %w", a, err)
		}
		if g.tlsConfig != nil {
			ln = tls.NewListener(ln, g.tlsConfig)
		}
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, ErrorLog: zap.NewStdLog(g.logger)}
		g.listeners = append(g.listeners, ln)
		g.servers = append(g.servers, srv)
		go func() { _ = srv.Serve(ln) }()
		g.logger.Info("device gateway listening", zap.String("addr", ln.Addr().String()), zap.Bool("tls", g.tlsConfig != nil))
	}
	go g.expiryLoop()
	return nil
}

// Addrs returns the listening addresses (useful with port 0).
func (g *DeviceGateway) Addrs() []net.Addr {
	out := make([]net.Addr, 0, len(g.listeners))
	for _, ln := range g.listeners {
		out = append(out, ln.Addr())
	}
	return out
}

// Stop closes the listeners and every device connection (1001). Pending MTs
// get no receipt; receipts already on their way are delivered first.
func (g *DeviceGateway) Stop() {
	g.cancel()
	for _, s := range g.servers {
		_ = s.Close()
	}
	g.mu.Lock()
	g.stopped = true
	var conns []*deviceConn
	for _, s := range g.sessions {
		if s.conn != nil {
			conns = append(conns, s.conn)
		}
		if s.hold != nil {
			s.hold.Stop()
		}
		if s.inflight != nil && s.inflight.timer != nil {
			s.inflight.timer.Stop()
		}
	}
	g.mu.Unlock()
	for _, c := range conns {
		c.close(websocket.StatusGoingAway, "gateway stopping")
	}
	g.receipts.Wait()
}

// serveDevice authenticates an upgrade request and runs the connection.
func (g *DeviceGateway) serveDevice(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	if ip == nil {
		http.Error(w, "bad remote address", http.StatusBadRequest)
		return
	}
	if r.TLS == nil && !g.plaintextAllowed(ip) {
		http.Error(w, "TLS required", http.StatusForbidden)
		return
	}
	if g.authBlocked(host) {
		http.Error(w, "too many failed authentications", http.StatusTooManyRequests)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var dev *Device
	if ok {
		dev, _ = g.store.Authenticate(strings.TrimSpace(token), time.Now())
	}
	if dev == nil {
		g.authFailed(host)
		g.logger.Info("device authentication failed", zap.String("remote", r.RemoteAddr))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if !offersSubprotocol(r.Header, deviceSubprotocol) {
		http.Error(w, "subprotocol "+deviceSubprotocol+" required", http.StatusBadRequest)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{deviceSubprotocol}})
	if err != nil {
		return
	}
	if ws.Subprotocol() != deviceSubprotocol {
		_ = ws.Close(websocket.StatusProtocolError, "subprotocol "+deviceSubprotocol+" required")
		return
	}
	newDeviceConn(g, ws, dev, r.RemoteAddr).run()
}

// offersSubprotocol reports whether the request lists proto in
// Sec-WebSocket-Protocol.
func offersSubprotocol(h http.Header, proto string) bool {
	for _, v := range h.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			if strings.TrimSpace(p) == proto {
				return true
			}
		}
	}
	return false
}

// authBlocked reports whether a remote address has too many recent failures.
func (g *DeviceGateway) authBlocked(host string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.recentFailsLocked(host)) >= g.cfg.AuthFailures
}

func (g *DeviceGateway) authFailed(host string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.authFails[host] = append(g.recentFailsLocked(host), time.Now())
	if g.metrics != nil && g.metrics.DeviceAuthFailures != nil {
		g.metrics.DeviceAuthFailures.Inc()
	}
	if len(g.authFails) > 10000 { // bound memory: drop addresses without recent failures
		for h := range g.authFails {
			if len(g.recentFailsLocked(h)) == 0 {
				delete(g.authFails, h)
			}
		}
	}
}

func (g *DeviceGateway) recentFailsLocked(host string) []time.Time {
	cut := time.Now().Add(-time.Minute)
	list := g.authFails[host]
	i := 0
	for i < len(list) && list[i].Before(cut) {
		i++
	}
	list = list[i:]
	if len(list) == 0 {
		delete(g.authFails, host)
		return nil
	}
	g.authFails[host] = list
	return list
}

// pickTarget chooses the tunnel target for a card's OPEN CHANNEL address.
// The card's host is only compared as a string; it is never resolved.
func (g *DeviceGateway) pickTarget(host string, port int) (string, bool) {
	if host == "" {
		return g.cfg.TunnelDefault, g.cfg.TunnelDefault != ""
	}
	want := net.JoinHostPort(host, strconv.Itoa(port))
	for _, t := range g.targets {
		if strings.EqualFold(t, want) {
			return t, true
		}
	}
	if g.cfg.TunnelRedirect && g.cfg.TunnelDefault != "" {
		return g.cfg.TunnelDefault, true
	}
	return "", false
}

// tunnelEnabled reports whether a device may open tunnel channels.
func (g *DeviceGateway) tunnelEnabled(d *Device) bool {
	return d.Tunnel && len(g.targets) > 0
}

// newMsgID returns a fresh SMSC message id for a device MT.
func (g *DeviceGateway) newMsgID() string {
	return g.msgPrefix + strconv.FormatUint(g.msgSeq.Add(1), 10)
}

// expiryLoop closes connections whose token expired.
func (g *DeviceGateway) expiryLoop() {
	t := time.NewTicker(g.cfg.ExpiryCheck)
	defer t.Stop()
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-t.C:
			now := time.Now()
			g.mu.Lock()
			var expired []string
			for id := range g.sessions {
				if d, ok := g.store.Get(id); !ok || d.Expired(now) {
					expired = append(expired, id)
				}
			}
			g.mu.Unlock()
			for _, id := range expired {
				g.endDevice(id, "token expired")
			}
		}
	}
}

// Revoke deletes a device token, closes its live connection (4410) and ends
// its session: unanswered and queued MTs get failure receipts.
func (g *DeviceGateway) Revoke(id string) (*Device, error) {
	d, err := g.store.Delete(id)
	if err != nil {
		return nil, err
	}
	g.endDevice(id, "token revoked")
	g.logger.Info("device token revoked", zap.String("device", d.String()))
	return d, nil
}

// DeviceState is the live state of a device for admins.
type DeviceState struct {
	Connected   bool      `json:"connected"`
	Session     string    `json:"session,omitempty"`
	Remote      string    `json:"remote,omitempty"`
	ConnectedAt time.Time `json:"connected_at,omitzero"`
	InFlight    int       `json:"in_flight"`
	Queued      int       `json:"queued"`
	Channels    int       `json:"bip_channels"`
}

// State returns the live state of a device.
func (g *DeviceGateway) State(id string) DeviceState {
	g.mu.Lock()
	defer g.mu.Unlock()
	s, ok := g.sessions[id]
	if !ok {
		return DeviceState{}
	}
	st := DeviceState{Session: s.id, Queued: len(s.queue)}
	if s.inflight != nil {
		st.InFlight = 1
	}
	if s.conn != nil {
		st.Connected = true
		st.Remote = s.conn.remote
		st.ConnectedAt = s.conn.connectedAt
		st.Channels = s.conn.channelCount()
	}
	return st
}

// ConnectedCount returns the number of live device connections.
func (g *DeviceGateway) ConnectedCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, s := range g.sessions {
		if s.conn != nil {
			n++
		}
	}
	return n
}

func (g *DeviceGateway) updateConnectedGauge() {
	if g.metrics != nil && g.metrics.DevicesConnected != nil {
		g.metrics.DevicesConnected.Set(float64(g.ConnectedCount()))
	}
}

// Submitter returns the Submitter registered as the "device" pool.
func (g *DeviceGateway) Submitter() Submitter { return deviceSubmitter{g} }

type deviceSubmitter struct{ g *DeviceGateway }

// SubmitRaw queues an MT for the device registered for the destination.
func (s deviceSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	return s.g.submit(body), nil
}

// ActiveConnections returns the number of connected devices.
func (s deviceSubmitter) ActiveConnections() int { return s.g.ConnectedCount() }

// IsHealthy is always true: MTs for an offline device wait the hold time.
func (s deviceSubmitter) IsHealthy() bool { return true }

// Close is a no-op; the gateway is stopped with DeviceGateway.Stop.
func (s deviceSubmitter) Close() error { return nil }

// Correlated is called by the router once it stored the SMSC id -> gateway
// id mapping; a receipt for the MT waits for it.
func (s deviceSubmitter) Correlated(smscMsgID string) { s.g.correlated(smscMsgID) }
