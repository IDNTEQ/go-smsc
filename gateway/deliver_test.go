package gateway

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
)

// northGateway is a router and server without pools: the tests hand it receipts
// as a worker of a pool does.
type northGateway struct {
	t      *testing.T
	router *Router
	server *Server
	store  *MessageStore
}

func startNorth(t *testing.T, wait time.Duration, accounts ...string) *northGateway {
	t.Helper()
	logger := zaptest.NewLogger(t, zaptest.Level(zap.WarnLevel))
	store := openTestStore(t)
	cfg := Config{ListenAddr: "127.0.0.1:0", ReconnectGraceSec: 60}
	srv := NewServer(cfg, testAccounts(t, store, accounts...), newTestMetrics(), logger)
	srv.answerWait = wait
	r := NewRouter(store, newTestMetrics(), cfg, logger)
	srv.SetRouter(r)
	r.SetServer(srv)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.StopDeliveries)
	t.Cleanup(srv.Stop)
	go r.RunRetryLoop(t.Context(), time.Second, time.Hour)
	return &northGateway{t, r, srv, store}
}

// session is a client session on a bare socket. It reads and answers only
// after thaw.
type session struct {
	c     net.Conn
	delay time.Duration // before each answer

	mu   sync.Mutex
	got  map[string]int // deliver_sm by their text
	last time.Time
}

func (g *northGateway) bind(id string) *session {
	g.t.Helper()
	before := g.server.ConnectionCount()
	c, err := net.Dial("tcp", g.server.listener.Addr().String())
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Write(smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdBindTransceiver, SequenceNumber: 1,
		Body: smpp.EncodeBind(smpp.BindTransceiver, id, "pw", "", 0x34)})); err != nil {
		g.t.Fatal(err)
	}
	waitUntil(g.t, "the bind", func() bool { return g.server.ConnectionCount() == before+1 })
	return &session{c: c, got: map[string]int{}}
}

func (s *session) thaw(delay time.Duration) *session {
	s.delay = delay
	go func() {
		var writing sync.Mutex
		for {
			h := make([]byte, 16)
			if _, err := io.ReadFull(s.c, h); err != nil {
				return
			}
			b := make([]byte, binary.BigEndian.Uint32(h)-16)
			if _, err := io.ReadFull(s.c, b); err != nil {
				return
			}
			if binary.BigEndian.Uint32(h[4:]) != smpp.CmdDeliverSM {
				continue
			}
			d, err := smpp.ParseDeliver(b)
			if err != nil {
				return
			}
			s.mu.Lock()
			s.got[string(d.Payload)]++
			s.last = time.Now()
			s.mu.Unlock()
			time.AfterFunc(s.delay, func() {
				writing.Lock()
				defer writing.Unlock()
				_, _ = s.c.Write(smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdDeliverSMResp, SequenceNumber: binary.BigEndian.Uint32(h[12:]), Body: []byte{0}}))
			})
		}
	}()
	return s
}

func (s *session) count() (messages, copies int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.got {
		copies += n
	}
	return len(s.got), copies
}

// receipts passes on n receipts for a client with the 100 workers of one
// southbound connection and returns how long that took.
func (g *northGateway) receipts(to string, from, n int) time.Duration {
	start := time.Now()
	var wg sync.WaitGroup
	work := make(chan int)
	for range 100 {
		wg.Go(func() {
			for i := range work {
				g.receipt(to, i)
			}
		})
	}
	for i := range n {
		work <- from + i
	}
	close(work)
	wg.Wait()
	return time.Since(start)
}

func (g *northGateway) receipt(to string, i int) {
	id := fmt.Sprintf("%s-%d", to, i)
	pd := &PendingDeliver{PDUBody: BuildDeliverSMBody("1", "2", 0x04, []byte(id)), ESMClass: 0x04}
	if err := g.router.sendNorth(to, id, pd, false, handover, func(bool) {}); err != nil {
		g.t.Error(err)
	}
}

