package gateway

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	"github.com/idnteq/go-smsc/smpp"
)

// receiptGateway is a router, server and bound engine for receipt tests.
type receiptGateway struct {
	router *Router
	got    chan *smpp.Deliver
	engine *smpp.Client
}

// startReceiptGateway starts a gateway; south installs the southbound side.
func startReceiptGateway(t *testing.T, ctx context.Context, cfg Config, south func(r *Router)) *receiptGateway {
	t.Helper()
	logger := zaptest.NewLogger(t, zaptest.Level(zap.InfoLevel))
	store := openTestStore(t)
	cfg.ListenAddr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	if cfg.ForwardQueueSize == 0 {
		cfg.ForwardQueueSize = 1000
	}
	cfg.ReconnectGraceSec = 5
	router := NewRouter(store, newTestMetrics(), cfg, logger)
	south(router)
	router.StartForwardWorkers(8)

	srv := NewServer(cfg, testAccounts(t, store, "engine:secret"), newTestMetrics(), logger)
	srv.SetRouter(router)
	router.SetServer(srv)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)

	g := &receiptGateway{router: router, got: make(chan *smpp.Deliver, 4096)}
	host, portStr, _ := net.SplitHostPort(cfg.ListenAddr)
	var port int
	if _, err := fmt.Sscan(portStr, &port); err != nil {
		t.Fatal(err)
	}
	g.engine = smpp.NewClient(smpp.Config{Host: host, Port: port, SystemID: "engine", Password: "secret",
		SourceAddr: "99900060", EnquireLinkSec: 30}, func(d *smpp.Deliver) error { g.got <- d; return nil }, logger)
	if err := g.engine.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.engine.Close() })
	// Before the engine closes: let the engine acknowledge every deliver_sm
	// the router sent (the engine sees a receipt before it acknowledges it).
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			pending := router.smscCorrelation.Len() > 0
			srv.connMu.RLock()
			for c := range srv.sessions() {
				c.unanswered.mu.Lock()
				pending = pending || len(c.unanswered.sent) > 0
				c.unanswered.mu.Unlock()
			}
			srv.connMu.RUnlock()
			if !pending {
				// The forward worker finishes the route (callback lookup)
				// after the acknowledgement; give it a moment before the
				// store closes.
				time.Sleep(100 * time.Millisecond)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return g
}

func (g *receiptGateway) submit(t *testing.T, dst string) string {
	t.Helper()
	resp, err := g.engine.Submit(&smpp.SubmitRequest{MSISDN: dst, DestTON: 1, DestNPI: 1,
		Payload: []byte("hello"), RegisterDLR: true})
	if err != nil || resp.Error != nil {
		t.Fatalf("submit: %v %v", err, resp)
	}
	return resp.MessageID
}

// collect waits for want receipts and returns them by message id.
func (g *receiptGateway) collect(want int, wait time.Duration) map[string]*smpp.Deliver {
	byID := map[string]*smpp.Deliver{}
	deadline := time.After(wait)
	for len(byID) < want {
		select {
		case d := <-g.got:
			byID[d.ReceiptMessageID()] = d
		case <-deadline:
			return byID
		}
	}
	return byID
}

// overtakingSubmitter hands the router the receipt of a message before
// SubmitRaw returns its id: the receipt always overtakes the correlation.
type overtakingSubmitter struct {
	router *Router
	mu     sync.Mutex
	n      int
	status string
}

func (s *overtakingSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	src, dst, _, _ := smpp.ParseDeliverSM(body)
	s.mu.Lock()
	s.n++
	id := fmt.Sprintf("SMSC-%d", s.n)
	s.mu.Unlock()
	d, err := smpp.ParseDeliver(receipt(dst, src, id, s.status, nil))
	if err != nil {
		return nil, err
	}
	if err := s.router.HandleDeliver(d); err != nil {
		return nil, err
	}
	return &smpp.SubmitResponse{MessageID: id}, nil
}
func (s *overtakingSubmitter) ActiveConnections() int { return 1 }
func (s *overtakingSubmitter) IsHealthy() bool        { return true }
func (s *overtakingSubmitter) Close() error           { return nil }

