package gateway

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
)

// stuckSubmitter takes messages and answers none until it is released.
type stuckSubmitter struct {
	mu      sync.Mutex
	taken   int
	release chan struct{}
	down    atomic.Bool
}

func (s *stuckSubmitter) SubmitRaw([]byte) (*smpp.SubmitResponse, error) {
	s.mu.Lock()
	s.taken++
	n := s.taken
	s.mu.Unlock()
	<-s.release
	return &smpp.SubmitResponse{MessageID: fmt.Sprint("stuck-", n)}, nil
}
func (s *stuckSubmitter) ActiveConnections() int { return 1 }
func (s *stuckSubmitter) IsHealthy() bool        { return !s.down.Load() }
func (s *stuckSubmitter) Close() error           { return nil }
func (s *stuckSubmitter) Window() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return min(s.taken, builtInSlots), builtInSlots
}
func (s *stuckSubmitter) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.taken }

// twoHops routes 991… to stuck and everything else to good.
func twoHops(t *testing.T, cfg Config) (r *Router, stuck *stuckSubmitter, good *countingSubmitter) {
	t.Helper()
	good = &countingSubmitter{}
	r = forwardQueueRouter(t, good, cfg)
	stuck = &stuckSubmitter{release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-stuck.release:
		default:
			close(stuck.release)
		}
	})
	if err := r.poolManager.AddSubmitter("stuck", stuck); err != nil {
		t.Fatal(err)
	}
	r.SetMTRoutes([]*MTRoute{{Prefix: "991", Strategy: "failover", Pools: []RoutePool{{Name: "stuck"}}}})
	r.StartForwardWorkers(4)
	return r, stuck, good
}

func toStuck(n int) *PendingSubmit {
	m := testMessage(n)
	m.MSISDN = fmt.Sprintf("991%07d", n)
	return m
}

// A next hop that does not answer holds up its own messages, not those of
// another one, in memory and in the store.
func TestStuckNextHopDoesNotHoldUpOthers(t *testing.T) {
	r, stuck, good := twoHops(t, Config{ForwardQueueSize: 200})
	const bad = 2000
	for n := range bad {
		r.enqueueForward(forwardTask{msg: toStuck(n)})
	}
	waitUntil(t, "the stuck pool's messages parked", func() bool {
		return stuck.count() == builtInSlots && r.store.LaneWaiting("stuck") == bad-builtInSlots-200
	})
	start := time.Now()
	const messages = 500
	for n := range messages {
		forward(r, 10000+n)
	}
	waitUntil(t, "the other pool's messages sent", func() bool { return good.total() == messages })
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the healthy pool's messages took %s", d)
	}
	if n, limit := r.heldBack("stuck"); n != bad-builtInSlots || limit != limitWindow {
		t.Errorf("held back %d by %q, want %d by %q", n, limit, bad-builtInSlots, limitWindow)
	}
	if n, limit := r.heldBack("south"); n != 0 || limit != "" {
		t.Errorf("the healthy pool: %d held back by %q", n, limit)
	}
	reg := prometheus.NewRegistry()
	r.RegisterMetrics(reg)
	want := "# HELP smscgw_pool_waiting Messages waiting for room at the next hop\n# TYPE smscgw_pool_waiting gauge\n" +
		"smscgw_pool_waiting{pool=\"south\"} 0\nsmscgw_pool_waiting{pool=\"stuck\"} 1744\n"
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "smscgw_pool_waiting"); err != nil {
		t.Error(err)
	}

	// When it answers again, everything follows, once each.
	close(stuck.release)
	waitUntil(t, "the stuck pool's messages sent", func() bool { return stuck.count() == bad && r.store.LaneWaiting("stuck") == 0 })
	time.Sleep(50 * time.Millisecond)
	if n := stuck.count(); n != bad {
		t.Errorf("%d messages sent, want %d", n, bad)
	}
}

