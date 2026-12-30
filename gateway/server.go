package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"iter"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// Server is the northbound SMPP server that accepts connections from
// OTA Engine instances. Each engine connects via standard SMPP
// bind_transceiver and submits messages that are forwarded southbound.
//
// Connection IDs are derived from the engine's SMPP system_id so that
// reconnecting engines get the same ID, preserving MSISDN→connID affinity. A
// client can have several sessions under its ID, up to max_binds of its
// account: more connections, or a transmitter and a receiver. A receipt or MO
// goes to one of them that can receive, in turn.
type Server struct {
	cfg      Config
	listener net.Listener

	connMu sync.RWMutex
	conns  map[string][]*Connection  // connID (=system_id) → its sessions
	next   map[string]*atomic.Uint64 // connID → session for its next deliver_sm

	rateMu sync.Mutex
	rates  map[string]clientRate // by connID, of clients with a limit

	disconnects map[string]time.Time // connID → when its last session that can receive ended

	router   *Router
	accounts *ConnectionConfigStore // clients that may bind
	metrics  *Metrics
	logger   *zap.Logger
	done     chan struct{}

	// bindLimiter refuses binds from an address with too many failed ones
	// (GW_BIND_FAIL_LIMIT); nil when off.
	bindLimiter *authLimiter

	// Events are the session events for the dashboard.
	Events *EventLog
}

// NewServer creates a new northbound SMPP server. accounts holds the clients
// that may bind; the server does not start without it.
func NewServer(cfg Config, accounts *ConnectionConfigStore, metrics *Metrics, logger *zap.Logger) *Server {
	s := &Server{
		cfg:         cfg,
		accounts:    accounts,
		conns:       make(map[string][]*Connection),
		next:        make(map[string]*atomic.Uint64),
		rates:       make(map[string]clientRate),
		disconnects: make(map[string]time.Time),
		metrics:     metrics,
		logger:      logger,
		done:        make(chan struct{}),
		Events:      NewEventLog(),
	}
	if cfg.BindFailLimit > 0 {
		window := cfg.BindFailWindow
		if window <= 0 {
			window = time.Minute
		}
		s.bindLimiter = newAddrLimiter(cfg.BindFailLimit, maxBindFailAddrs, window)
	}
	return s
}

// maxBindFailAddrs bounds the addresses the bind limiter records per window.
const maxBindFailAddrs = 100000

// SetRouter sets the router after construction (breaks circular dependency).
func (s *Server) SetRouter(r *Router) {
	s.router = r
}

// Start begins listening for engine SMPP connections.
func (s *Server) Start() error {
	if s.accounts == nil {
		return errors.New("the SMPP server needs the store of client accounts")
	}
	listener, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.cfg.ListenAddr, err)
	}

	tlsCfg, err := LoadTLSConfig(s.cfg.TLSCertFile, s.cfg.TLSKeyFile)
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("TLS config: %w", err)
	}
	if tlsCfg != nil {
		s.listener = tls.NewListener(listener, tlsCfg)
		s.logger.Info("TLS enabled on northbound listener")
	} else {
		s.listener = listener
	}
	s.logger.Info("SMSC Gateway northbound listening", zap.String("addr", s.cfg.ListenAddr))

	go s.acceptLoop()
	return nil
}

// Stop gracefully shuts down the server. It waits up to DrainTimeoutSec
// for in-flight operations to complete before closing connections.
func (s *Server) Stop() {
	close(s.done)
	if s.listener != nil {
		_ = s.listener.Close()
	}

	// Graceful drain: wait for in-flight operations to complete.
	drainTimeout := time.Duration(s.cfg.DrainTimeoutSec) * time.Second
	if drainTimeout > 0 {
		deadline := time.After(drainTimeout)
		s.logger.Info("draining in-flight operations", zap.Duration("timeout", drainTimeout))
	drainLoop:
		for {
			total := s.totalInFlight()
			if total == 0 {
				s.logger.Info("drain complete, no in-flight operations")
				break
			}
			select {
			case <-deadline:
				s.logger.Warn("drain timeout reached, closing with in-flight operations",
					zap.Int32("in_flight", total),
				)
				break drainLoop
			case <-time.After(100 * time.Millisecond):
			}
		}
	}

	s.connMu.Lock()
	for c := range s.sessions() {
		_ = c.Close()
	}
	s.conns = make(map[string][]*Connection)
	s.connMu.Unlock()
	s.logger.Info("SMSC Gateway northbound stopped")
}

