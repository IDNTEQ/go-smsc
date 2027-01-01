package gateway

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
)

// several lets more than one instance run, with short claims, for one test.
func several(t *testing.T) {
	shortClaims(t)
	old, every := severalInstances, watchEvery
	severalInstances, watchEvery = true, 50*time.Millisecond
	t.Cleanup(func() { severalInstances, watchEvery = old, every })
}

// twoStores opens the store of two instances, and waits until both know it.
func twoStores(t *testing.T) (a, b *MessageStore) {
	t.Helper()
	several(t)
	url := pgtest.URL(t)
	a, b = openStoreAs(t, url, "a", testLogger(t)), openStoreAs(t, url, "b", testLogger(t))
	for _, s := range []*MessageStore{a, b} {
		waitUntil(t, "the numbers are shared", func() bool { return len(s.seen().instances) == 2 && len(*s.numbers.Load()) == numberGroups/2 })
	}
	return a, b
}

func ids(list []*PendingSubmit) (out []string) {
	for _, p := range list {
		out = append(out, p.GwMsgID)
	}
	return out
}

// Each message that waits goes to one instance.
func TestInstances_ShareWhatWaits(t *testing.T) {
	a, b := twoStores(t)
	const n = 300
	var retry, room []*PendingSubmit
	for i := range n {
		retry = append(retry, &PendingSubmit{GwMsgID: gwID(fmt.Sprint("r", i)), ConnID: "c", MSISDN: fmt.Sprint("999100", i), RetryCount: 1, EnqueuedAt: time.Now()})
		room = append(room, &PendingSubmit{GwMsgID: gwID(fmt.Sprint("l", i)), ConnID: "c", MSISDN: fmt.Sprint("999100", i), Lane: "sb"})
	}
	storeWaiting(t, a, retry...)
	storeWaiting(t, a, room...)

	var mu sync.Mutex
	got := map[string]int{}
	var wg sync.WaitGroup
	for _, s := range []*MessageStore{a, b} {
		wg.Go(func() {
			own := 0
			for range 100 {
				r, err := s.DrainSubmitRetries(20)
				if err != nil {
					t.Error(err)
				}
				l, err := s.DrainLane("sb", 20)
				if err != nil {
					t.Error(err)
				}
				own += len(r)
				mu.Lock()
				for _, id := range append(ids(r), ids(l)...) {
					got[id]++
				}
				mu.Unlock()
				if len(r)+len(l) == 0 {
					break
				}
			}
			if own < n/4 || own > n*3/4 {
				t.Errorf("%s has %d of %d next attempts", s.instance, own, n)
			}
		})
	}
	wg.Wait()
	if len(got) != 2*n {
		t.Errorf("%d messages of %d", len(got), 2*n)
	}
	for id, k := range got {
		if k != 1 {
			t.Errorf("%s was taken %d times", id, k)
		}
	}
}

// A group of numbers moves only when none of its handsets is being sent a message.
func TestInstances_NumbersInUse(t *testing.T) {
	several(t)
	url := pgtest.URL(t)
	a := openStoreAs(t, url, "a", testLogger(t))
	var mu sync.Mutex
	var busy []string
	for i := range 1000 { // all groups, as good as certain
		busy = append(busy, fmt.Sprint("999100", i))
	}
	a.watch(storeHooks{taken: func([]*PendingSubmit) {}, retrying: func() []string {
		mu.Lock()
		defer mu.Unlock()
		return busy
	}})
	waitUntil(t, "all numbers", func() bool { return len(*a.numbers.Load()) == numberGroups })
	b := openStoreAs(t, url, "b", testLogger(t))
	waitUntil(t, "half of them", func() bool { return len(*a.numbers.Load()) == numberGroups/2 })
	time.Sleep(10 * watchEvery)
	if n := len(*b.numbers.Load()); n > numberGroups/8 {
		t.Errorf("b has %d groups that a works on", n)
	}
	mu.Lock()
	busy = nil
	mu.Unlock()
	waitUntil(t, "the other half", func() bool { return len(*b.numbers.Load()) == numberGroups/2 })
}

