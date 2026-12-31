package smpp

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
	"go.uber.org/zap"
)

// fakeSMSC accepts connections and calls handle for every PDU it reads.
// close stops it and waits for all of its goroutines.
type fakeSMSC struct {
	ln     net.Listener
	handle func(c *fakeConn, p *PDU)
	wg     sync.WaitGroup
	mu     sync.Mutex
	conns  []net.Conn
}

type fakeConn struct {
	net.Conn
	mu sync.Mutex
}

func (c *fakeConn) send(p *PDU) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.Write(EncodePDU(p))
}

// answer sends the response to p with the given status.
func (c *fakeConn) answer(p *PDU, status uint32, body []byte) {
	c.send(&PDU{CommandID: p.CommandID | CmdGenericNack, CommandStatus: status, SequenceNumber: p.SequenceNumber, Body: body})
}

func startFakeSMSC(t *testing.T, handle func(c *fakeConn, p *PDU)) *fakeSMSC {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMSC{ln: ln, handle: handle}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns = append(f.conns, conn)
			f.mu.Unlock()
			f.wg.Add(1)
			go f.serve(&fakeConn{Conn: conn})
		}
	}()
	t.Cleanup(f.close)
	return f
}

func (f *fakeSMSC) serve(c *fakeConn) {
	defer f.wg.Done()
	defer func() { _ = c.Close() }()
	for {
		p, err := readTestPDU(c)
		if err != nil {
			return
		}
		f.handle(c, p)
	}
}

// dropConns closes every accepted connection, as a peer that goes away.
func (f *fakeSMSC) dropConns() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		_ = c.Close()
	}
	f.conns = nil
}

func (f *fakeSMSC) close() {
	_ = f.ln.Close()
	f.dropConns()
	f.wg.Wait()
}

func (f *fakeSMSC) config() Config {
	return Config{
		Host:     "127.0.0.1",
		Port:     f.ln.Addr().(*net.TCPAddr).Port,
		SystemID: "test",
		Password: "test",
	}
}

func readTestPDU(r io.Reader) (*PDU, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n < pduHeaderLen || n > MaxPDULength {
		return nil, errors.New("bad length")
	}
	buf := make([]byte, n)
	copy(buf, hdr[:])
	if _, err := io.ReadFull(r, buf[4:]); err != nil {
		return nil, err
	}
	return DecodePDU(buf)
}

// smscBehaviour answers binds with bindStatus and submits with submit; any
// other request gets a positive response.
type smscBehaviour struct {
	bindStatus uint32
	submit     func(c *fakeConn, p *PDU)
}

func (b smscBehaviour) handle(c *fakeConn, p *PDU) {
	switch p.CommandID {
	case CmdBindTransceiver, CmdBindTransmitter, CmdBindReceiver:
		c.answer(p, b.bindStatus, []byte("fake\x00"))
	case CmdSubmitSM:
		if b.submit != nil {
			b.submit(c, p)
			return
		}
		c.answer(p, StatusOK, []byte("ID-1\x00"))
	default:
		if p.CommandID&CmdGenericNack == 0 {
			c.answer(p, StatusOK, nil)
		}
	}
}

// TestRejectedBindsLeaveNothingRunning: every bind the SMSC refuses, by the
// pool's first Connect or by its reconnect loop, stops what it started. The
// goroutine count stays flat while the pool keeps retrying, and nothing is
// left after Close. Before sessions, each refused bind left the deliver
// workers and the deliver queue behind.
func TestRejectedBindsLeaveNothingRunning(t *testing.T) {
	verifyNoLeaks(t)

	var mu sync.Mutex
	status := StatusBindFail
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		mu.Lock()
		b := smscBehaviour{bindStatus: status}
		mu.Unlock()
		b.handle(c, p)
	})
	poolCfg := PoolConfig{Connections: 2, WindowSize: 10, DeliverWorkers: 8, DeliverQueueSize: 100, ReconnectDelay: 10 * time.Millisecond}

	// A pool whose every bind is refused: Connect fails and leaves nothing.
	for range 20 {
		p := NewPool(f.config(), poolCfg, nil, zap.NewNop())
		if err := p.Connect(context.Background()); err == nil {
			t.Fatal("Connect succeeded against a refusing SMSC")
		}
	}

	// A pool that bound once, then lost its connections and is refused on
	// every reconnect.
	mu.Lock()
	status = StatusOK
	mu.Unlock()
	p := NewPool(f.config(), poolCfg, nil, zap.NewNop())
	t.Cleanup(func() { _ = p.Close() })
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	status = StatusBindFail
	mu.Unlock()
	f.dropConns()
	waitFor(t, "connections lost", func() bool { return p.ActiveConnections() == 0 })

	// A snapshot can catch one bind attempt per connection in progress: its
	// reader and deliver workers, and the fake SMSC's side.
	inFlight := poolCfg.Connections * (1 + poolCfg.DeliverWorkers + 1)
	time.Sleep(100 * time.Millisecond) // ~10 refused reconnects per connection
	before := runtime.NumGoroutine()
	time.Sleep(300 * time.Millisecond) // ~30 more
	if after := runtime.NumGoroutine(); after > before+inFlight {
		t.Fatalf("goroutines grew from %d to %d while binds were refused", before, after)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestBindTimeoutLeavesNothingRunning: a bind without a response stops what
// it started when the context ends.
func TestBindTimeoutLeavesNothingRunning(t *testing.T) {
	verifyNoLeaks(t)
	f := startFakeSMSC(t, func(*fakeConn, *PDU) {}) // never answers
	c := NewClient(f.config(), nil, zap.NewNop())
	for range 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		err := c.Connect(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Connect: %v, want context.DeadlineExceeded", err)
		}
	}
}