// TestReceiptBeforeCorrelation: a receipt that reaches the router before the
// router stored its submit's SMSC id still reaches the engine, under the
// gateway id. Seen in the lab: ss7-gateway writes submit_sm_resp and the
// receipt back to back; the receipt's deliver worker ran before the forward
// goroutine stored the id, and the receipt was dropped as unknown.
func TestReceiptBeforeCorrelation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub := &overtakingSubmitter{status: "DELIVRD"}
	g := startReceiptGateway(t, ctx, Config{}, func(r *Router) {
		sub.router = r
		routeAllTo(t, r, sub)
	})
	ids := map[string]bool{}
	for i := 0; i < 5; i++ {
		ids[g.submit(t, fmt.Sprintf("9991000%04d", i))] = true
	}
	got := g.collect(len(ids), 5*time.Second)
	for id := range ids {
		d := got[id]
		if d == nil {
			t.Fatalf("no receipt for %s (got %d of %d)", id, len(got), len(ids))
		}
		if r := smpp.ParseDLRReceipt(string(d.Payload)); r == nil || r.MessageID != id || r.Status != "DELIVRD" {
			t.Fatalf("receipt text %q", d.Payload)
		}
	}
}

// TestReceiptBackToBack: an SMSC that writes each receipt right behind its
// submit_sm_resp (one TCP write). Every receipt reaches the engine.
func TestReceiptBackToBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc := startFakeSMSC(t)
	sc.backToBack = true
	g := startReceiptGateway(t, ctx, Config{}, func(r *Router) {
		pm := NewPoolManager(r.HandleDeliver, zap.NewNop())
		r.SetPoolManager(pm)
		if err := pm.Add(ctx, &SouthboundPoolConfig{Name: "sb", Host: "127.0.0.1", Port: sc.port(),
			SystemID: "gw", Password: "pw", Connections: 1, WindowSize: 50}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pm.Close)
		r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "sb"}}}})
	})

	const n = 400
	ids := make(chan string, n)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < n; i += 8 {
				ids <- g.submit(t, fmt.Sprintf("9992%07d", i))
			}
		}(w)
	}
	wg.Wait()
	close(ids)
	got := g.collect(n, 20*time.Second)
	missing := 0
	for id := range ids {
		if got[id] == nil {
			missing++
		}
	}
	if missing > 0 {
		t.Fatalf("%d of %d receipts lost", missing, n)
	}
}

// TestUnknownReceiptDropped: a receipt whose id never gets correlated is
// held for the wait, then dropped with a warning.
func TestUnknownReceiptDropped(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{ForwardQueueSize: 10, EarlyReceiptWaitMs: 50}, zap.New(core))
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zap.NewNop()))
	d, err := smpp.ParseDeliver(receipt("99910000001", "99900060", "SMSC-X", "DELIVRD", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.HandleDeliver(d); err != nil {
		t.Fatal(err)
	}
	if logs.FilterMessage("receipt with an unknown id, held").Len() != 1 {
		t.Fatal("receipt not held")
	}
	deadline := time.Now().Add(2 * time.Second)
	for logs.FilterMessage("receipt for an unknown message id, dropped").Len() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("unknown receipt not dropped after the wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.early.mu.Lock()
	n := len(r.early.byID)
	r.early.mu.Unlock()
	if n != 0 {
		t.Fatal("receipt still held after the wait")
	}
	// Correlating the id later finds nothing to release.
	r.correlate("SMSC-X", &correlation{GwMsgID: "GW-X", NorthConnID: "engine"})
	if logs.FilterMessage("held receipt released").Len() != 0 {
		t.Fatal("expired receipt released")
	}
}

// TestEarlyFailureNotTakenByRefusedSubmit: a refused submit to a handset
// waits for its failure receipt; an accepted submit to the same handset gets
// an UNDELIV receipt before its correlation. That receipt goes to the
// accepted submit; the refused one gets its synthetic receipt.
func TestEarlyFailureNotTakenByRefusedSubmit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub := &overtakingSubmitter{status: "UNDELIV"}
	g := startReceiptGateway(t, ctx, Config{RejectReceiptWaitMs: 1500}, func(r *Router) {
		sub.router = r
		routeAllTo(t, r, sub)
	})
	const dst = "99910000077"
	g.router.awaitRejectReceipt(refusedMessage("GW-R", "engine", dst, "99900060"), 0x45)
	id := g.submit(t, dst)
	got := g.collect(2, 5*time.Second)
	d := got[id]
	if d == nil {
		t.Fatalf("no receipt for the accepted submit %s (got %d)", id, len(got))
	}
	if r := smpp.ParseDLRReceipt(string(d.Payload)); r == nil || r.MessageID != id || r.Status != "UNDELIV" {
		t.Fatalf("receipt text %q", d.Payload)
	}
	if got["GW-R"] == nil {
		t.Fatal("no synthetic receipt for the refused submit")
	}
}

// TestRefusalsMatchHeldReceiptsInOrder: two refused submits to one handset,
// two held failure receipts. Whichever refusal's timer runs first, the older
// refusal gets the older receipt.
func TestRefusalsMatchHeldReceiptsInOrder(t *testing.T) {
	r := NewRouter(openTestStore(t), newTestMetrics(),
		Config{ForwardQueueSize: 10, RejectReceiptWaitMs: 60000, EarlyReceiptWaitMs: 60000}, zaptest.NewLogger(t))
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zap.NewNop()))
	const dst = "99910000088"
	r.awaitRejectReceipt(refusedMessage("GW-A", "engine", dst, "99900060"), 0x45)
	r.awaitRejectReceipt(refusedMessage("GW-B", "engine", dst, "99900060"), 0x45)
	for _, id := range []string{"SMSC-1", "SMSC-2"} {
		d, err := smpp.ParseDeliver(receipt(dst, "99900060", id, "UNDELIV", nil))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.HandleDeliver(d); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // distinct hold times
	}
	r.rejected.mu.Lock()
	b := r.rejected.byDest[dst][1]
	a := r.rejected.byDest[dst][0]
	r.rejected.mu.Unlock()

	got := r.refusalExpired(b) // B's timer runs first
	if len(got) != 2 || got[0].rs != a || got[1].rs != b {
		t.Fatalf("refusals not ended oldest first: %+v", got)
	}
	if got[0].id != "SMSC-1" || got[1].id != "SMSC-2" {
		t.Fatalf("receipts matched %s->%s, %s->%s", got[0].rs.gwMsgID, got[0].id, got[1].rs.gwMsgID, got[1].id)
	}
	if again := r.refusalExpired(a); again != nil {
		t.Fatalf("refusal A ended twice: %+v", again)
	}
}