// Messages that wait for a next hop go another way when it is removed or goes
// down.
func TestLaneOfARemovedPool(t *testing.T) {
	for name, stop := range map[string]func(*Router, *stuckSubmitter) error{
		"removed": func(r *Router, _ *stuckSubmitter) error { return r.poolManager.Remove("stuck") },
		"down":    func(_ *Router, s *stuckSubmitter) error { s.down.Store(true); return nil },
		"no longer in the route": func(r *Router, _ *stuckSubmitter) error {
			r.SetMTRoutes([]*MTRoute{{Prefix: "991", Strategy: "failover", Pools: []RoutePool{{Name: "south"}}}})
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, stuck, good := twoHops(t, Config{ForwardQueueSize: 100})
			r.SetMTRoutes([]*MTRoute{{Prefix: "991", Strategy: "failover", Pools: []RoutePool{{Name: "stuck"}, {Name: "south"}}}})
			const messages = 1000
			for n := range messages {
				r.enqueueForward(forwardTask{msg: toStuck(n)})
			}
			waitUntil(t, "messages parked", func() bool { return r.store.LaneWaiting("stuck") == messages-builtInSlots-100 })
			if err := stop(r, stuck); err != nil {
				t.Fatal(err)
			}
			close(stuck.release) // what it has taken is answered
			waitUntil(t, "the rest sent by the other pool", func() bool { return good.total() == messages-builtInSlots })
			if n := r.SubmitRetryCount(); n != 0 {
				t.Errorf("%d messages left in the store", n)
			}
		})
	}
}

// A paused account's messages in a lane go back to the store, and a purge
// takes the ones that wait for a next hop too.
func TestPauseAndPurgeOfALane(t *testing.T) {
	r, stuck, _ := twoHops(t, Config{ForwardQueueSize: 100})
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zaptest.NewLogger(t)))
	const messages = 1000
	for n := range messages {
		r.enqueueForward(forwardTask{msg: toStuck(n)})
	}
	waitUntil(t, "messages parked", func() bool { return r.store.LaneWaiting("stuck") == messages-builtInSlots-100 })
	if err := r.store.SetPaused("engine", true); err != nil {
		t.Fatal(err)
	}
	close(stuck.release)
	waitUntil(t, "the lane empty", func() bool { return r.store.LaneWaiting("stuck") == 0 && r.SubmitRetryCount() == messages-builtInSlots })
	if n, err := r.PurgeQueue("engine"); err != nil || n != messages-builtInSlots {
		t.Errorf("purged %d, %v", n, err)
	}
	if q := r.store.AccountQueues(); len(q) == 0 || q[0].Ready != 0 {
		t.Errorf("queues %+v", q)
	}
}

// Messages waiting for a next hop survive a restart, also when that next hop
// no longer exists.
func TestLaneSurvivesARestart(t *testing.T) {
	store := openTestStore(t)
	for n := range 3 {
		m := testMessage(n)
		m.Lane = "gone:pool"
		if err := store.EnqueueSubmitRetry(m); err != nil {
			t.Fatal(err)
		}
	}
	store.laneCount = map[string]int{}
	if err := store.countSubmitQueues(); err != nil {
		t.Fatal(err)
	}
	if n := store.LaneWaiting("gone:pool"); n != 3 {
		t.Fatalf("%d counted, want 3", n)
	}
	south := &countingSubmitter{sent: map[uint32][]time.Time{}}
	r := NewRouter(store, newTestMetrics(), Config{}, zaptest.NewLogger(t))
	routeAllTo(t, r, south)
	t.Cleanup(r.StopDeliveries)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.RunSubmitRetryLoop(ctx, 10*time.Millisecond)
	r.StartForwardWorkers(1)
	waitUntil(t, "all sent", func() bool { return south.total() == 3 })
}

// throttlingSubmitter refuses each message a number of times as one too many.
type throttlingSubmitter struct {
	countingSubmitter
	refuse int
}

func (s *throttlingSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	resp, err := s.countingSubmitter.SubmitRaw(body)
	if s.total() <= s.refuse {
		return &smpp.SubmitResponse{Error: &smpp.StatusError{Command: "submit_sm", Status: smpp.StatusThrottled}}, nil
	}
	return resp, err
}

// A message the SMSC refuses as one too many is not given up: it has done
// nothing wrong, and does not use up its retries.
func TestThrottledMessageKeepsItsRetries(t *testing.T) {
	south := &throttlingSubmitter{refuse: 1}
	south.sent = map[uint32][]time.Time{}
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{MaxSubmitRetries: 0}, zaptest.NewLogger(t))
	routeAllTo(t, r, south)
	t.Cleanup(r.StopDeliveries)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.RunSubmitRetryLoop(ctx, 20*time.Millisecond)
	r.StartForwardWorkers(1)
	forward(r, 1)
	waitUntil(t, "the message to wait", func() bool { return r.store.SubmitQueues()[queueRetry] == 1 })
	waitUntil(t, "the second attempt", func() bool { return r.totalForwarded.Load() == 1 })
}