// The only session of a client freezes and comes back. Meanwhile it gets no
// more than its window, the workers go on, and all receipts wait in the store.
// Afterwards each comes once: the late answers count.
func TestFrozenSessionComesBack(t *testing.T) {
	g := startNorth(t, time.Second, "a:pw", "b:pw")
	a, b := g.bind("a"), g.bind("b").thaw(0)
	if took := g.receipts("a", 0, 1000); took > 2*time.Second {
		t.Errorf("the workers were busy for %s", took)
	}
	if took := g.receipts("b", 0, 1000); took > 2*time.Second {
		t.Errorf("another client: %s", took)
	}
	time.Sleep(2500 * time.Millisecond) // the window is past answerWait
	if n := g.store.PendingRetryCount(); n != 1000 {
		t.Errorf("%d receipts in the store, want 1000", n)
	}
	a.thaw(0)
	waitUntil(t, "all receipts of a", func() bool { n, _ := a.count(); return n == 1000 })
	waitUntil(t, "the store empty", func() bool { return g.store.PendingRetryCount() == 0 })
	if _, copies := a.count(); copies > 1000+sessionWindow {
		t.Errorf("%d copies of 1000 receipts", copies)
	} else {
		t.Logf("%d copies of 1000 receipts", copies)
	}
	waitUntil(t, "all receipts of b", func() bool { n, copies := b.count(); return n == 1000 && copies == 1000 })
}

// A frozen session next to one that answers: that one gets everything, what the
// frozen one had after answerWait, and once.
func TestFrozenSessionNextToAnother(t *testing.T) {
	g := startNorth(t, time.Second, "a:pw")
	frozen := g.bind("a")
	live := g.bind("a").thaw(0)
	start := time.Now()
	g.receipts("a", 0, 1000)
	waitUntil(t, "all at the other session", func() bool { n, _ := live.count(); return n == 1000 })
	if took := live.last.Sub(start); took < time.Second || took > 4*time.Second {
		t.Errorf("the last receipt came after %s", took)
	}
	// It ends without having answered: nothing comes again.
	_ = frozen.c.Close()
	waitUntil(t, "one session", func() bool { return g.server.ConnectionCount() == 1 })
	time.Sleep(500 * time.Millisecond)
	if _, copies := live.count(); copies != 1000 || g.store.PendingRetryCount() != 0 {
		t.Errorf("%d copies of 1000, %d stored", copies, g.store.PendingRetryCount())
	}
}

// What a session had when it ended goes to another one at once.
func TestEndedSessionGivesBack(t *testing.T) {
	g := startNorth(t, time.Minute, "a:pw")
	first := g.bind("a")
	g.receipts("a", 0, 50)
	live := g.bind("a").thaw(0)
	start := time.Now()
	_ = first.c.Close()
	waitUntil(t, "all at the other session", func() bool { n, _ := live.count(); return n == 50 })
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("after %s", took)
	}
}

// A client far away answers after 400 ms. It gets each receipt once, as fast as
// its window allows, and does not keep the workers from the others.
func TestSlowClient(t *testing.T) {
	g := startNorth(t, answerWait, "slow:pw")
	slow := g.bind("slow").thaw(400 * time.Millisecond)
	start := time.Now()
	if took := g.receipts("slow", 0, 1000); took > 2*time.Second {
		t.Errorf("the workers were busy for %s", took)
	}
	waitUntil(t, "all receipts", func() bool { n, _ := slow.count(); return n == 1000 })
	if took := slow.last.Sub(start); took > 12*time.Second { // 4 s at best
		t.Errorf("the last receipt came after %s", took)
	} else {
		t.Logf("1000 receipts in %s", took)
	}
	waitUntil(t, "the store empty", func() bool { return g.store.PendingRetryCount() == 0 })
	if _, copies := slow.count(); copies != 1000 {
		t.Errorf("%d copies of 1000 receipts", copies)
	}
}