// TestHeldReceiptsMatchRefusalsInOrder: as above, but the newer held
// receipt's timer runs first. Each receipt carries its own report.
func TestHeldReceiptsMatchRefusalsInOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := startReceiptGateway(t, ctx, Config{RejectReceiptWaitMs: 60000, EarlyReceiptWaitMs: 60000}, func(r *Router) {
		routeAllTo(t, r, &overtakingSubmitter{router: r, status: "DELIVRD"})
	})
	r := g.router
	const dst = "99910000089"
	r.awaitRejectReceipt(refusedMessage("GW-A", "engine", dst, "99900060"), 0x45)
	r.awaitRejectReceipt(refusedMessage("GW-B", "engine", dst, "99900060"), 0x45)
	// Different senders: refusals are matched by the handset address only.
	for i, id := range []string{"SMSC-1", "SMSC-2"} {
		d, err := smpp.ParseDeliver(receipt(dst, fmt.Sprintf("9990006%d", i), id, "UNDELIV", []byte{byte(i + 1)}))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.HandleDeliver(d); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // distinct hold times
	}
	r.early.mu.Lock()
	r2 := r.early.byID["SMSC-2"]
	r.early.mu.Unlock()
	r.expireEarlyReceipt("SMSC-2", r2) // R2's timer runs first
	got := g.collect(2, 5*time.Second)
	if a := got["GW-A"]; a == nil || !bytes.Equal(a.TLVs[0x1400], []byte{1}) {
		t.Fatalf("GW-A did not get the older receipt: %+v", a)
	}
	if b := got["GW-B"]; b == nil || !bytes.Equal(b.TLVs[0x1400], []byte{2}) {
		t.Fatalf("GW-B did not get the newer receipt: %+v", b)
	}
}

// hookSubmitter hands the router an UNDELIV receipt for its message, then
// runs during, then returns the id: the receipt is held while the submit is
// still on its way south.
type hookSubmitter struct {
	router *Router
	during func()
}

func (s *hookSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	src, dst, _, _ := smpp.ParseDeliverSM(body)
	d, err := smpp.ParseDeliver(receipt(dst, src, "SMSC-H", "UNDELIV", nil))
	if err != nil {
		return nil, err
	}
	if err := s.router.HandleDeliver(d); err != nil {
		return nil, err
	}
	s.during()
	return &smpp.SubmitResponse{MessageID: "SMSC-H"}, nil
}
func (s *hookSubmitter) ActiveConnections() int { return 1 }
func (s *hookSubmitter) IsHealthy() bool        { return true }
func (s *hookSubmitter) Close() error           { return nil }