// totalInFlight returns the sum of in-flight operations across all connections.
func (s *Server) totalInFlight() int32 {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	var total int32
	for c := range s.sessions() {
		total += c.InFlightCount()
	}
	return total
}

func (s *Server) acceptLoop() {
	seq := 0
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			select {
			case <-s.done:
				return
			default:
			}
			s.logger.Error("accept error", zap.Error(err))
			continue
		}

		// Use a temporary ID until we know the system_id from bind.
		seq++
		tempID := fmt.Sprintf("pending-%d", seq)
		c := NewConnection(tempID, conn, s.logger)

		s.logger.Debug("TCP connection accepted",
			zap.String("remote", conn.RemoteAddr().String()),
		)

		go s.handleConnection(c)
	}
}

func (s *Server) handleConnection(c *Connection) {
	defer func() {
		if left, was := s.leave(c); was {
			s.metrics.NorthboundConnections.Set(float64(s.connectionCount()))
			s.logger.Info("engine disconnected", zap.String("conn_id", c.ID), zap.Int("sessions_left", left))
			s.Events.Add(EventWarn, c.ID+" unbound"+sessionsLeft(left))
		}
		_ = c.Close()
	}()

	c.ReadLoop(
		s.done,
		BindConfig{
			ServerSystemID: s.cfg.ServerSystemID,
			Accounts:       s.accounts,
			OnRefused: func(c *Connection, reason string) {
				s.Events.Add(EventCrit, c.SystemID+" bind refused · "+reason)
			},
			admit:   s.admit,
			limiter: s.bindLimiter,
			onLimited: func(*Connection) {
				s.metrics.BindRefused.WithLabelValues("limited").Inc()
			},
			onAuthFailed: func(c *Connection, reached bool) {
				s.metrics.BindRefused.WithLabelValues("auth").Inc()
				if reached {
					ip := extractIP(c.conn.RemoteAddr().String())
					s.logger.Warn("binds from an address refused for a while: too many failed binds",
						zap.String("remote_ip", ip), zap.Int("limit", s.cfg.BindFailLimit))
					s.Events.Add(EventCrit, "binds from "+ip+" refused for a while · too many failed binds")
				}
			},
		},
		s.onSubmit,
		s.onDeliverResp,
		s.onBind,
	)
}

// sessions yields every session of every client. Hold connMu.
func (s *Server) sessions() iter.Seq[*Connection] {
	return func(yield func(*Connection) bool) {
		for _, list := range s.conns {
			for _, c := range list {
				if !yield(c) {
					return
				}
			}
		}
	}
}

// admit adds a session whose credentials are right to those of its client,
// under the system_id as its stable ID. It returns false when the client has
// max_binds of its account already.
func (s *Server) admit(c *Connection) bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	list := s.conns[c.SystemID]
	if c.connConfig.MaxBinds > 0 && len(list) >= c.connConfig.MaxBinds {
		return false
	}
	c.ID = c.SystemID
	s.conns[c.ID] = append(slices.Clone(list), c)
	if s.next[c.ID] == nil {
		s.next[c.ID] = new(atomic.Uint64)
	}
	if c.BindMode != smpp.BindTransmitter {
		delete(s.disconnects, c.ID)
	}
	return true
}

// leave removes a session that ended. It returns how many its client has left
// and whether the session was one of them.
func (s *Server) leave(c *Connection) (left int, was bool) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	list := s.conns[c.ID]
	i := slices.Index(list, c)
	if i < 0 {
		return len(list), false
	}
	list = slices.Delete(slices.Clone(list), i, i+1)
	if len(list) == 0 {
		delete(s.conns, c.ID)
	} else {
		s.conns[c.ID] = list
	}
	canReceive := func(c *Connection) bool { return c.BindMode != smpp.BindTransmitter }
	if canReceive(c) && !slices.ContainsFunc(list, canReceive) {
		s.disconnects[c.ID] = time.Now()
	}
	return len(list), true
}

