package smpp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// PoolConfig configures the SMPP connection pool.
type PoolConfig struct {
	Connections      int           // number of SMPP connections (default 1)
	WindowSize       int           // max outstanding submits per connection (default 10)
	MaxTPS           int           // max submits per second over all connections, evenly spaced (default 0: no limit)
	DeliverWorkers   int           // goroutines per connection for DLR/MO handling (default 8)
	DeliverQueueSize int           // per-connection deliver queue buffer (default 25000)
	ReconnectDelay   time.Duration // delay between reconnect attempts (default 5s)
	SubmitTimeout    time.Duration // how long a submit waits for a connection with room in its window (default 60s)
}

// Pool manages multiple SMPP connections with windowed submits.
//
// The pool owns its clients and their reconnect loops, one each, so that a
// member that cannot reconnect does not hold up the others: Close stops the
// loops, waits for them, then closes every client.
type Pool struct {
	config     Config
	poolConfig PoolConfig
	handler    DeliverHandler
	logger     *zap.Logger
	conns      []*poolConn
	nextConn   uint64        // round-robin counter
	freed      chan struct{} // a token per place that became free, for Reserve
	pace       pacer
	stats      poolStats
	mu         sync.RWMutex
	sharing    sync.Mutex // SetShare

	ctx    context.Context // cancelled by Close
	cancel context.CancelFunc
	loops  sync.WaitGroup // the reconnect loops

	sending context.Context // cancelled by StopSending and Close
	noMore  context.CancelFunc
}

type poolConn struct {
	client *Client
	window chan struct{} // buffered channel of size WindowSize
	index  int

	tried   bool               // Connect has made its first attempt
	leaving atomic.Bool        // takes no more submits
	end     context.CancelFunc // of its reconnect loop
	ended   chan struct{}
}

// DefaultPoolConfig returns the defaults of PoolConfig. One connection with a
// window of 10 is what operators and aggregators allow without asking. The
// rate is part of every agreement and has no default that suits all of them:
// set MaxTPS to it.
func DefaultPoolConfig() PoolConfig {
	return PoolConfig{
		Connections:    1,
		WindowSize:     10,
		DeliverWorkers: 8,
		ReconnectDelay: 5 * time.Second,
		SubmitTimeout:  60 * time.Second,
	}
}

// NewPool creates a new SMPP connection pool.
// If smppConfig is a single Config, it's replicated for all connections.
// The handler is shared across all connections (for DLR/MO dispatch).
func NewPool(smppConfig Config, poolConfig PoolConfig, handler DeliverHandler, logger *zap.Logger) *Pool {
	if poolConfig.Connections <= 0 {
		poolConfig.Connections = DefaultPoolConfig().Connections
	}
	if poolConfig.WindowSize <= 0 {
		poolConfig.WindowSize = DefaultPoolConfig().WindowSize
	}
	if poolConfig.DeliverWorkers <= 0 {
		poolConfig.DeliverWorkers = DefaultPoolConfig().DeliverWorkers
	}
	if poolConfig.ReconnectDelay <= 0 {
		poolConfig.ReconnectDelay = DefaultPoolConfig().ReconnectDelay
	}
	if poolConfig.SubmitTimeout <= 0 {
		poolConfig.SubmitTimeout = DefaultPoolConfig().SubmitTimeout
	}

	p := &Pool{
		config:     smppConfig,
		poolConfig: poolConfig,
		handler:    handler,
		logger:     logger,
		freed:      make(chan struct{}, poolConfig.Connections*poolConfig.WindowSize),
	}
	p.pace.turn = make(chan struct{}, 1)
	p.setRate(poolConfig.Connections)
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.sending, p.noMore = context.WithCancel(p.ctx)
	return p
}

// Connect creates poolConfig.Connections Client instances and connects each one
// with staggered delays to avoid thundering herd. It starts the background
// reconnect loops. Returns an error only if ALL connections fail; nothing is
// left running then.
func (p *Pool) Connect(ctx context.Context) error {
	return p.ConnectShare(ctx, p.poolConfig.Connections)
}