// TestRefusalDoesNotTakeInflightReceipt: a refused submit's wait ends while
// an accepted submit to the same handset is on its way south and its UNDELIV
// receipt is held. The refusal does not take that receipt.
func TestRefusalDoesNotTakeInflightReceipt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const dst = "99910000066"
	var mu sync.Mutex
	var matches []refusalMatch
	sub := &hookSubmitter{}
	g := startReceiptGateway(t, ctx, Config{RejectReceiptWaitMs: 60000}, func(r *Router) {
		sub.router = r
		sub.during = func() {
			r.rejected.mu.Lock()
			rs := r.rejected.byDest[dst][0]
			r.rejected.mu.Unlock()
			m := r.refusalExpired(rs) // the refusal's timer fires now
			mu.Lock()
			matches = m
			mu.Unlock()
		}
		routeAllTo(t, r, sub)
	})
	g.router.awaitRejectReceipt(refusedMessage("GW-R", "engine", dst, "99900060"), 0x45)
	id := g.submit(t, dst)
	got := g.collect(1, 5*time.Second)
	if got[id] == nil {
		t.Fatalf("no receipt for the accepted submit %s", id)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(matches) != 1 || matches[0].held != nil {
		t.Fatalf("refusal took a receipt: %+v", matches)
	}
}

// TestExpiryDoesNotTakeInflightReceipt: a held UNDELIV receipt's wait ends
// while its submit is still on its way south; it is not given to a refused
// submit to the same handset and reaches its own submit.
func TestExpiryDoesNotTakeInflightReceipt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const dst = "99910000055"
	sub := &hookSubmitter{}
	g := startReceiptGateway(t, ctx, Config{RejectReceiptWaitMs: 60000}, func(r *Router) {
		sub.router = r
		sub.during = func() {
			r.early.mu.Lock()
			e := r.early.byID["SMSC-H"]
			r.early.mu.Unlock()
			r.expireEarlyReceipt("SMSC-H", e) // the receipt's timer fires now
		}
		routeAllTo(t, r, sub)
	})
	g.router.awaitRejectReceipt(refusedMessage("GW-R", "engine", dst, "99900060"), 0x45)
	t.Cleanup(func() { g.router.takeRejected(dst, "") }) // stops its timer
	id := g.submit(t, dst)
	got := g.collect(1, 5*time.Second)
	if got[id] == nil {
		t.Fatalf("no receipt for the accepted submit %s (got %v)", id, got)
	}
	if got["GW-R"] != nil {
		t.Fatal("the refused submit took the accepted submit's receipt")
	}
}