func sessionsLeft(n int) string {
	if n == 0 {
		return ""
	}
	return " · " + plural(n, "session") + " left"
}

// onBind is called when a connection completes a bind.
func (s *Server) onBind(c *Connection, systemID string) {
	s.metrics.NorthboundConnections.Set(float64(s.connectionCount()))
	s.logger.Info("engine bound",
		zap.String("conn_id", systemID),
		zap.String("remote", c.conn.RemoteAddr().String()),
	)
	s.Events.Add(EventOK, systemID+" bound · "+bindModeName(c.BindMode))
}

// Kick closes the bound sessions of systemID and returns how many there were.
// The client may bind again; to keep it out, disable its account first.
func (s *Server) Kick(systemID string) int {
	s.connMu.RLock()
	list := s.conns[systemID]
	s.connMu.RUnlock()
	n := 0
	for _, c := range list {
		if c.IsBound() {
			_ = c.Close()
			n++
		}
	}
	return n
}

// onSubmit handles submit_sm from an engine.
func (s *Server) onSubmit(c *Connection, seqNum uint32, body []byte) {
	if s.router == nil {
		s.logger.Error("no router configured")
		return
	}
	s.router.handleSubmit(c, c.ID, seqNum, body)
}

// onDeliverResp handles deliver_sm_resp from an engine.
func (s *Server) onDeliverResp(c *Connection, seqNum uint32, status uint32) {
	c.ResolveDeliverResp(seqNum, status)
}

// GetConnection returns a bound session of a client, or nil if it has none.
func (s *Server) GetConnection(connID string) *Connection {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	for _, c := range s.conns[connID] {
		if c.IsBound() {
			return c
		}
	}
	return nil
}

// canReceive reports whether a client has a session that can receive.
func (s *Server) canReceive(connID string) bool {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	return slices.ContainsFunc(s.conns[connID], (*Connection).receives)
}

// receiver returns the next session of a client that can receive, in turn.
func (s *Server) receiver(connID string) *Connection {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	list := s.conns[connID]
	if len(list) == 0 {
		return nil
	}
	cursor := s.next[connID]
	if cursor == nil {
		return nil
	}
	n := cursor.Load()
	for i := range uint64(len(list)) {
		if c := list[(n+i)%uint64(len(list))]; c.receives() {
			cursor.Store(n + i + 1)
			return c
		}
	}
	return nil
}

// clientRate counts the submits of a client in one second.
type clientRate struct {
	second int64
	count  int
}

// takeTPS counts a submit of a client, over all its sessions, unless it has
// made limit of them in this second already; then it returns false.
func (s *Server) takeTPS(connID string, limit int, now time.Time) bool {
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	r := s.rates[connID]
	if r.second != now.Unix() {
		r = clientRate{second: now.Unix()}
	}
	if r.count >= limit {
		return false
	}
	r.count++
	s.rates[connID] = r
	return true
}

// DisconnectedAt returns when a client lost its last session that can receive, and
// whether the disconnect is recent enough to still wait for reconnection.
func (s *Server) DisconnectedAt(connID string) (time.Time, bool) {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	t, ok := s.disconnects[connID]
	return t, ok
}