// ConnectShare is Connect for one of several programs that share the connections
// and the rate agreed with the SMSC (Connections and MaxTPS, for all of them
// together): this one opens n of the connections and sends at n/Connections of
// MaxTPS. With 0 it opens none, until SetShare.
func (p *Pool) ConnectShare(ctx context.Context, n int) error {
	p.sharing.Lock()
	defer p.sharing.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	n = min(max(n, 0), p.poolConfig.Connections)
	p.setRate(n)

	p.conns = make([]*poolConn, n)
	successCount := 0

	for i := range n {
		// Stagger connection attempts to avoid thundering herd.
		if i > 0 {
			select {
			case <-ctx.Done():
				p.conns = p.conns[:i] // no nil members
				if successCount > 0 {
					p.startReconnectLoops(p.conns)
					return nil
				}
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}

		pc := p.newConn(i)
		p.conns[i], pc.tried = pc, true

		if err := pc.client.Connect(ctx); err != nil {
			p.logger.Warn("failed to connect pool member",
				zap.Int("index", i),
				zap.Error(err),
			)
			continue
		}

		successCount++
		p.logger.Info("pool connection established",
			zap.Int("index", i),
			zap.Int("total", successCount),
		)
	}

	if successCount == 0 && n > 0 {
		return fmt.Errorf("all %d pool connections failed", n)
	}

	p.startReconnectLoops(p.conns)

	p.logger.Info("SMPP pool connected",
		zap.Int("active", successCount),
		zap.Int("here", n),
		zap.Int("total", p.poolConfig.Connections),
	)

	return nil
}

// Drop ends every connection at once, without waiting for answers, like
// SetShare(0).
func (p *Pool) Drop() {
	p.mu.Lock()
	gone := p.conns
	if p.ctx.Err() != nil || len(gone) == 0 {
		p.mu.Unlock()
		return
	}
	p.conns = []*poolConn{}
	for _, c := range gone {
		c.leaving.Store(true)
		c.end()
	}
	p.mu.Unlock()
	for _, c := range gone {
		<-c.ended
		_ = c.client.Close()
	}
}

func (p *Pool) newConn(i int) *poolConn {
	return &poolConn{
		client: NewClientWithWorkers(p.config, p.handler, p.poolConfig.DeliverWorkers, p.poolConfig.DeliverQueueSize, p.logger.With(zap.Int("conn_index", i))),
		window: make(chan struct{}, p.poolConfig.WindowSize),
		index:  i,
	}
}

// setRate sets the rate for n of the connections.
func (p *Pool) setRate(n int) {
	if p.poolConfig.MaxTPS > 0 && n > 0 {
		p.pace.gap.Store(int64(time.Second) * int64(p.poolConfig.Connections) / int64(p.poolConfig.MaxTPS) / int64(n))
	}
}

// SetShare changes how many of the connections this program has (ConnectShare).
// New ones connect in the background. One that ends takes no more submits, waits
// for the answers it still gets, and unbinds; SetShare returns when that is done,
// so that another program can have it then.
func (p *Pool) SetShare(n int) {
	p.sharing.Lock()
	defer p.sharing.Unlock()
	p.mu.Lock()
	n = min(max(n, 0), p.poolConfig.Connections)
	old := p.conns
	if p.ctx.Err() != nil || n == len(old) {
		p.mu.Unlock()
		return
	}
	p.setRate(n)
	if n > len(old) {
		conns := slices.Clone(old)
		used := map[int]bool{}
		for _, c := range old {
			used[c.index] = true
		}
		for i := 0; len(conns) < n; i++ {
			if !used[i] {
				conns = append(conns, p.newConn(i))
			}
		}
		p.conns = conns
		p.startReconnectLoops(conns[len(old):])
		p.mu.Unlock()
		return
	}
	// Those that are not bound go first.
	conns := slices.Clone(old)
	slices.SortStableFunc(conns, func(a, b *poolConn) int {
		switch x, y := a.client.IsBound(), b.client.IsBound(); {
		case x == y:
			return 0
		case x:
			return -1
		default:
			return 1
		}
	})
	gone := conns[n:]
	p.conns = conns[:n:n]
	for _, c := range gone {
		c.leaving.Store(true)
		c.end()
	}
	p.mu.Unlock()

	var wg sync.WaitGroup
	for _, c := range gone {
		wg.Go(func() {
			<-c.ended
			for range cap(c.window) { // a place for each answer that comes
				select {
				case c.window <- struct{}{}:
				case <-p.ctx.Done():
				}
			}
			if err := c.client.Close(); err != nil {
				p.logger.Debug("closing a pool member", zap.Int("index", c.index), zap.Error(err))
			}
		})
	}
	wg.Wait()
}

var errStopped = fmt.Errorf("the pool sends no more, it is closed or stopping: %w", ErrNotBound)

// errNoRoom: every window was full for SubmitTimeout, or nothing was bound.
var errNoRoom = errors.New("no bound connections with available window capacity")

// Submit sends an SMS on the next connection with room in its window and waits
// for the response. If every window is full it waits up to SubmitTimeout.
func (p *Pool) Submit(req *SubmitRequest) (*SubmitResponse, error) {
	s, err := p.Reserve()
	if err != nil {
		return nil, err
	}
	return s.send(func(c *Client) (*SubmitResponse, error) { return c.Submit(req) })
}

// SubmitRaw sends a pre-built submit_sm body as it is, like Submit.
func (p *Pool) SubmitRaw(body []byte) (*SubmitResponse, error) {
	s, err := p.Reserve()
	if err != nil {
		return nil, err
	}
	return s.SubmitRaw(body)
}

// Slot is the right to send one submit_sm now: a place in the window of a
// connection, and its turn under MaxTPS. Use it at once, or Release it.
type Slot struct {
	p    *Pool
	conn *poolConn
}

// Reserve waits for a place in the window of a bound connection, at most
// SubmitTimeout, and then for the message's turn under MaxTPS. A caller that
// records what it sends does so between Reserve and SubmitRaw: until then
// nothing is on its way.
func (p *Pool) Reserve() (*Slot, error) { return p.ReserveUnless(nil) }

// ReserveUnless is Reserve for a caller that may have another SMSC for the
// message. While no connection is bound it asks leave, and ends with
// ErrNotBound once that returns true. Without one (nil) the message waits for
// the connection to come back.
func (p *Pool) ReserveUnless(leave func() bool) (*Slot, error) {
	p.mu.RLock()
	conns := p.conns
	p.mu.RUnlock()
	if conns == nil {
		return nil, fmt.Errorf("pool not connected")
	}
	if p.sending.Err() != nil {
		return nil, errStopped
	}
	s := p.tryReserve()
	for {
		if s == nil {
			p.stats.windowWaits.Add(1)
			p.stats.waitingWindow.Add(1)
			var err error
			s, err = p.awaitSlot(leave)
			p.stats.waitingWindow.Add(-1)
			if err != nil {
				return nil, err
			}
		}
		if err := p.awaitTurn(leave); err != nil {
			s.Release()
			return nil, err
		}
		if s.conn.client.IsBound() {
			return s, nil
		}
		// The connection was lost during the wait: another one takes the message,
		// now if it has room, otherwise later with a new turn.
		s.Release()
		if s = p.tryReserve(); s != nil {
			return s, nil
		}
	}
}

// tryReserve takes a place on the next bound connection that has one, round
// robin; nil if none has.
func (p *Pool) tryReserve() *Slot {
	p.mu.RLock()
	conns := p.conns
	p.mu.RUnlock()
	n := uint64(len(conns))
	start := atomic.AddUint64(&p.nextConn, 1)
	for i := range n {
		conn := conns[(start+i)%n]
		if !conn.client.IsBound() || conn.leaving.Load() {
			continue
		}
		select {
		case conn.window <- struct{}{}:
			return &Slot{p: p, conn: conn}
		default:
		}
	}
	return nil
}

// rebindCheck is how often a waiting submit looks for a connection that bound
// again; a place that becomes free wakes it at once.
const rebindCheck = 50 * time.Millisecond

// lost reports whether no connection is bound and the message goes elsewhere.
func (p *Pool) lost(leave func() bool) bool {
	return leave != nil && p.ActiveConnections() == 0 && leave()
}

func (p *Pool) awaitSlot(leave func() bool) (*Slot, error) {
	deadline := time.NewTimer(p.poolConfig.SubmitTimeout)
	defer deadline.Stop()
	check := time.NewTicker(rebindCheck)
	defer check.Stop()
	for {
		select {
		case <-p.freed:
		case <-check.C:
		case <-p.sending.Done():
			return nil, errStopped
		case <-deadline.C:
			return nil, errNoRoom
		}
		if s := p.tryReserve(); s != nil {
			return s, nil
		}
		if p.lost(leave) {
			return nil, ErrNotBound
		}
	}
}

// SubmitRaw sends the message the slot was reserved for and waits for the
// response. The slot is free again afterwards.
func (s *Slot) SubmitRaw(body []byte) (*SubmitResponse, error) {
	return s.send(func(c *Client) (*SubmitResponse, error) { return c.SubmitRaw(body) })
}

func (s *Slot) send(f func(*Client) (*SubmitResponse, error)) (*SubmitResponse, error) {
	defer s.Release()
	if s.p.sending.Err() != nil {
		return nil, errStopped
	}
	s.p.stats.inFlight.Add(1)
	defer s.p.stats.inFlight.Add(-1)
	return f(s.conn.client)
}

// Release gives the slot back unused.
func (s *Slot) Release() {
	<-s.conn.window
	select {
	case s.p.freed <- struct{}{}:
	default: // as many tokens as places: whoever waits finds one
	}
}

// awaitTurn waits until the next submit may go under MaxTPS. It fails when the
// pool sends no more, or when its connections are gone and leave says so.
func (p *Pool) awaitTurn(leave func() bool) error {
	if p.pace.gap.Load() == 0 {
		return nil
	}
	waited := false
	wait := func() {
		if !waited {
			waited = true
			p.stats.rateWaits.Add(1)
			p.stats.waitingRate.Add(1)
		}
	}
	defer func() {
		if waited {
			p.stats.waitingRate.Add(-1)
		}
	}()
	select {
	case p.pace.turn <- struct{}{}:
	default:
		wait()
		check := time.NewTicker(rebindCheck)
		defer check.Stop()
		for first := false; !first; {
			select {
			case p.pace.turn <- struct{}{}:
				first = true
			case <-check.C:
				if p.lost(leave) {
					return ErrNotBound
				}
			case <-p.sending.Done():
				return errStopped
			}
		}
	}
	defer func() { <-p.pace.turn }()
	if d := p.pace.next(time.Now()); d > 0 {
		wait()
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-p.sending.Done():
		}
	}
	if p.sending.Err() != nil {
		return errStopped
	}
	return nil
}