// TestGenericNackAnswersSubmit: a generic_nack to a submit_sm is its answer,
// a StatusError with the generic_nack's status, not a response timeout.
func TestGenericNackAnswersSubmit(t *testing.T) {
	verifyNoLeaks(t)
	f := startFakeSMSC(t, smscBehaviour{submit: func(c *fakeConn, p *PDU) {
		c.send(&PDU{CommandID: CmdGenericNack, CommandStatus: StatusThrottled, SequenceNumber: p.SequenceNumber})
	}}.handle)
	cfg := f.config()
	cfg.ResponseTimeout = 5 * time.Second
	c := NewClient(cfg, nil, zap.NewNop())
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp, err := c.SubmitRaw(EncodeSubmitSM("", 0, 0, "4917000000", 1, 1, 0, 0, 0, 0, []byte("x")))
	if err != nil {
		t.Fatalf("SubmitRaw: %v", err)
	}
	var se *StatusError
	if !errors.As(resp.Error, &se) || se.Status != StatusThrottled || se.ConnectionLost {
		t.Fatalf("got %v, want a StatusError with ESME_RTHROTTLED", resp.Error)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("answer took %s", d)
	}
	_ = c.Close()
}

// TestUnknownRequestGetsGenericNack: a request the client does not support
// is answered with generic_nack ESME_RINVCMDID.
func TestUnknownRequestGetsGenericNack(t *testing.T) {
	verifyNoLeaks(t)
	got := make(chan *PDU, 1)
	var bound *fakeConn
	var mu sync.Mutex
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		switch p.CommandID {
		case CmdGenericNack:
			got <- p
		case CmdBindTransceiver:
			mu.Lock()
			bound = c
			mu.Unlock()
			c.answer(p, StatusOK, []byte("fake\x00"))
		}
	})
	c := NewClient(f.config(), nil, zap.NewNop())
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	bound.send(&PDU{CommandID: 0x00000077, SequenceNumber: 42})
	mu.Unlock()
	select {
	case p := <-got:
		if p.CommandStatus != StatusInvCmdID || p.SequenceNumber != 42 {
			t.Fatalf("got status 0x%08X seq %d, want ESME_RINVCMDID seq 42", p.CommandStatus, p.SequenceNumber)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no generic_nack")
	}
	_ = c.Close()
}

// TestDeadLinkEndsSession: an SMSC that stops answering (a half-open TCP
// connection) is detected by the missing enquire_link_resp. The session ends,
// its pending submit gets ConnectionLost at once, and the client can bind
// again.
func TestDeadLinkEndsSession(t *testing.T) {
	verifyNoLeaks(t)
	var mu sync.Mutex
	silent := false
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		mu.Lock()
		s := silent
		mu.Unlock()
		if s {
			return
		}
		if p.CommandID == CmdSubmitSM {
			mu.Lock()
			silent = true // from now on the peer answers nothing
			mu.Unlock()
			return
		}
		smscBehaviour{}.handle(c, p)
	})
	cfg := f.config()
	cfg.EnquireLinkSec = 1
	cfg.EnquireLinkTimeout = 200 * time.Millisecond
	cfg.ResponseTimeout = time.Minute
	c := NewClient(cfg, nil, zap.NewNop())
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	resp, err := c.SubmitRaw(EncodeSubmitSM("", 0, 0, "4917000000", 1, 1, 0, 0, 0, 0, []byte("x")))
	if err != nil {
		t.Fatalf("SubmitRaw: %v", err)
	}
	var se *StatusError
	if !errors.As(resp.Error, &se) || !se.ConnectionLost {
		t.Fatalf("got %v, want ConnectionLost", resp.Error)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("dead link found after %s", d)
	}
	if c.IsBound() {
		t.Fatal("still bound on a dead link")
	}

	mu.Lock()
	silent = false
	mu.Unlock()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatalf("Connect after a dead link: %v", err)
	}
	_ = c.Close()
}