// DeliverToConn sends a deliver_sm PDU to a specific engine connection and
// waits for the engine's deliver_sm_resp (ACK). This ensures at-least-once
// delivery: the caller knows whether the engine actually processed the PDU,
// not just whether the TCP write succeeded.
//
// Returns the sequence number used, or an error if the connection is gone,
// the write fails, or the engine NACKs/doesn't respond within 10 seconds.
func (s *Server) DeliverToConn(connID string, body []byte) (uint32, error) {
	c := s.receiver(connID)
	if c == nil {
		return 0, fmt.Errorf("%s has no session that can receive", connID)
	}

	// Allocate sequence number and register wait BEFORE sending to avoid
	// a race where the response arrives before we start listening.
	seqNum := c.seqNum.Add(1)
	ackCh := c.RegisterDeliverWait(seqNum)

	pdu := &smpp.PDU{
		CommandID:      smpp.CmdDeliverSM,
		CommandStatus:  smpp.StatusOK,
		SequenceNumber: seqNum,
		Body:           body,
	}
	if err := c.WritePDU(pdu); err != nil {
		c.pendingDelivers.Delete(seqNum)
		return 0, err
	}

	// Wait for engine to ACK the deliver_sm.
	select {
	case status := <-ackCh:
		if status == smpp.StatusOK {
			return seqNum, nil
		}
		return seqNum, &deliverNack{status}
	case <-time.After(10 * time.Second):
		c.pendingDelivers.Delete(seqNum)
		return seqNum, fmt.Errorf("deliver_sm_resp timeout")
	}
}

// deliverNack is a negative deliver_sm_resp.
type deliverNack struct{ status uint32 }

func (e *deliverNack) Error() string { return "deliver_sm NACKed: " + FormatError(e.status) }

// RoundRobinConnID returns the connID of a client that can receive, "" if none
// can.
func (s *Server) RoundRobinConnID() string {
	s.connMu.RLock()
	defer s.connMu.RUnlock()

	for c := range s.sessions() {
		if c.receives() {
			return c.ID
		}
	}
	return ""
}

// boundConnections returns the bound connections.
func (s *Server) boundConnections() []*Connection {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	out := make([]*Connection, 0, len(s.conns))
	for c := range s.sessions() {
		if c.IsBound() {
			out = append(out, c)
		}
	}
	return out
}

// BoundConnectionIDs returns a list of all currently bound connection IDs.
func (s *Server) BoundConnectionIDs() []string {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	ids := make([]string, 0, len(s.conns))
	for id, list := range s.conns {
		if slices.ContainsFunc(list, (*Connection).IsBound) {
			ids = append(ids, id)
		}
	}
	return ids
}

// RunEnquireLink sends periodic enquire_link PDUs to all bound connections
// to keep the SMPP sessions alive. Called as a goroutine.
func (s *Server) RunEnquireLink(ctx context.Context) {
	interval := time.Duration(s.cfg.EnquireLinkSec) * time.Second
	if interval <= 0 {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.connMu.RLock()
			conns := make([]*Connection, 0, len(s.conns))
			for c := range s.sessions() {
				if c.IsBound() {
					conns = append(conns, c)
				}
			}
			s.connMu.RUnlock()

			for _, c := range conns {
				seq := c.seqNum.Add(1)
				pdu := &smpp.PDU{
					CommandID:      smpp.CmdEnquireLink,
					CommandStatus:  smpp.StatusOK,
					SequenceNumber: seq,
				}
				if err := c.WritePDU(pdu); err != nil {
					s.logger.Debug("enquire_link failed",
						zap.String("conn_id", c.ID),
						zap.Error(err),
					)
				}
			}
		case <-ctx.Done():
			return
		}
	}
}

// RunStaleChecker periodically checks for idle connections and closes them.
// A connection is stale if no PDU has been received for IdleTimeoutSec.
func (s *Server) RunStaleChecker(ctx context.Context) {
	timeout := time.Duration(s.cfg.IdleTimeoutSec) * time.Second
	if timeout <= 0 {
		return
	}

	// Check every half the idle timeout.
	ticker := time.NewTicker(timeout / 2)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			now := time.Now()
			s.connMu.RLock()
			var stale []*Connection
			for c := range s.sessions() {
				if c.IsBound() && now.Sub(c.LastActivity()) > timeout {
					stale = append(stale, c)
				}
			}
			s.connMu.RUnlock()

			for _, c := range stale {
				s.logger.Info("closing stale connection",
					zap.String("conn_id", c.ID),
					zap.Duration("idle", now.Sub(c.LastActivity())),
				)
				_ = c.Close()
			}
		case <-ctx.Done():
			return
		}
	}
}

func (s *Server) connectionCount() int {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	count := 0
	for c := range s.sessions() {
		if c.IsBound() {
			count++
		}
	}
	return count
}