// pacer spaces submits evenly: gap apart, no bursts after a pause. An SMSC
// that counts per second then never counts more than the agreed rate. Submits
// take their turn one after the other, so that those that waited while the
// process stood still do not all go when it runs again.
type pacer struct {
	gap  atomic.Int64  // a time.Duration; 0: no limit
	turn chan struct{} // held by the submit whose turn is next
	free time.Time     // when the next submit may go; under turn
}

// timerSlack is how far behind its schedule the pacer may catch up. Timers fire
// a little late; without it the rate would stay below MaxTPS.
const timerSlack = 5 * time.Millisecond

// next takes the next turn and returns how long it is away.
func (l *pacer) next(now time.Time) time.Duration {
	gap := time.Duration(l.gap.Load())
	if earliest := now.Add(-timerSlack); l.free.Before(earliest) {
		l.free = earliest
		if gap > timerSlack {
			l.free = now
		}
	}
	d := l.free.Sub(now)
	l.free = l.free.Add(gap)
	return d
}

type poolStats struct {
	inFlight, waitingWindow, waitingRate atomic.Int64
	windowWaits, rateWaits               atomic.Uint64
}

// PoolStats says how full a pool is and which limit holds submits back.
type PoolStats struct {
	Connections   int    // connections of the pool that this program has
	Bound         int    // of these, bound now
	InFlight      int    // submits sent and not answered yet
	Window        int    // window size times connections, bound or not
	WaitingWindow int    // submits waiting for a place in a window now
	WaitingRate   int    // submits waiting for their turn under MaxTPS now
	WindowWaits   uint64 // submits that had to wait for a place, since the start
	RateWaits     uint64 // submits that had to wait for their turn, since the start
}

