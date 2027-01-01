package smpp

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

// testPool connects a pool to a fake SMSC that answers a submit_sm after delay.
func testPool(t *testing.T, cfg PoolConfig, delay time.Duration) *Pool {
	t.Helper()
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		if p.CommandID == CmdSubmitSM {
			time.AfterFunc(delay, func() { c.answer(p, StatusOK, []byte("1\x00")) })
			return
		}
		c.answer(p, StatusOK, []byte("smsc\x00"))
	})
	p := NewPool(f.config(), cfg, nil, zap.NewNop())
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// submitAll sends n messages at once and returns how long they took.
func submitAll(t *testing.T, p *Pool, n int) time.Duration {
	t.Helper()
	start := time.Now()
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if resp, err := p.SubmitRaw([]byte("x")); err != nil || resp.Error != nil {
				t.Errorf("submit: %v %+v", err, resp)
			}
		})
	}
	wg.Wait()
	return time.Since(start)
}

// MaxTPS spaces the submits of all connections evenly, without a burst at the
// start or after a pause, and a submit that waits for its turn is not counted
// as sent.
func TestPoolMaxTPS(t *testing.T) {
	p := testPool(t, PoolConfig{Connections: 2, WindowSize: 50, MaxTPS: 100}, 0)
	for range 2 {
		if d := submitAll(t, p, 51); d < 490*time.Millisecond {
			t.Errorf("51 messages at 100 per second took %s, want 500 ms or more", d)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st := p.Stats(); st.RateWaits < 90 || st.InFlight != 0 || st.WaitingRate != 0 || st.WindowWaits != 0 {
		t.Errorf("stats %+v", st)
	}
}

// A submit beyond the window waits, and goes as soon as an answer frees a place.
func TestPoolWindowWait(t *testing.T) {
	const delay = 60 * time.Millisecond
	p := testPool(t, PoolConfig{Connections: 1, WindowSize: 5}, delay)
	d := submitAll(t, p, 25)
	if d < 5*delay {
		t.Errorf("25 messages with a window of 5 took %s: more than 5 were on their way", d)
	}
	if st := p.Stats(); st.WindowWaits != 20 || st.WaitingWindow != 0 || st.InFlight != 0 || st.Window != 5 {
		t.Errorf("stats %+v", st)
	}
}

func TestPoolSubmitTimeoutWithFullWindow(t *testing.T) {
	p := testPool(t, PoolConfig{Connections: 1, WindowSize: 1, SubmitTimeout: 30 * time.Millisecond}, 0)
	s, err := p.Reserve()
	if err != nil {
		t.Fatal(err)
	}
	if used, size := p.Window(); used != 0 || size != 1 {
		t.Errorf("window %d of %d with a reserved place, want 0 of 1: nothing was sent", used, size)
	}
	if _, err := p.SubmitRaw([]byte("x")); err == nil {
		t.Error("a submit without room in the window went out")
	}
	s.Release()
	submitAll(t, p, 1)
}

// Close ends the wait for a turn under MaxTPS.
func TestPoolCloseEndsRateWait(t *testing.T) {
	p := testPool(t, PoolConfig{Connections: 1, WindowSize: 10, MaxTPS: 1}, 0)
	submitAll(t, p, 1)
	done := make(chan error, 1)
	go func() {
		_, err := p.SubmitRaw([]byte("x"))
		done <- err
	}()
	waitFor(t, "the submit to wait for its turn", func() bool { return p.Stats().WaitingRate == 1 })
	_ = p.Close()
	if err := <-done; err == nil {
		t.Error("the submit went out after Close")
	}
}

// After the process stood still, waiting submits do not go all at once: at most
// what fits into timerSlack is made up for.
func TestPacerAfterAStall(t *testing.T) {
	now := time.Unix(1000, 0)
	var l pacer
	l.gap.Store(int64(time.Millisecond))
	for range 10 {
		if d := l.next(now); d > 0 {
			now = now.Add(d)
		}
	}
	now = now.Add(3 * time.Second) // nothing ran
	burst := 0
	for l.next(now) <= 0 {
		burst++
	}
	if most := int(timerSlack/time.Millisecond) + 1; burst > most {
		t.Errorf("%d submits at once after a stall, want at most %d", burst, most)
	}
	var slow pacer
	slow.gap.Store(int64(10 * time.Millisecond))
	slow.next(now)
	now = now.Add(time.Second)
	if slow.next(now) > 0 || slow.next(now) != 10*time.Millisecond {
		t.Error("a slow rate caught up after a pause")
	}
}

// A connection lost while a submit waits for its turn does not fail the submit
// when another one is bound.
func TestPoolConnectionLostDuringRateWait(t *testing.T) {
	p := testPool(t, PoolConfig{Connections: 2, WindowSize: 5, MaxTPS: 2, ReconnectDelay: time.Minute}, 0)
	submitAll(t, p, 1)
	type result struct {
		s   *Slot
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := p.Reserve()
		done <- result{s, err}
	}()
	waitFor(t, "the submit to wait for its turn", func() bool { return p.Stats().WaitingRate == 1 })
	lost := p.conns[0]
	if len(lost.window) == 0 {
		lost = p.conns[1]
	}
	_ = lost.client.Close()
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.s.conn == lost {
		t.Error("the place is on the lost connection")
	}
	if resp, err := r.s.SubmitRaw([]byte("x")); err != nil || resp.Error != nil {
		t.Errorf("submit: %v %+v", err, resp)
	}
	if len(lost.window) != 0 {
		t.Error("the place on the lost connection was not given back")
	}
}

// A connection whose SMSC no longer answers is closed and replaced within the
// enquire_link interval, its timeout and the reconnect delay.
func TestPoolReplacesADeadConnection(t *testing.T) {
	var mu sync.Mutex
	var binds int
	var dead *fakeConn // the first connection: bound, then silent
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		mu.Lock()
		defer mu.Unlock()
		if p.CommandID == CmdBindTransceiver {
			if binds++; binds == 1 {
				dead = c
			}
			c.answer(p, StatusOK, []byte("smsc\x00"))
			return
		}
		if c != dead {
			c.answer(p, StatusOK, []byte("1\x00"))
		}
	})
	cfg := f.config()
	cfg.EnquireLinkSec, cfg.EnquireLinkTimeout = 1, 200*time.Millisecond
	p := NewPool(cfg, PoolConfig{Connections: 1, WindowSize: 5, ReconnectDelay: 100 * time.Millisecond}, nil, zap.NewNop())
	start := time.Now()
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	waitFor(t, "a new connection", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return binds == 2 && p.ActiveConnections() == 1
	})
	if d := time.Since(start); d < time.Second || d > 5*time.Second {
		t.Errorf("replaced after %s, want about 1.3 s", d)
	}
	submitAll(t, p, 1)
}

