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
	"net/netip"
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
	if c.BIPChannels > 7 {
		c.BIPChannels = 7
	}
	return c
}

// DeviceGateway is the WebSocket server for handset apps and the "device"
// route's Submitter.
type DeviceGateway struct {
	cfg           DeviceConfig
	store         *DeviceStore
	handler       smpp.DeliverHandler
	metrics       *Metrics
	logger        *zap.Logger
	tlsConfig     *tls.Config
	plainNets     []*net.IPNet
	targets       []netip.AddrPort // allowed tunnel targets (incl. the default)
	tunnelDefault netip.AddrPort   // invalid when there is none

	mu       sync.Mutex
	sessions map[string]*deviceSession // by device id
	conns    map[*deviceConn]struct{}  // every upgraded connection, before and after hello
	connWG   sync.WaitGroup
	claiming map[string]int // by device id, connections between hello and session (device_share.go)

	auth *authLimiter

	servers   []*http.Server
	listeners []net.Listener
	ctx       context.Context
	cancel    context.CancelFunc
	stopped   bool           // guarded by mu
	receipts  sync.WaitGroup // receipts on their way to the router
	marks     sync.WaitGroup // MTs that are being stored as sent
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
		ctx:      ctx,
		cancel:   cancel,
		cfg:      cfg,
		store:    store,
		handler:  handler,
		metrics:  metrics,
		logger:   logger,
		sessions: map[string]*deviceSession{},
		conns:    map[*deviceConn]struct{}{},
		claiming: map[string]int{},
		auth:     newAuthLimiter(cfg.AuthFailures, authGlobalFactor*cfg.AuthFailures, time.Minute),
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
	// Tunnel targets are literal IP:port, so no DNS answer can move them.
	for i, t := range append(append([]string(nil), cfg.TunnelTargets...), cfg.TunnelDefault) {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		ap, err := parseTarget(t)
		if err != nil {
			return nil, fmt.Errorf("device gateway: tunnel target %q: %w", t, err)
		}
		if !containsAddrPort(g.targets, ap) {
			g.targets = append(g.targets, ap)
		}
		if i == len(cfg.TunnelTargets) {
			g.tunnelDefault = ap
		}
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	g.msgPrefix = "dev-" + hex.EncodeToString(b) + "-"
	return g, nil
}

// parseTarget parses a tunnel target: a literal IP address and a port
// ("10.0.0.5:8443", "[fd00::5]:8443"); host names are refused.
func parseTarget(t string) (netip.AddrPort, error) {
	ap, err := netip.ParseAddrPort(t)
	if err != nil {
		return netip.AddrPort{}, errors.New("must be a literal IP address and port")
	}
	if ap.Port() == 0 {
		return netip.AddrPort{}, errors.New("port must not be 0")
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), nil
}

func containsAddrPort(list []netip.AddrPort, ap netip.AddrPort) bool {
	for _, x := range list {
		if x == ap {
			return true
		}
	}
	return false
}

// targetStrings returns the tunnel targets as strings, for welcome.
func (g *DeviceGateway) targetStrings() []string {
	out := make([]string, len(g.targets))
	for i, t := range g.targets {
		out[i] = t.String()
	}
	return out
}

// defaultTarget returns the default tunnel target, or "".
func (g *DeviceGateway) defaultTarget() string {
	if !g.tunnelDefault.IsValid() {
		return ""
	}
	return g.tunnelDefault.String()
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

// stopCloseWait is how long Stop lets connections finish the close handshake
// before it drops them.
const stopCloseWait = 5 * time.Second

// Stop closes the listeners and every device connection (1001), including
// connections that have not said hello yet, and waits for them to end.
// Pending MTs get no receipt; receipts already on their way are delivered
// first.
func (g *DeviceGateway) Stop() {
	g.cancel()
	for _, s := range g.servers {
		_ = s.Close() // does not close upgraded (hijacked) connections
	}
	g.mu.Lock()
	g.stopped = true
	for _, s := range g.sessions {
		if s.hold != nil {
			s.hold.Stop()
		}
		if s.inflight != nil && s.inflight.timer != nil {
			s.inflight.timer.Stop()
		}
	}
	conns := make([]*deviceConn, 0, len(g.conns))
	for c := range g.conns {
		conns = append(conns, c)
	}
	g.mu.Unlock()
	for _, c := range conns {
		c.terminate(websocket.StatusGoingAway, "gateway stopping")
	}
	done := make(chan struct{})
	go func() {
		g.connWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(stopCloseWait):
		for _, c := range conns {
			_ = c.ws.CloseNow()
		}
		<-done
	}
	stored := make(chan struct{})
	go func() {
		g.receipts.Wait()
		g.marks.Wait()
		close(stored)
	}()
	select {
	case <-stored:
	case <-time.After(stopCloseWait): // the database is away
	}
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
	if g.auth.blocked(ip, time.Now()) {
		http.Error(w, "too many failed authentications", http.StatusTooManyRequests)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var dev *Device
	if ok {
		dev, _ = g.store.Authenticate(strings.TrimSpace(token), time.Now())
	}
	if dev == nil {
		g.auth.failed(ip, time.Now())
		if g.metrics != nil && g.metrics.DeviceAuthFailures != nil {
			g.metrics.DeviceAuthFailures.Inc()
		}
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
	c := newDeviceConn(g, ws, dev, r.RemoteAddr)
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		_ = ws.Close(websocket.StatusGoingAway, "gateway stopping")
		return
	}
	g.conns[c] = struct{}{}
	g.connWG.Add(1)
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.conns, c)
		g.mu.Unlock()
		g.connWG.Done()
	}()
	c.run()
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

// pickTarget chooses the tunnel target for a card's OPEN CHANNEL address.
// The card's host is only compared as a string; it is never resolved.
// Only a literal IP address can match a target.
func (g *DeviceGateway) pickTarget(host string, port int) (string, bool) {
	if host == "" {
		return g.defaultTarget(), g.tunnelDefault.IsValid()
	}
	if addr, err := netip.ParseAddr(host); err == nil && port > 0 && port <= 65535 {
		want := netip.AddrPortFrom(addr.Unmap(), uint16(port))
		if containsAddrPort(g.targets, want) {
			return want.String(), true
		}
	}
	if g.cfg.TunnelRedirect && g.tunnelDefault.IsValid() {
		return g.defaultTarget(), true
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

// expiryLoop closes connections whose token expired, or was revoked at another
// instance.
func (g *DeviceGateway) expiryLoop() {
	t := time.NewTicker(g.cfg.ExpiryCheck)
	defer t.Stop()
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-g.store.changed: // at another instance
		case <-t.C:
		}
		{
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
	Instance    string    `json:"instance,omitempty"` // another one that it is connected to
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
	ms := g.store.store
	if owner, elsewhere := otherOwner(ms, ms.seen(), id); elsewhere {
		return DeviceState{Connected: true, Instance: ms.seen().instances[owner]}
	}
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
	return s.g.submit(body, nil), nil
}

// submitKept does the same for an MT that the router stores.
func (s deviceSubmitter) submitKept(body []byte, k *mtKeeper) *smpp.SubmitResponse {
	return s.g.submit(body, k)
}

// ActiveConnections returns the number of connected devices.
func (s deviceSubmitter) ActiveConnections() int { return s.g.ConnectedCount() }

// IsHealthy is always true: MTs for an offline device wait the hold time.
func (s deviceSubmitter) IsHealthy() bool { return true }

// Path is the delivery path of the device route.
func (s deviceSubmitter) Path() string { return PathDevice }

// Close is a no-op; the gateway is stopped with DeviceGateway.Stop.
func (s deviceSubmitter) Close() error { return nil }