// Stats returns the state of the pool.
func (p *Pool) Stats() PoolStats {
	used, size := p.Window()
	p.mu.RLock()
	conns := len(p.conns)
	p.mu.RUnlock()
	return PoolStats{Connections: conns, Bound: p.ActiveConnections(), InFlight: used, Window: size,
		WaitingWindow: int(p.stats.waitingWindow.Load()), WaitingRate: int(p.stats.waitingRate.Load()),
		WindowWaits: p.stats.windowWaits.Load(), RateWaits: p.stats.rateWaits.Load()}
}

// Congestion returns the highest congestion_state that a bound connection got
// last, and when the oldest of them came. It is NoCongestionState if the SMSC
// does not report it on one of them, or nothing is known yet (zero time).
func (p *Pool) Congestion() (state int, at time.Time) {
	p.mu.RLock()
	conns := p.conns
	p.mu.RUnlock()
	state, none := NoCongestionState, false
	for _, c := range conns {
		if !c.client.IsBound() {
			continue
		}
		v, t := c.client.Congestion()
		if t.IsZero() {
			return NoCongestionState, t
		}
		none = none || v == NoCongestionState
		if state = max(state, v); at.IsZero() || t.Before(at) {
			at = t
		}
	}
	if none {
		state = NoCongestionState
	}
	return state, at
}