// TestCloseFailsPendingRequests: Close answers a submit still waiting for its
// response with ConnectionLost, instead of leaving it to the timeout.
func TestCloseFailsPendingRequests(t *testing.T) {
	verifyNoLeaks(t)
	received := make(chan struct{})
	f := startFakeSMSC(t, smscBehaviour{submit: func(*fakeConn, *PDU) { close(received) }}.handle)
	cfg := f.config()
	cfg.ResponseTimeout = time.Minute
	c := NewClient(cfg, nil, zap.NewNop())
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	result := make(chan *SubmitResponse, 1)
	go func() {
		resp, err := c.SubmitRaw(EncodeSubmitSM("", 0, 0, "4917000000", 1, 1, 0, 0, 0, 0, []byte("x")))
		if err != nil {
			t.Errorf("SubmitRaw: %v", err)
		}
		result <- resp
	}()
	<-received
	_ = c.Close()
	select {
	case resp := <-result:
		var se *StatusError
		if resp == nil || !errors.As(resp.Error, &se) || !se.ConnectionLost {
			t.Fatalf("got %+v, want ConnectionLost", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending submit not answered on Close")
	}
}

// TestPeerUnbindThenReconnect: an unbind from the SMSC ends the session; the
// pool binds again and the old session's goroutines are gone.
func TestPeerUnbindThenReconnect(t *testing.T) {
	verifyNoLeaks(t)
	var mu sync.Mutex
	var conns []*fakeConn
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		if p.CommandID == CmdBindTransceiver {
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
		smscBehaviour{}.handle(c, p)
	})
	p := NewPool(f.config(), PoolConfig{Connections: 1, ReconnectDelay: 20 * time.Millisecond}, nil, zap.NewNop())
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		mu.Lock()
		conns[len(conns)-1].send(&PDU{CommandID: CmdUnbind, SequenceNumber: uint32(100 + i)})
		mu.Unlock()
		waitFor(t, "rebind", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(conns) == i+2 && p.ActiveConnections() == 1
		})
	}
	if _, err := p.SubmitRaw(EncodeSubmitSM("", 0, 0, "4917000000", 1, 1, 0, 0, 0, 0, []byte("x"))); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()
}

// TestPeerUnbindCrossesSubmit: the SMSC unbinds while a submit_sm is on its
// way, and still answers it. The answer counts, the unbind_resp comes after it,
// and a submit after the unbind is not sent. An SMSC that does not answer gets
// its unbind_resp all the same.
func TestPeerUnbindCrossesSubmit(t *testing.T) {
	for _, answers := range []bool{true, false} {
		verifyNoLeaks(t)
		var mu sync.Mutex
		var got []uint32
		unbound := make(chan struct{})
		release := make(chan struct{})
		f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
			mu.Lock()
			got = append(got, p.CommandID)
			mu.Unlock()
			switch p.CommandID {
			case CmdSubmitSM:
				c.send(&PDU{CommandID: CmdUnbind, SequenceNumber: 100})
				if answers {
					go func() { // the reader goes on
						<-release
						c.answer(p, StatusThrottled, nil)
					}()
				}
			case CmdUnbindResp:
				close(unbound)
			default:
				smscBehaviour{}.handle(c, p)
			}
		})
		client := NewClient(f.config(), nil, zap.NewNop())
		if err := client.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		body := EncodeSubmitSM("", 0, 0, "4917000000", 1, 1, 0, 0, 0, 0, []byte("x"))
		type result struct {
			resp *SubmitResponse
			err  error
		}
		first := make(chan result, 1)
		go func() {
			resp, err := client.SubmitRaw(body)
			first <- result{resp, err}
		}()
		waitFor(t, "the unbind", func() bool { return !client.IsBound() })
		if _, err := client.SubmitRaw(body); !errors.Is(err, errNotBound) {
			t.Errorf("submit after the unbind: %v, want not bound", err)
		}
		close(release)
		r := <-first
		text := ""
		if r.err != nil {
			text = r.err.Error()
		} else if r.resp.Error != nil {
			text = r.resp.Error.Error()
		}
		if lost := strings.Contains(text, "connection lost"); lost == answers {
			t.Errorf("SMSC answers=%v: result %q", answers, text)
		}
		select {
		case <-unbound:
		case <-time.After(5 * time.Second):
			t.Error("no unbind_resp")
		}
		mu.Lock()
		if n := len(got); n != 3 || got[2] != CmdUnbindResp {
			t.Errorf("the SMSC got %x, want bind, one submit_sm, unbind_resp", got)
		}
		mu.Unlock()
		_ = client.Close()
	}
}

