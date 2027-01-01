package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
)

func TestCongestionOfALoad(t *testing.T) {
	for _, c := range []struct {
		load Load
		want int
	}{
		{Load{}, 0},
		{Load{0, 1000}, 0},
		{Load{1000, 1000}, 30},
		{Load{3000, 1000}, 90},
		{Load{30000, 1000}, 99},
		{Load{15, 0}, 45}, // a start from nothing, or nothing leaves
		{Load{100, 0}, 99},
	} {
		if got := c.load.Congestion(); got != c.want {
			t.Errorf("%+v: %d, want %d", c.load, got, c.want)
		}
	}
}

// The rate is that of the time in which messages waited, also after a pause, and
// a message counts once however often it is counted out.
func TestLoadMeterRate(t *testing.T) {
	now := time.Now()
	a := &accountLoad{unsent: map[string]struct{}{"next": {}}, at: now}
	for range 1000 { // 10 s with 100 per second
		now = now.Add(10 * time.Millisecond)
		a.pass(now)
		a.sent++
	}
	if r := a.load().PerSecond; r < 90 || r > 110 {
		t.Errorf("rate %.1f, want 100", r)
	}
	delete(a.unsent, "next")
	a.pass(now.Add(time.Hour))
	if r := a.load().PerSecond; r < 90 || r > 110 {
		t.Errorf("rate %.1f after a pause without messages, want 100", r)
	}

	var m loadMeter
	m.add("a", "1")
	m.add("a", "1")
	m.add("a", "2")
	m.drop("a", "1", true)
	m.drop("a", "1", true)
	m.drop("b", "2", true)
	if l := m.of("a", 0); l.Unsent != 1 || l.PerSecond < 0.9 || l.PerSecond > 1 {
		t.Errorf("load %+v, want 1 unsent and 1 sent", l)
	}
}

// clientOf connects one more client of the account "engine" that speaks SMPP 5.0.
func clientOf(t *testing.T, g *receiptGateway, version byte) *smpp.Pool {
	t.Helper()
	host, port, _ := net.SplitHostPort(g.router.server.cfg.ListenAddr)
	n, _ := strconv.Atoi(port)
	p := smpp.NewPool(smpp.Config{Host: host, Port: n, SystemID: "engine", Password: "secret", SourceAddr: "99900060",
		InterfaceVersion: version}, smpp.PoolConfig{Connections: 1, WindowSize: 50},
		func(d *smpp.Deliver) error { g.got <- d; return nil }, testLogger(t))
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func submitTo(t *testing.T, p *smpp.Pool, dest string) string {
	t.Helper()
	r, err := p.Submit(&smpp.SubmitRequest{MSISDN: dest, Payload: []byte("x"), RegisterDLR: true})
	if err != nil || r.Error != nil {
		t.Fatalf("submit: %v %+v", err, r)
	}
	return r.MessageID
}

// A client sees its messages wait, in the answer to a submit and to an
// enquire_link, and sees it end. Those that wait for their handset do not count.
func TestLoadSignal(t *testing.T) {
	sc := startDeliveringSMSC(t)
	const off = "99910000700"
	sc.plans[off] = []answer{absentAlertSet, delivered}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{WindowSize: 1, RequestAlert: true})
	p := clientOf(t, g, 0x50)
	if v, at := p.Congestion(); v != smpp.NoCongestionState || !at.IsZero() {
		t.Fatalf("before any answer: %d at %v", v, at)
	}
	p.EnquireLink(time.Second)
	if v, at := p.Congestion(); v != 0 || at.IsZero() {
		t.Fatalf("idle: %d at %v", v, at)
	}
	waiting := submitTo(t, p, off)
	waitUntil(t, "the message waits for its handset", func() bool {
		q, err := p.QuerySM(waiting)
		if err != nil {
			t.Fatal(err)
		}
		_, held := q.TLVs[tagWaiting]
		return held && q.MessageState == smpp.MsgStateEnRoute
	})
	p.EnquireLink(time.Second)
	if v, _ := p.Congestion(); v != 0 {
		t.Errorf("%d with one message that waits for its handset, want 0", v)
	}

	const n = 60
	var last string
	for i := range n {
		dest := fmt.Sprintf("9991%07d", 800+i)
		sc.mu.Lock()
		sc.plans[dest] = []answer{{wait: 50 * time.Millisecond}}
		sc.mu.Unlock()
		last = submitTo(t, p, dest)
	}
	if v, _ := p.Congestion(); v < congested {
		t.Errorf("%d with about %d messages before a next hop that takes 20 per second, want at least %d", v, n, congested)
	}
	q, err := p.QuerySM(last)
	if err != nil {
		t.Fatal(err)
	}
	if _, held := q.TLVs[tagWaiting]; held || q.MessageState != smpp.MsgStateScheduled {
		t.Errorf("state %d, held %v of a message that was not sent yet, want SCHEDULED", q.MessageState, held)
	}
	if q, err := clientOf(t, g, 0x34).QuerySM(last); err != nil || q.MessageState != smpp.MsgStateEnRoute {
		t.Errorf("SMPP 3.4: %+v, %v, want ENROUTE", q, err)
	}
	if _, err := p.QuerySMFrom(last, "99900061", 0, 0); err == nil {
		t.Error("the message of another source address was found")
	}
	waitUntil(t, "the last one is delivered", func() bool {
		q, err := p.QuerySM(last)
		return err == nil && q.MessageState == smpp.MsgStateDelivered && len(q.FinalDate) == 16
	})
	waitUntil(t, "nothing waits", func() bool {
		p.EnquireLink(time.Second)
		v, _ := p.Congestion()
		return v == 0 && g.router.store.Load("engine").Unsent == 0
	})

	// Nothing leaves the queue of a paused account.
	if err := g.router.store.SetPaused("engine", true); err != nil {
		t.Fatal(err)
	}
	p.EnquireLink(time.Second)
	if v, _ := p.Congestion(); v != maxCongestion {
		t.Errorf("%d for a paused account, want %d", v, maxCongestion)
	}
}

