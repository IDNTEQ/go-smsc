package smpp

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// PoolConfig configures the SMPP connection pool.
type PoolConfig struct {
	Connections      int           // number of SMPP connections (default 5)
	WindowSize       int           // max outstanding submits per connection (default 10)
	DeliverWorkers   int           // goroutines per connection for DLR/MO handling (default 8)
	DeliverQueueSize int           // per-connection deliver queue buffer (default 25000)
	ReconnectDelay   time.Duration // delay between reconnect attempts (default 5s)
	SubmitTimeout    time.Duration // deadline for finding a connection with window capacity (default 60s)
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
	nextConn   uint64 // round-robin counter
	mu         sync.RWMutex

	ctx    context.Context // cancelled by Close
	noMore atomic.Bool     // StopSending
	cancel context.CancelFunc
	loops  sync.WaitGroup // the reconnect loops
}

type poolConn struct {
	client *Client
	window chan struct{} // buffered channel of size WindowSize
	index  int
}

// DefaultPoolConfig returns a PoolConfig with sensible defaults.
func DefaultPoolConfig() PoolConfig {
	return PoolConfig{
		Connections:    5,
		WindowSize:     1000,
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
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	return p
}

// Connect creates poolConfig.Connections Client instances and connects each one
// with staggered delays to avoid thundering herd. It starts the background
// reconnect loops. Returns an error only if ALL connections fail; nothing is
// left running then.
func (p *Pool) Connect(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.conns = make([]*poolConn, p.poolConfig.Connections)
	successCount := 0

	for i := 0; i < p.poolConfig.Connections; i++ {
		// Stagger connection attempts to avoid thundering herd.
		if i > 0 {
			select {
			case <-ctx.Done():
				p.conns = p.conns[:i] // no nil members
				if successCount > 0 {
					p.startReconnectLoops()
					return nil
				}
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}

		client := NewClientWithWorkers(p.config, p.handler, p.poolConfig.DeliverWorkers, p.poolConfig.DeliverQueueSize, p.logger.With(zap.Int("conn_index", i)))
		pc := &poolConn{
			client: client,
			window: make(chan struct{}, p.poolConfig.WindowSize),
			index:  i,
		}
		p.conns[i] = pc

		if err := client.Connect(ctx); err != nil {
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

	if successCount == 0 {
		return fmt.Errorf("all %d pool connections failed", p.poolConfig.Connections)
	}

	p.startReconnectLoops()

	p.logger.Info("SMPP pool connected",
		zap.Int("active", successCount),
		zap.Int("total", p.poolConfig.Connections),
	)

	return nil
}

// Submit sends an SMS via a pool connection using round-robin selection with
// windowed back-pressure. If all windows are full, sleeps briefly and retries
// until the submit timeout expires.
func (p *Pool) Submit(req *SubmitRequest) (*SubmitResponse, error) {
	p.mu.RLock()
	conns := p.conns
	p.mu.RUnlock()

	if len(conns) == 0 {
		return nil, fmt.Errorf("pool not connected")
	}

	numConns := uint64(len(conns))
	deadline := time.Now().Add(p.poolConfig.SubmitTimeout)

	for !p.noMore.Load() {
		// Try each connection starting from the round-robin position.
		start := atomic.AddUint64(&p.nextConn, 1)
		for i := uint64(0); i < numConns; i++ {
			idx := (start + i) % numConns
			conn := conns[idx]

			if !conn.client.IsBound() {
				continue
			}

			select {
			case conn.window <- struct{}{}:
				resp, err := conn.client.Submit(req)
				<-conn.window
				return resp, err
			default:
			}
		}

		if p.ctx.Err() != nil || time.Now().After(deadline) { // closed: nothing was sent
			break
		}

		// All windows full — sleep briefly and retry. No goroutine overhead.
		time.Sleep(5 * time.Millisecond)
	}

	return nil, fmt.Errorf("no bound connections with available window capacity")
}

// SubmitRaw sends a pre-built submit_sm body as-is via a pool connection.
// Uses the same round-robin windowed selection as Submit.
func (p *Pool) SubmitRaw(body []byte) (*SubmitResponse, error) {
	p.mu.RLock()
	conns := p.conns
	p.mu.RUnlock()

	if len(conns) == 0 {
		return nil, fmt.Errorf("pool not connected")
	}

	numConns := uint64(len(conns))
	deadline := time.Now().Add(p.poolConfig.SubmitTimeout)

	for !p.noMore.Load() {
		start := atomic.AddUint64(&p.nextConn, 1)
		for i := uint64(0); i < numConns; i++ {
			idx := (start + i) % numConns
			conn := conns[idx]

			if !conn.client.IsBound() {
				continue
			}

			select {
			case conn.window <- struct{}{}:
				resp, err := conn.client.SubmitRaw(body)
				<-conn.window
				return resp, err
			default:
			}
		}

		if p.ctx.Err() != nil || time.Now().After(deadline) { // closed: nothing was sent
			break
		}

		// All windows full — sleep briefly and retry. No goroutine overhead.
		time.Sleep(5 * time.Millisecond)
	}

	return nil, fmt.Errorf("no bound connections with available window capacity")
}

// StopSending makes every submit that is not on the wire yet fail, also those
// that wait for window room. Those sent still get their responses.
func (p *Pool) StopSending() { p.noMore.Store(true) }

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
func (p *Pool) startReconnectLoops() {
	if p.ctx.Err() != nil {
		return
	}
	for _, conn := range p.conns {
		p.loops.Add(1)
		go p.reconnectLoop(conn)
	}
}

// reconnectLoop connects one member again whenever it is unbound. The members
// start their loops staggered, so that they do not all bind at once after an
// outage.
func (p *Pool) reconnectLoop(conn *poolConn) {
	defer p.loops.Done()
	select {
	case <-p.ctx.Done():
		return
	case <-time.After(time.Duration(conn.index) * 200 * time.Millisecond % p.poolConfig.ReconnectDelay):
	}
	ticker := time.NewTicker(p.poolConfig.ReconnectDelay)
	defer ticker.Stop()

	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
		}
		if conn.client.IsBound() {
			continue
		}
		p.logger.Info("attempting to reconnect pool member", zap.Int("index", conn.index))
		ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
		if err := conn.client.Connect(ctx); err != nil {
			p.logger.Warn("reconnect failed", zap.Int("index", conn.index), zap.Error(err))
		} else {
			p.logger.Info("reconnect successful", zap.Int("index", conn.index))
		}
		cancel()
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
	conns := p.conns
	p.mu.RUnlock()

	for _, conn := range conns {
		size += cap(conn.window)
		used += len(conn.window)
	}
	return used, size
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