// TestCloseStopsReconnects: a pool whose connection is gone keeps trying to
// bind until Close; after Close it makes no more attempts and leaves nothing
// running.
func TestCloseStopsReconnects(t *testing.T) {
	verifyNoLeaks(t)
	var binds atomic.Int32
	var refuse atomic.Bool
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		b := smscBehaviour{}
		if p.CommandID == CmdBindTransceiver {
			binds.Add(1)
			if refuse.Load() {
				b.bindStatus = StatusBindFail
			}
		}
		b.handle(c, p)
	})
	p := NewPool(f.config(), PoolConfig{Connections: 1, ReconnectDelay: 10 * time.Millisecond}, nil, zap.NewNop())
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	f.dropConns()
	waitFor(t, "reconnect attempts", func() bool { return binds.Load() >= 4 })

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	atClose := binds.Load()
	time.Sleep(200 * time.Millisecond) // ~20 reconnect intervals
	// One bind sent just before Close can reach the SMSC after it.
	if n := binds.Load(); n > atClose+1 {
		t.Fatalf("%d bind attempts after Close", n-atClose)
	}
}

// verifyNoLeaks fails the test if goroutines started during it are still
// running after its cleanups (registered first, so it runs last).
func verifyNoLeaks(t *testing.T) {
	t.Helper()
	opt := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, opt) })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStuckHandlerDoesNotBlockReconnects: a deliver handler that hangs when its
// session ends keeps only its own connection down. Connect gives up when its
// context ends, the other members reconnect, and once the handler returned the
// connection comes back.
func TestStuckHandlerDoesNotBlockReconnects(t *testing.T) {
	verifyNoLeaks(t)
	var mu sync.Mutex
	var conns []*fakeConn
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		if p.CommandID == CmdBindTransceiver {
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
		smscBehaviour{}.handle(c, p)
	})
	running, release := make(chan struct{}, 1), make(chan struct{})
	p := NewPool(f.config(), PoolConfig{Connections: 2, DeliverWorkers: 1, ReconnectDelay: 20 * time.Millisecond},
		func(*Deliver) error { running <- struct{}{}; <-release; return nil }, zap.NewNop())
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			close(release)
		}
		_ = p.Close()
	}()
	mu.Lock()
	conns[0].send(&PDU{CommandID: CmdDeliverSM, SequenceNumber: 7, Body: receiptBody("A1", nil)})
	mu.Unlock()
	<-running
	f.dropConns()
	waitFor(t, "both sessions to end or come back", func() bool { return !p.conns[0].client.IsBound() })
	waitFor(t, "the other member to reconnect", func() bool { return p.conns[1].client.IsBound() })
	if p.conns[0].client.IsBound() {
		t.Error("a new session while the handler of the last one runs")
	}
	closed = true
	close(release)
	waitFor(t, "the member to reconnect after its handler returned", func() bool { return p.ActiveConnections() == 2 })
}

// TestConnectWaitsForAHandlerUntilItsContextEnds is the same for one client.
func TestConnectWaitsForAHandlerUntilItsContextEnds(t *testing.T) {
	verifyNoLeaks(t)
	f := startFakeSMSC(t, func(c *fakeConn, p *PDU) {
		smscBehaviour{}.handle(c, p)
		if p.CommandID == CmdBindTransceiver {
			c.send(&PDU{CommandID: CmdDeliverSM, SequenceNumber: 7, Body: receiptBody("A1", nil)})
		}
	})
	running, release := make(chan struct{}, 10), make(chan struct{})
	c := NewClient(f.config(), func(*Deliver) error { running <- struct{}{}; <-release; return nil }, zap.NewNop())
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-running
	f.dropConns()
	waitFor(t, "the session to end", func() bool { return !c.IsBound() })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Connect(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Connect: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Connect ignores its context")
	}
	close(release)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := c.Connect(ctx2); err != nil && !c.IsBound() {
		t.Errorf("Connect after the handler returned: %v", err)
	}
	_ = c.Close()
}