func TestQueryOfAnUnknownMessage(t *testing.T) {
	g := deliveryGateway(t, startDeliveringSMSC(t), SouthboundPoolConfig{})
	p := clientOf(t, g, 0x50)
	other := &PendingSubmit{GwMsgID: newMsgID(), ConnID: "other", MSISDN: testDest}
	if err := g.router.acceptNow(other); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{other.GwMsgID, newMsgID(), "nonsense", ""} {
		_, err := p.QuerySM(id)
		var se *smpp.StatusError
		if !errors.As(err, &se) || se.Status != smpp.StatusQueryFail {
			t.Errorf("query of %q: %v, want ESME_RQUERYFAIL", id, err)
		}
	}
}

// A 3.4 client gets no parameters that it does not know.
func TestNoLoadSignalForSMPP34(t *testing.T) {
	g := deliveryGateway(t, startDeliveringSMSC(t), SouthboundPoolConfig{})
	p := clientOf(t, g, 0x34)
	submitTo(t, p, testDest)
	p.EnquireLink(time.Second)
	if v, at := p.Congestion(); v != smpp.NoCongestionState || at.IsZero() {
		t.Errorf("%d at %v, want none", v, at)
	}
}

// The count survives a full queue: messages go through the store and back.
func TestLoadSignalThroughTheStore(t *testing.T) {
	south := &countingSubmitter{}
	r := forwardQueueRouter(t, south, Config{ForwardQueueSize: 2})
	forward(t, r, firstN(200)...)
	waitUntil(t, "overflow in the store", func() bool { return r.SubmitRetryCount() > 0 })
	r.StartForwardWorkers(4)
	waitUntil(t, "all sent", func() bool { return south.total() == 200 })
	waitUntil(t, "nothing unsent", func() bool {
		for name := range r.store.LocalLoads() {
			if r.store.Load(name).Unsent != 0 {
				return false
			}
		}
		return true
	})
}

type fixedSubmitter struct {
	Submitter
	resp *smpp.SubmitResponse
	err  error
}

func (s fixedSubmitter) SubmitRaw([]byte) (*smpp.SubmitResponse, error) { return s.resp, s.err }
func (fixedSubmitter) ActiveConnections() int                           { return 1 }