// ConnectionCount returns the number of active bound connections (public).
func (s *Server) ConnectionCount() int {
	return s.connectionCount()
}

// ConnectionInfo describes a northbound engine connection for the admin API.
type ConnectionInfo struct {
	ID           string    `json:"id"`
	SystemID     string    `json:"system_id"`
	RemoteAddr   string    `json:"remote_addr"`
	BoundSince   time.Time `json:"bound_since"`
	InFlight     int32     `json:"in_flight"`
	BindMode     string    `json:"bind_mode"`
	TotalSubmits uint64    `json:"total_submits"`
	CurrentTPS   uint64    `json:"current_tps"`
}

// ConnectionDetail extends ConnectionInfo with optional client config details.
type ConnectionDetail struct {
	ConnectionInfo
	Config *ConnectionConfigSummary `json:"config,omitempty"`
}

// ConnectionConfigSummary is a safe subset of ConnectionConfig for API responses.
type ConnectionConfigSummary struct {
	SystemID         string   `json:"system_id"`
	Description      string   `json:"description"`
	Enabled          bool     `json:"enabled"`
	MaxTPS           int      `json:"max_tps"`
	CostPerSMS       float64  `json:"cost_per_sms"`
	AllowedPrefixes  []string `json:"allowed_prefixes"`
	AllowedIPs       []string `json:"allowed_ips"`
	MaxBinds         int      `json:"max_binds"`
	AllowedBindModes []string `json:"allowed_bind_modes"`
}

// GetConnectionDetail returns the details of a client: of its first session,
// with the counters added up over all of them.
func (s *Server) GetConnectionDetail(connID string) *ConnectionDetail {
	s.connMu.RLock()
	defer s.connMu.RUnlock()

	i := slices.IndexFunc(s.conns[connID], (*Connection).IsBound)
	if i < 0 {
		return nil
	}
	c := s.conns[connID][i]

	detail := &ConnectionDetail{
		ConnectionInfo: ConnectionInfo{
			ID:           c.ID,
			SystemID:     c.SystemID,
			RemoteAddr:   c.conn.RemoteAddr().String(),
			BoundSince:   c.createdAt,
			InFlight:     c.InFlightCount(),
			BindMode:     bindModeName(c.BindMode),
			TotalSubmits: c.TotalSubmits(),
			CurrentTPS:   c.CurrentTPS(),
		},
	}

	for _, other := range s.conns[connID] {
		if other != c && other.IsBound() {
			detail.InFlight += other.InFlightCount()
			detail.TotalSubmits += other.TotalSubmits()
			detail.CurrentTPS += other.CurrentTPS()
		}
	}

	if c.connConfig != nil {
		detail.Config = &ConnectionConfigSummary{
			SystemID:         c.connConfig.SystemID,
			Description:      c.connConfig.Description,
			Enabled:          c.connConfig.Enabled,
			MaxTPS:           c.connConfig.MaxTPS,
			CostPerSMS:       c.connConfig.CostPerSMS,
			AllowedPrefixes:  c.connConfig.AllowedPrefixes,
			AllowedIPs:       c.connConfig.AllowedIPs,
			MaxBinds:         c.connConfig.MaxBinds,
			AllowedBindModes: c.connConfig.AllowedBindModes,
		}
	}

	return detail
}

// ListConnections returns details of all bound connections.
func (s *Server) ListConnections() []ConnectionInfo {
	s.connMu.RLock()
	defer s.connMu.RUnlock()

	result := make([]ConnectionInfo, 0, len(s.conns))
	for c := range s.sessions() {
		if !c.IsBound() {
			continue
		}
		result = append(result, ConnectionInfo{
			ID:           c.ID,
			SystemID:     c.SystemID,
			RemoteAddr:   c.conn.RemoteAddr().String(),
			BoundSince:   c.createdAt,
			InFlight:     c.InFlightCount(),
			BindMode:     bindModeName(c.BindMode),
			TotalSubmits: c.TotalSubmits(),
			CurrentTPS:   c.CurrentTPS(),
		})
	}
	return result
}