// TestReleasedReceiptDoesNotHoldTheForwardWorker: a client that is slow to take
// a receipt released by its submit does not keep the forward worker from
// sending the next message; with all release slots taken the receipt waits in
// the store.
func TestReleasedReceiptDoesNotHoldTheForwardWorker(t *testing.T) {
	calls, unblock := make(chan string, 10), make(chan struct{})
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls <- req.URL.Path
		<-unblock
	}))
	defer hook.Close()
	defer close(unblock)
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{ForwardQueueSize: 10, CallbackAllow: []string{"127.0.0.1"}}, zaptest.NewLogger(t))
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zap.NewNop()))
	t.Cleanup(r.StopDeliveries) // before the store closes
	south := &overtakingSubmitter{router: r, status: "DELIVRD"}
	routeAllTo(t, r, south)
	sent := func() int { south.mu.Lock(); defer south.mu.Unlock(); return south.n }
	send := func(id, conn string) {
		if err := r.store.SetJSON("callback:"+id, &CallbackRecord{GwMsgID: id, CallbackURL: hook.URL + "/" + id}); err != nil {
			t.Fatal(err)
		}
		r.enqueueForward(forwardTask{msg: &PendingSubmit{GwMsgID: id, ConnID: conn, MSISDN: "4917", SourceAddr: "1",
			RawBody: BuildSubmitSMBody("1", "4917", []byte("hi")), EnqueuedAt: time.Now()}})
	}
	r.StartForwardWorkers(1)
	send("GW-1", "rest-api")
	if got := <-calls; got != "/GW-1" {
		t.Fatalf("callback %s", got)
	}
	for range maxReleasing - 1 {
		r.releasing <- struct{}{}
	}
	send("GW-2", "rest-api")
	send("GW-3", "engine")
	waitUntil(t, "messages behind the slow receipt sent", func() bool { return sent() == 3 })
	waitUntil(t, "receipt for the engine in the store", func() bool { return r.store.PendingRetryCount() == 1 })
	var cb CallbackRecord
	waitUntil(t, "the callback in the store", func() bool {
		return r.store.GetJSON("callback:GW-2", &cb) == nil && cb.Payload != nil
	})
	if err := r.store.GetJSON("callback:GW-2", &cb); err != nil || cb.Payload == nil || cb.Payload.Status != "DELIVRD" || cb.Retries != 0 {
		t.Errorf("stored callback %+v, %v", cb, err)
	}
	waitUntil(t, "the entry of the retry loop", func() bool {
		n := 0
		_ = r.store.ScanPrefix("callback-retry:", func(string, []byte) error { n++; return nil })
		return n == 1
	})
	time.Sleep(20 * time.Millisecond) // it is due
	var drain sync.WaitGroup
	t.Cleanup(drain.Wait)
	drain.Go(r.drainCallbackRetries)
	select {
	case got := <-calls:
		if got != "/GW-2" {
			t.Errorf("callback %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("the stored callback is not sent")
	}
}

// TestRefusalsOfTwoSenders: refused submits of two senders to one handset. The
// failure receipt of the second sender, which comes first, goes to the second.
func TestRefusalsOfTwoSenders(t *testing.T) {
	const dst = "99910000090"
	setup := func(t *testing.T) (*Router, *rejectedSubmit) {
		r := NewRouter(openTestStore(t), newTestMetrics(),
			Config{ForwardQueueSize: 10, RejectReceiptWaitMs: 60000, EarlyReceiptWaitMs: 60000}, zaptest.NewLogger(t))
		r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zap.NewNop()))
		r.awaitRejectReceipt(refusedMessage("GW-A", "shop", dst, "1111"), 0x45)
		r.awaitRejectReceipt(refusedMessage("GW-B", "bank", dst, "2222"), 0x45)
		return r, r.rejected.byDest[dst][0]
	}
	for name, addrs := range map[string][2]string{"swapped": {dst, "2222"}, "not swapped": {"2222", dst}} {
		r, _ := setup(t)
		if rs := r.takeRejected(addrs[0], addrs[1]); rs == nil || rs.gwMsgID != "GW-B" {
			t.Errorf("%s: %+v", name, rs)
		}
		// Only A is left, and only one sender: the SMSC may have changed it.
		if rs := r.takeRejected(dst, "3333"); rs == nil || rs.gwMsgID != "GW-A" {
			t.Errorf("%s: %+v", name, rs)
		}
	}
	r, a := setup(t)
	if rs := r.takeRejected(dst, "3333"); rs != nil {
		t.Errorf("a receipt for neither sender went to %s", rs.gwMsgID)
	}
	// A's wait ends while B's receipt is held.
	d, err := smpp.ParseDeliver(receipt(dst, "2222", "SMSC-B", "UNDELIV", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.HandleDeliver(d); err != nil {
		t.Fatal(err)
	}
	if m := r.refusalExpired(a); len(m) != 1 || m[0].rs != a || m[0].held != nil {
		t.Errorf("A took B's receipt: %+v", m)
	}
	r.early.mu.Lock()
	defer r.early.mu.Unlock()
	if r.early.byID["SMSC-B"] == nil {
		t.Error("B's receipt is gone")
	}
}

// TestReleasedReceiptWaitsForItsTurn: a burst that takes all release slots for
// a moment does not send receipts through the store and its retry interval.
func TestReleasedReceiptWaitsForItsTurn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := startReceiptGateway(t, ctx, Config{}, func(r *Router) {
		routeAllTo(t, r, &overtakingSubmitter{router: r, status: "DELIVRD"})
	})
	for range maxReleasing {
		g.router.releasing <- struct{}{}
	}
	id := g.submit(t, "4917")
	time.Sleep(50 * time.Millisecond)
	for range maxReleasing {
		<-g.router.releasing
	}
	if g.collect(1, 5*time.Second)[id] == nil { // no retry loop runs here
		t.Error("the receipt did not go out when its turn came")
	}
}