func (fixedSubmitter) Close() error    { return nil }
func (fixedSubmitter) IsHealthy() bool { return true }

// A pool that refuses for its own load, or is down, is a reason to wait: no next
// hop has the messages.
func TestLoadWhenNothingCanGo(t *testing.T) {
	for _, c := range []struct {
		name  string
		south Submitter
	}{
		{"refused as too many", fixedSubmitter{resp: &smpp.SubmitResponse{Error: &smpp.StatusError{Status: smpp.StatusThrottled}}}},
		{"no connection", fixedSubmitter{err: smpp.ErrNotBound}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := NewRouter(openTestStore(t), newTestMetrics(), Config{MaxSubmitRetries: 5}, zaptest.NewLogger(t))
			routeAllTo(t, r, c.south)
			t.Cleanup(r.StopDeliveries)
			r.StartForwardWorkers(4)
			forward(t, r, firstN(60)...)
			waitUntil(t, "all tried", func() bool { return r.store.SubmitQueues()[queueReady] == 60 })
			if l := r.store.Load("engine"); l.Unsent != 60 || l.Congestion() < congested {
				t.Errorf("load %+v, congestion %d", l, l.Congestion())
			}
		})
	}
}

// A count in the database does not undo what happened while it ran.
func TestCountKeepsWhatHappensMeanwhile(t *testing.T) {
	var a accountQueues
	a.init()
	a.add("a", queueReady, 100)
	a.startCount()
	a.add("a", queueReady, -99)
	a.replace(map[string]*[queueCount + 1]int{"a": {queueReady: 100}}, nil)
	a.stopCount()
	if n := a.ready("a"); n != 1 {
		t.Errorf("%d, want 1", n)
	}
}

// A message that was not sent after all counts again, once.
func TestLoadMeterBack(t *testing.T) {
	var m loadMeter
	m.add("a", "1")
	m.drop("a", "1", true)
	m.back("a", "1")
	m.back("a", "1")
	if l := m.of("a", 0); l.Unsent != 1 || l.PerSecond != 0 {
		t.Errorf("%+v", l)
	}
}

// A message that was tried before does not count, whatever becomes of its next
// attempt.
func TestLoadOfARepeatedAttempt(t *testing.T) {
	s := openTestStore(t)
	p := &PendingSubmit{GwMsgID: gwID("m"), ConnID: "a", MSISDN: "1", EnqueuedAt: time.Now()}
	storeNew(t, s, p)
	for i, want := range []int{1, 0, 0} {
		if err := s.MarkSent(p); err != nil {
			t.Fatal(err)
		}
		p.Sent = true
		if i != 1 {
			s.notTaken(p)
		}
		if n := s.Load("a").Unsent; n != want {
			t.Errorf("attempt %d: %d unsent, want %d", i+1, n, want)
		}
	}
}

// With everything in the store the rate of better times does not last.
func TestLoadMeterRateWithMessagesInTheStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m loadMeter
		for i := range 1000 {
			m.add("a", strconv.Itoa(i))
		}
		for i := range 1000 {
			time.Sleep(time.Millisecond)
			m.drop("a", strconv.Itoa(i), true)
		}
		before := m.of("a", 500).PerSecond
		time.Sleep(30 * time.Second)
		if after := m.of("a", 500).PerSecond; before < 500 || after > 1 {
			t.Errorf("%.0f per second, later %.0f", before, after)
		}
	})
}

// The load of an account covers what it has at every instance.
func TestInstances_Load(t *testing.T) {
	a, b := twoStores(t)
	for i := range 40 {
		a.load.add("x", fmt.Sprint("a", i))
		b.load.add("x", fmt.Sprint("b", i))
	}
	b.load.add("y", "b")
	for _, s := range []*MessageStore{a, b} {
		waitUntil(t, "the load of both", func() bool { return s.Load("x").Unsent == 80 && s.Load("y").Unsent == 1 })
	}
	if got := a.Load("x").Congestion(); got != 99 {
		t.Errorf("congestion %d", got)
	}
	b.abandon()
	waitUntil(t, "a alone", func() bool { return a.Load("x").Unsent == 40 && a.Load("y").Unsent == 0 })
}