// A pool to somebody else's SMSC says how fast it may send.
func TestMaxTPSIsPartOfTheSetup(t *testing.T) {
	zero, minus := 0, -1
	for name, c := range map[string]struct {
		cfg SouthboundPoolConfig
		ok  bool
	}{
		"an operator, no rate": {SouthboundPoolConfig{}, false},
		"no limit, said so":    {SouthboundPoolConfig{MaxTPS: &zero}, true},
		"our own gateway":      {SouthboundPoolConfig{ResponseAfterDelivery: true}, true},
		"negative":             {SouthboundPoolConfig{MaxTPS: &minus}, false},
	} {
		c.cfg.Name, c.cfg.Host, c.cfg.Port = "p", "127.0.0.1", 2775
		err := c.cfg.checkAgreed()
		if err == nil {
			err = c.cfg.validate()
		}
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The count of a lane is right when messages come and go at the same time.
func TestLaneCountUnderLoad(t *testing.T) {
	store := openTestStore(t)
	const writers, each = 8, 400
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for n := range each {
				m := testMessage(w*each + n)
				m.Lane = "south"
				if err := store.EnqueueSubmitRetry(m); err != nil {
					t.Error(err)
				}
			}
		})
	}
	for taken := 0; taken < writers*each; {
		list, err := store.DrainLane("south", 1)
		if err != nil {
			t.Fatal(err)
		}
		taken += len(list)
	}
	wg.Wait()
	if n := store.LaneWaiting("south"); n != 0 {
		t.Errorf("%d counted in an empty lane", n)
	}
	if n := store.PendingSubmitRetryCount(); n != 0 {
		t.Errorf("%d counted in an empty queue", n)
	}
}

// silentSubmitter gets no answer to a submit.
type silentSubmitter struct{ countingSubmitter }

func (s *silentSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	_, _ = s.countingSubmitter.SubmitRaw(body)
	return nil, smpp.ErrResponseTimeout
}

// A message with a deadline that passes through the lane of a pool without a
// delivery policy keeps its deadline, and an unknown outcome does not lead to
// a second copy.
func TestHeldMessageKeepsItsPolicyInALane(t *testing.T) {
	south := &silentSubmitter{countingSubmitter{sent: map[uint32][]time.Time{}}}
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{MaxSubmitRetries: 3}, zaptest.NewLogger(t))
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), r.logger))
	routeAllTo(t, r, south)
	t.Cleanup(r.StopDeliveries)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.RunSubmitRetryLoop(ctx, 20*time.Millisecond)
	r.StartForwardWorkers(1)
	m := testMessage(1)
	m.Deadline = time.Now().Add(time.Hour)
	r.enqueueForward(forwardTask{msg: m})
	waitUntil(t, "the message given up", func() bool { return testutil.ToFloat64(r.metrics.SyntheticDLRTotal) == 1 })
	time.Sleep(100 * time.Millisecond)
	if n := south.total(); n != 1 {
		t.Errorf("sent %d times, want once", n)
	}
}

// fullSubmitter is a pool whose window is full.
type fullSubmitter struct{ countingSubmitter }

func (s *fullSubmitter) Stats() smpp.PoolStats {
	return smpp.PoolStats{Connections: 1, Bound: 1, Window: 1, InFlight: 1, WaitingWindow: 9}
}

// The messages that lane workers hold while they wait for a place in the
// window are part of the backlog.
func TestHeldBackCountsWaitingWorkers(t *testing.T) {
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{}, zaptest.NewLogger(t))
	routeAllTo(t, r, &fullSubmitter{countingSubmitter{sent: map[uint32][]time.Time{}}})
	t.Cleanup(r.StopDeliveries)
	if n, limit := r.heldBack("south"); n != 9 || limit != limitWindow {
		t.Errorf("held back %d by %q, want 9 by %q", n, limit, limitWindow)
	}
}

// The workers of a router end with it.
func TestStopEndsTheWorkers(t *testing.T) {
	before := runtime.NumGoroutine()
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{}, zaptest.NewLogger(t))
	r.StartForwardWorkers(100)
	r.openLane("south", &countingSubmitter{}, 1000, nil)
	if n := runtime.NumGoroutine(); n < before+1100 {
		t.Fatalf("%d goroutines, %d before the start", n, before)
	}
	r.StopDeliveries()
	r.StopDeliveries() // a second one does nothing
	waitUntil(t, "the workers to end", func() bool { return runtime.NumGoroutine() < before+100 })
}