// When an instance dies, another one that runs takes its messages: what was not
// sent waits again, what may have been is for the hook.
func TestInstances_TakeOverWhileRunning(t *testing.T) {
	a, b := twoStores(t)
	storeNew(t, a, &PendingSubmit{GwMsgID: gwID("new"), ConnID: "c", MSISDN: "1"})
	storeDelivery(t, a, &PendingSubmit{GwMsgID: gwID("sent"), ConnID: "c", MSISDN: "1", Sent: true})
	storeNew(t, b, &PendingSubmit{GwMsgID: gwID("own"), ConnID: "c", MSISDN: "1"})
	taken := make(chan []*PendingSubmit, 10)
	b.watch(storeHooks{taken: func(l []*PendingSubmit) {
		if len(l) > 0 {
			taken <- l
		}
	}})
	time.Sleep(2 * claimTime)
	if len(taken) > 0 {
		t.Fatal("taken from an instance that runs")
	}
	a.abandon()
	select {
	case l := <-taken:
		if got := ids(l); !slices.Equal(got, []string{gwID("sent")}) || !l[0].Sent {
			t.Errorf("taken over: %v", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no takeover")
	}
	waitUntil(t, "all numbers", func() bool { return b.Alone() && len(*b.numbers.Load()) == numberGroups })
	if l, err := b.DrainSubmitRetries(0); err != nil || !slices.Equal(ids(l), []string{gwID("new")}) {
		t.Errorf("waiting: %v %v", l, err)
	}
}

// What an instance leaves that started and stopped between two looks is found.
func TestInstances_CameAndWent(t *testing.T) {
	several(t)
	watchEvery = time.Hour // the test looks itself
	url := pgtest.URL(t)
	a, b := openStoreAs(t, url, "a", testLogger(t)), openStoreAs(t, url, "b", testLogger(t))
	storeDelivery(t, b, &PendingSubmit{GwMsgID: gwID("sent"), ConnID: "c", MSISDN: "1", Sent: true})
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.lookAround(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ids(a.orphans); !slices.Equal(got, []string{gwID("sent")}) {
		t.Errorf("taken over: %v", got)
	}
}

// An instance that stops hands over at once.
func TestInstances_Stop(t *testing.T) {
	a, b := twoStores(t)
	storeNew(t, a, &PendingSubmit{GwMsgID: gwID("new"), ConnID: "c", MSISDN: "1"})
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the message", func() bool {
		l, err := b.DrainSubmitRetries(0)
		if err != nil {
			t.Fatal(err)
		}
		return len(l) == 1
	})
}

// share returns the connections that an instance has and how many work.
func share(g *receiptGateway) (have, up int) {
	sub, _ := g.router.poolManager.GetSubmitter("sb")
	st := sub.(*SMPPSubmitter).Stats()
	return st.Connections, st.Bound
}

// twoGateways starts two instances with the same pool.
func twoGateways(t *testing.T, sc *deliveringSMSC, pool SouthboundPoolConfig) (a, b *receiptGateway) {
	t.Helper()
	several(t)
	cfg := Config{DatabaseURL: pgtest.URL(t), Instance: "a"}
	a = poolGateway(t, sc, pool, cfg)
	cfg.Instance = "b"
	return a, poolGateway(t, sc, pool, cfg)
}

// The connections of a pool are for all instances together, and one that is
// alone has them all.
func TestInstances_ShareAPool(t *testing.T) {
	sc := startDeliveringSMSC(t)
	a, b := twoGateways(t, sc, SouthboundPoolConfig{Connections: 4})
	waitUntil(t, "two connections each", func() bool {
		ha, ua := share(a)
		hb, ub := share(b)
		return ha == 2 && ua == 2 && hb == 2 && ub == 2
	})
	for i := range 20 {
		for _, g := range []*receiptGateway{a, b} {
			g.submit(t, fmt.Sprint("9991000", i))
		}
	}
	a.collect(20, 10*time.Second)
	b.collect(20, 10*time.Second)
	a.router.store.abandon()
	waitUntil(t, "all connections", func() bool { h, u := share(b); return h == 4 && u == 4 })
}

// With one connection for two instances, the one without it passes its
// messages on, and gets the connection when the other dies.
func TestInstances_OneConnection(t *testing.T) {
	sc := startDeliveringSMSC(t)
	a, b := twoGateways(t, sc, SouthboundPoolConfig{Connections: 1})
	if h, _ := share(b); h != 0 {
		t.Fatalf("the second has %d connections", h)
	}
	for i := range 20 {
		b.submit(t, fmt.Sprint("9991000", i))
	}
	b.collect(20, 10*time.Second)
	if f := a.router.totalForwarded.Load(); f != 20 {
		t.Errorf("%d messages through the first", f)
	}
	for i := range 20 {
		if n := len(sc.submits(fmt.Sprint("9991000", i))); n != 1 {
			t.Errorf("message %d was sent %d times", i, n)
		}
	}
	// The connection goes, and with it the instance.
	sub, _ := a.router.poolManager.GetSubmitter("sb")
	sub.(*SMPPSubmitter).pool.Drop()
	a.router.store.abandon()
	id := b.submit(t, testDest)
	if d := b.collect(1, 10*time.Second)[id]; d == nil {
		t.Error("no receipt")
	}
	if h, u := share(b); h != 1 || u != 1 {
		t.Errorf("%d connections, %d bound", h, u)
	}
}

// The rate agreed with the SMSC is for all instances together.
func TestInstances_ShareTheRate(t *testing.T) {
	sc := startDeliveringSMSC(t)
	a, b := twoGateways(t, sc, SouthboundPoolConfig{Connections: 2, WindowSize: 50, MaxTPS: new(20)})
	waitUntil(t, "one connection each", func() bool { ha, _ := share(a); hb, ub := share(b); return ha == 1 && hb == 1 && ub == 1 })
	start := time.Now()
	var wg sync.WaitGroup
	for _, g := range []*receiptGateway{a, b} {
		wg.Go(func() {
			for i := range 21 {
				if _, err := g.engine.Submit(&smpp.SubmitRequest{MSISDN: fmt.Sprint("9991000", i), Payload: []byte("x"), RegisterDLR: true}); err != nil {
					t.Error(err)
				}
			}
			g.collect(21, 10*time.Second)
		})
	}
	wg.Wait()
	if d := time.Since(start); d < 1900*time.Millisecond {
		t.Errorf("42 messages at 20 per second took %s", d)
	}
}

// Messages for one handset go out one after the other also when the instance that
// makes their next attempts has no connection and passes them on.
func TestInstances_OneAfterTheOther(t *testing.T) {
	const takes = 150 * time.Millisecond
	sc := startDeliveringSMSC(t)
	sc.parallel = true
	a, _ := twoGateways(t, sc, SouthboundPoolConfig{Connections: 1, ResponseAfterDelivery: true})
	var list []*PendingSubmit
	for i := range 6 { // so that some are in the groups of each
		dest := fmt.Sprint("9991000", i)
		sc.mu.Lock()
		sc.plans[dest] = []answer{{wait: takes}}
		sc.mu.Unlock()
		for k := range 3 {
			list = append(list, &PendingSubmit{GwMsgID: gwID(fmt.Sprint(i, k)), ConnID: "engine", MSISDN: dest, SourceAddr: "OTA", RawBody: submitBody("OTA", 0, 0, dest, 0, 0, 0, 1, []byte("x")),
				EnqueuedAt: time.Now(), RetryCount: 1, NextAttempt: time.Now(), Deadline: time.Now().Add(time.Hour)})
		}
	}
	storeWaiting(t, a.router.store, list...)
	for i := range 6 {
		dest := fmt.Sprint("9991000", i)
		waitUntil(t, "three messages", func() bool { return len(sc.submits(dest)) == 3 })
		got := sc.submits(dest)
		for k := range 2 {
			if d := got[k+1].at.Sub(got[k].at); d < takes {
				t.Errorf("%s: the next message after %s", dest, d)
			}
		}
	}
}