// StopSending ends the waits for room and for the rate at once; what was sent
// still gets its answer.
func TestPoolStopSending(t *testing.T) {
	for name, cfg := range map[string]PoolConfig{
		"window": {Connections: 1, WindowSize: 1},
		"rate":   {Connections: 1, WindowSize: 10, MaxTPS: 1},
	} {
		t.Run(name, func(t *testing.T) {
			p := testPool(t, cfg, 300*time.Millisecond)
			sent, waits := make(chan error, 1), make(chan error, 1)
			go func() { _, err := p.SubmitRaw([]byte("x")); sent <- err }()
			waitFor(t, "the first submit on its way", func() bool { return p.Stats().InFlight == 1 })
			go func() { _, err := p.SubmitRaw([]byte("x")); waits <- err }()
			waitFor(t, "the second submit to wait", func() bool { st := p.Stats(); return st.WaitingRate+st.WaitingWindow == 1 })
			start := time.Now()
			p.StopSending()
			if err := <-waits; err == nil {
				t.Error("the waiting submit went out")
			}
			if d := time.Since(start); d > 200*time.Millisecond {
				t.Errorf("the wait ended after %s", d)
			}
			if err := <-sent; err != nil {
				t.Errorf("the submit on its way: %v", err)
			}
			if _, err := p.Reserve(); err == nil {
				t.Error("a new submit got a place")
			}
		})
	}
}