// EnquireLink sends an enquire_link on every bound connection and waits for the
// answers (see Client.EnquireLink for timeout). They bring the congestion_state.
func (p *Pool) EnquireLink(timeout time.Duration) {
	p.mu.RLock()
	conns := p.conns
	p.mu.RUnlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		if c.client.IsBound() {
			wg.Go(func() { _ = c.client.EnquireLink(timeout) })
		}
	}
	wg.Wait()
}

// QuerySM asks the SMSC on a bound connection where a message is that was sent
// from the source address of the pool (Submit).
func (p *Pool) QuerySM(messageID string) (*QuerySMResponse, error) {
	return p.QuerySMFrom(messageID, p.config.SourceAddr, p.config.SourceAddrTON, p.config.SourceAddrNPI)
}

// QuerySMFrom is QuerySM for a message with another source address (SubmitRaw).
func (p *Pool) QuerySMFrom(messageID, sourceAddr string, sourceTON, sourceNPI byte) (*QuerySMResponse, error) {
	p.mu.RLock()
	conns := p.conns
	p.mu.RUnlock()
	for _, c := range conns {
		if c.client.IsBound() {
			return c.client.QuerySM(messageID, sourceAddr, sourceTON, sourceNPI)
		}
	}
	return nil, ErrNotBound
}

// StopSending makes every submit that is not on the wire yet fail, also those
// that wait for room in a window or for their turn under MaxTPS. Those sent still get their responses.
func (p *Pool) StopSending() { p.noMore() }

// Close shuts down the pool: stops the reconnect loops (an attempt in progress
// is cancelled) and waits for them, then closes all client connections.
// Returns the first error encountered.
func (p *Pool) Close() error {
	p.cancel()
	p.mu.Lock() // a Connect in progress finishes first
	conns := p.conns
	p.mu.Unlock()
	p.loops.Wait()

	var firstErr error
	for _, conn := range conns {
		if err := conn.client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

// startReconnectLoops runs a reconnect loop per member unless the pool is
// closed. Callers hold p.mu, which Close takes after cancelling.
func (p *Pool) startReconnectLoops(conns []*poolConn) {
	if p.ctx.Err() != nil {
		return
	}
	for _, conn := range conns {
		var ctx context.Context
		ctx, conn.end = context.WithCancel(p.ctx)
		conn.ended = make(chan struct{})
		p.loops.Add(1)
		go p.reconnectLoop(ctx, conn)
	}
}

// reconnectLoop connects one member again whenever it is unbound. The members
// start their loops staggered, so that they do not all bind at once after an
// outage.
func (p *Pool) reconnectLoop(ctx context.Context, conn *poolConn) {
	defer p.loops.Done()
	defer close(conn.ended)
	defer conn.end()
	select {
	case <-ctx.Done():
		return
	case <-time.After(time.Duration(conn.index) * 200 * time.Millisecond % p.poolConfig.ReconnectDelay):
	}
	ticker := time.NewTicker(p.poolConfig.ReconnectDelay)
	defer ticker.Stop()

	if !conn.tried { // one of SetShare
		p.reconnect(ctx, conn)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		p.reconnect(ctx, conn)
	}
}

func (p *Pool) reconnect(ctx context.Context, conn *poolConn) {
	if conn.client.IsBound() {
		return
	}
	p.logger.Info("attempting to connect pool member", zap.Int("index", conn.index))
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := conn.client.Connect(ctx); err != nil {
		p.logger.Warn("reconnect failed", zap.Int("index", conn.index), zap.Error(err))
	} else {
		p.logger.Info("reconnect successful", zap.Int("index", conn.index))
	}
}

// ActiveConnections returns the count of currently bound connections in the pool.
func (p *Pool) ActiveConnections() int {
	p.mu.RLock()
	conns := p.conns
	p.mu.RUnlock()

	count := 0
	for _, conn := range conns {
		if conn.client.IsBound() {
			count++
		}
	}
	return count
}

// Window returns the submits waiting for their response and the window size,
// both summed over all connections of the pool, bound or not.
func (p *Pool) Window() (used, size int) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, conn := range p.conns {
		size += cap(conn.window)
	}
	return int(p.stats.inFlight.Load()), size
}

// WindowUtilization returns the ratio of used window slots to total window
// capacity across all connections. Useful for observability and metrics.
func (p *Pool) WindowUtilization() float64 {
	used, size := p.Window()
	if size == 0 {
		return 0
	}
	return float64(used) / float64(size)
}