// An MO for a client without room waits for it. It does not go to another
// client, as it would when its own is away.
func TestMOWaitsForItsClient(t *testing.T) {
	g := startNorth(t, answerWait, "a:pw", "b:pw")
	g.router.noteClientOf("4917", "a")
	waitUntil(t, "the client of the number", func() bool { return lastClient(g.router, "4917") == "a" })
	g.bind("a")
	b := g.bind("b").thaw(0)
	for i := range 2 * sessionWindow {
		d, err := smpp.ParseDeliver(BuildDeliverSMBody("4917", "2", 0, fmt.Append(nil, i)))
		if err != nil {
			t.Fatal(err)
		}
		if err := g.router.HandleDeliver(d); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := b.count(); n != 0 {
		t.Errorf("another client got %d MO", n)
	}
	if n := g.store.PendingRetryCount(); n != 2*sessionWindow {
		t.Errorf("%d MO stored, want %d", n, 2*sessionWindow)
	}
}

// MO without a client, and those of one that is away for good, follow each other
// as fast as another client takes them, next to many receipts that must wait.
func TestStoredMOForAnyClient(t *testing.T) {
	g := startNorth(t, answerWait, "a:pw")
	var stored sync.WaitGroup // side by side, to share transactions
	for i := range 3000 {
		for _, pd := range []*PendingDeliver{{TargetConnID: "gone", ESMClass: 0x04}, {}, {TargetConnID: "gone"}} {
			pd.EnqueuedAt, pd.PDUBody = time.Now(), BuildDeliverSMBody("1", "2", pd.ESMClass, fmt.Append(nil, pd.TargetConnID, i))
			stored.Go(func() {
				if err := g.store.EnqueueRetry(fmt.Sprint(pd.TargetConnID, pd.ESMClass, i), pd, false); err != nil {
					t.Error(err)
				}
			})
		}
	}
	stored.Wait()
	a := g.bind("a").thaw(0)
	start := time.Now()
	waitUntil(t, "all MO", func() bool { n, _ := a.count(); return n == 6000 })
	if took := time.Since(start); took > 8*time.Second { // 30 batches; one each interval is 30 s
		t.Errorf("6000 MO took %s", took)
	}
	waitUntil(t, "only the 3000 receipts in the store", func() bool { return g.store.PendingRetryCount() == 3000 })
}

// A session that has missed an answer gets nothing before a sign of life, then
// one deliver_sm at a time until it answers one.
func TestSessionThatMissedAnAnswer(t *testing.T) {
	c := NewConnection("a", nil, zaptest.NewLogger(t))
	late := 0
	d := c.expect(false, time.Hour, func() { late++ })
	if d == nil {
		t.Fatal("no room")
	}
	d.timer.Stop()
	c.missed(d)
	if err := <-d.result; !errors.Is(err, errNoAnswer) {
		t.Fatal(err)
	}
	if c.hasRoom() {
		t.Error("room without a sign of life")
	}
	c.lastActivity.Store(time.Now().Add(time.Second).UnixNano())
	probe := c.expect(false, time.Hour, nil)
	if probe == nil {
		t.Fatal("no room after a sign of life")
	}
	if c.hasRoom() {
		t.Error("not one at a time")
	}
	c.answered(probe.seq, smpp.StatusOK)
	if err := <-probe.result; err != nil || !c.hasRoom() || c.expect(true, time.Hour, nil) == nil || c.expect(true, time.Hour, nil) == nil {
		t.Errorf("%v, and no full window after an answer", err)
	}
	c.answered(d.seq, smpp.StatusOK)
	c.answered(d.seq, smpp.StatusOK)
	if late != 1 {
		t.Errorf("%d late answers counted, want 1", late)
	}
	c.endDelivers()
	if c.hasRoom() || c.expect(false, time.Hour, nil) != nil {
		t.Error("room after the end")
	}
}

// Neither a client nor the store has the receipt: the SMSC must keep it.
func TestReceiptNotKeptIsAnError(t *testing.T) {
	r := NewRouter(nil, newTestMetrics(), Config{}, zaptest.NewLogger(t))
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), r.logger))
	r.smscCorrelation.Set("S1", &correlation{GwMsgID: "G1", NorthConnID: "a"})
	d, err := smpp.ParseDeliver(receipt("1", "2", "S1", "DELIVRD", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.HandleDeliver(d); !errors.Is(err, errNotKept) {
		t.Errorf("%v", err)
	}
}