// A submit that waits while no connection is bound ends when the caller has
// another way for it, and waits on when it has none.
func TestPoolReserveUnless(t *testing.T) {
	for name, cfg := range map[string]PoolConfig{
		"window": {Connections: 1, WindowSize: 1, ReconnectDelay: time.Minute},
		"rate":   {Connections: 1, WindowSize: 10, MaxTPS: 1, ReconnectDelay: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			p := testPool(t, cfg, time.Minute)
			go func() { _, _ = p.SubmitRaw([]byte("x")) }()
			waitFor(t, "the first submit on its way", func() bool { return p.Stats().InFlight == 1 })
			if name == "rate" { // takes the turn, so that the next one waits for it
				go func() { _, _ = p.SubmitRaw([]byte("x")) }()
				waitFor(t, "the second submit to wait", func() bool { return p.Stats().WaitingRate == 1 })
			}
			var other atomic.Bool
			var asked atomic.Int32
			done := make(chan error, 1)
			go func() {
				_, err := p.ReserveUnless(func() bool { asked.Add(1); return other.Load() })
				done <- err
			}()
			waitFor(t, "the submit to wait", func() bool { st := p.Stats(); return st.WaitingWindow == 1 || st.WaitingRate == 2 })
			time.Sleep(3 * rebindCheck)
			if asked.Load() != 0 {
				t.Error("asked while the connection was bound")
			}
			_ = p.conns[0].client.Close()
			waitFor(t, "the question", func() bool { return asked.Load() > 1 })
			select {
			case err := <-done:
				t.Fatalf("ended without another way: %v", err)
			default:
			}
			other.Store(true)
			if err := <-done; !errors.Is(err, ErrNotBound) {
				t.Errorf("error %v, want ErrNotBound", err)
			}
		})
	}
}

// A program that shares the connections with others has its part of them and of
// the rate. What it gives back it has finished with.
func TestPoolShare(t *testing.T) {
	const delay = 300 * time.Millisecond
	var mu sync.Mutex
	unanswered := map[*fakeConn]int{}
	dropped := false // Drop does not wait for answers
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		switch p.CommandID {
		case CmdSubmitSM:
			mu.Lock()
			unanswered[c]++
			mu.Unlock()
			time.AfterFunc(delay, func() {
				mu.Lock()
				unanswered[c]--
				mu.Unlock()
				c.answer(p, StatusOK, []byte("1\x00"))
			})
			return
		case CmdUnbind:
			mu.Lock()
			if unanswered[c] > 0 && !dropped {
				t.Errorf("unbind with %d submits not answered", unanswered[c])
			}
			mu.Unlock()
		}
		c.answer(p, StatusOK, []byte("smsc\x00"))
	})
	p := NewPool(f.config(), PoolConfig{Connections: 4, WindowSize: 5, MaxTPS: 1000, ReconnectDelay: 50 * time.Millisecond}, nil, zap.NewNop())
	if err := p.ConnectShare(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	check := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); p.ActiveConnections() != n; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d connections, want %d", p.ActiveConnections(), n)
			}
		}
		if st := p.Stats(); st.Connections != n || st.Window != 5*n {
			t.Errorf("stats %+v", st)
		}
	}
	check(0)
	if _, err := p.ReserveUnless(func() bool { return true }); !errors.Is(err, ErrNotBound) {
		t.Errorf("without a connection: %v", err)
	}
	p.SetShare(4)
	check(4)
	if gap := p.pace.gap.Load(); gap != int64(time.Millisecond) {
		t.Errorf("a submit every %s", time.Duration(gap))
	}
	done := make(chan struct{})
	go func() { submitAll(t, p, 60); close(done) }()
	time.Sleep(delay / 2)
	p.SetShare(1)
	check(1)
	if gap := p.pace.gap.Load(); gap != int64(4*time.Millisecond) {
		t.Errorf("a submit every %s", time.Duration(gap))
	}
	<-done
	if d := submitAll(t, p, 10); d < 2*delay {
		t.Errorf("10 messages in a window of 5 took %s", d)
	}
	go func() {
		time.Sleep(delay)
		mu.Lock()
		dropped = true
		mu.Unlock()
		p.Drop()
		p.SetShare(2)
	}()
	submitted := time.Now()
	for time.Since(submitted) < 3*delay { // one is cut off or refused, none hangs
		_, _ = p.SubmitRaw([]byte("x"))
	}
	check(2)
}
