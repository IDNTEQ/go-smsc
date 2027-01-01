package gateway

import (
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
)

// several lets more than one instance run, with short claims, for one test.
func several(t *testing.T) {
	shortClaims(t)
	every := watchEvery
	watchEvery = 50 * time.Millisecond
	t.Cleanup(func() { watchEvery = every })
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
	a.router.store.abandon() // first, or it can take the connection again
	sub.(*SMPPSubmitter).pool.Drop()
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

// bindTo binds a client to an instance; got gets what it receives.
func bindTo(t *testing.T, g *receiptGateway, systemID string, got func(*smpp.Deliver)) (*smpp.Client, error) {
	t.Helper()
	host, port, _ := net.SplitHostPort(g.addr)
	n, _ := strconv.Atoi(port)
	c := smpp.NewClient(smpp.Config{Host: host, Port: n, SystemID: systemID, Password: "secret", EnquireLinkSec: 30},
		func(d *smpp.Deliver) error { got(d); return nil }, testLogger(t))
	err := c.Connect(t.Context())
	t.Cleanup(func() { _ = c.Close() })
	return c, err
}

// A receipt and an MO reach their client at the instance where it is, and
// max_binds, max_tps and a kick are for its sessions at all of them.
func TestInstances_ClientElsewhere(t *testing.T) {
	sc := startDeliveringSMSC(t)
	a, b := twoGateways(t, sc, SouthboundPoolConfig{Connections: 2})
	accounts := testAccounts(t, a.router.store, "other:secret")
	cfg, err := accounts.Get("other")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxBinds = 2
	if err := accounts.Put(cfg); err != nil {
		t.Fatal(err)
	}
	got := make(chan *smpp.Deliver, 10)
	atA, err := bindTo(t, a, "other", func(d *smpp.Deliver) { got <- d })
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the other knows the session", func() bool { return b.srv.receivesElsewhere("other") })

	// The client of a number, known to the other instance.
	if r, err := atA.Submit(&smpp.SubmitRequest{MSISDN: testDest, Payload: []byte("x")}); err != nil || r.Error != nil {
		t.Fatal(err, r)
	}
	<-got // its receipt
	mo := smpp.EncodeSubmitSM(testDest, 1, 1, "123", 1, 1, 0, 0, 0, 0, []byte("hello"))
	if err := b.router.HandleDeliver(&smpp.Deliver{SourceAddr: testDest, DestAddr: "123", Body: mo, Payload: []byte("hello")}); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-got:
		if string(d.Payload) != "hello" {
			t.Errorf("got %q", d.Payload)
		}
	case <-time.After(5 * time.Second):
		t.Error("no MO")
	}
	pd := &PendingDeliver{MSISDN: testDest, PDUBody: receipt(testDest, "123", "x", "DELIVRD", nil), ESMClass: 4}
	if err := b.router.sendNorth("other", gwID("r"), pd, false, handover, func(bool) {}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Error("no receipt")
	}

	if _, err := bindTo(t, b, "other", func(d *smpp.Deliver) { got <- d }); err != nil {
		t.Fatal(err)
	}
	if _, err := bindTo(t, a, "other", func(*smpp.Deliver) {}); err == nil {
		t.Error("a third session with max_binds 2")
	}
	waitUntil(t, "half of the rate", func() bool { return a.srv.partOfTPS("other", 10, 1) == 5 && b.srv.partOfTPS("other", 10, 1) == 5 })
	for _, limit := range []int{1, 3, 7} {
		for second := range int64(5) {
			if x, y := a.srv.partOfTPS("other", limit, second), b.srv.partOfTPS("other", limit, second); x+y != limit {
				t.Errorf("second %d: %d and %d of %d", second, x, y, limit)
			}
		}
	}

	// Another client sends to the number, at the other instance.
	b.submit(t, testDest)

	if n := b.srv.Kick("other"); n != 2 {
		t.Errorf("%d sessions closed", n)
	}
	waitUntil(t, "no session left", func() bool { return a.srv.GetConnection("other") == nil && b.srv.GetConnection("other") == nil })
	waitUntil(t, "no place taken", func() bool { return countRows(t, a.router.store, "leases WHERE name = 'client:other'") == 0 })
	if a.srv.GetConnection("engine") == nil {
		t.Error("another client was closed too")
	}
}

// An MO of a client that has left the other instance waits for it for the grace.
func TestInstances_Grace(t *testing.T) {
	a, b := twoGateways(t, startDeliveringSMSC(t), SouthboundPoolConfig{Connections: 2})
	testAccounts(t, a.router.store, "other:secret")
	c, err := bindTo(t, a, "other", func(*smpp.Deliver) {})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the session", func() bool { return b.srv.receivesElsewhere("other") })
	if b.router.mayGoToAny("other") {
		t.Error("its MO go to any client although it is there")
	}
	_ = c.Close()
	waitUntil(t, "the end of the session", func() bool { return !b.srv.receivesElsewhere("other") })
	if b.router.mayGoToAny("other") {
		t.Error("its MO go to any client at once")
	}
}

// What is changed at one instance holds at the other.
func TestInstances_Settings(t *testing.T) {
	several(t)
	url := pgtest.URL(t)
	type instance struct {
		r       *Router
		rc      *RouteConfigStore
		pm      *PoolManager
		filters *Filters
		set     *SettingsStore
	}
	start := func(name string) *instance {
		store := openStoreAs(t, url, name, testLogger(t))
		i := &instance{r: NewRouter(store, newTestMetrics(), Config{}, store.logger)}
		box, err := NewSecretBox(make([]byte, 32))
		if err != nil {
			t.Fatal(err)
		}
		i.rc = NewRouteConfigStore(store, box)
		i.r.SetRouteConfig(i.rc)
		i.pm = NewPoolManager(i.r.HandleDeliver, store.logger)
		i.r.SetPoolManager(i.pm)
		t.Cleanup(i.pm.Close)
		i.r.SetMTRoutes(nil)
		i.r.SetMORoutes(nil)

		if i.filters, err = NewFilters(store); err != nil {
			t.Fatal(err)
		}
		if i.set, err = NewSettingsStore(store); err != nil {
			t.Fatal(err)
		}
		if err := i.r.RecoverDeliveries(); err != nil {
			t.Fatal(err)
		}
		return i
	}
	a, b := start("a"), start("b")
	pool := func(window int) *SouthboundPoolConfig {
		sc := startDeliveringSMSC(t)
		return &SouthboundPoolConfig{Name: "sb", Host: "127.0.0.1", Port: sc.ln.Addr().(*net.TCPAddr).Port, SystemID: "gw", Password: "pw", Connections: 2, WindowSize: window}
	}
	cfg := pool(5)
	change := func(f func() error) {
		t.Helper()
		a.r.store.settingsMu.RLock()
		defer a.r.store.settingsMu.RUnlock()
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	change(func() error {
		if err := a.pm.Add(t.Context(), cfg); err != nil {
			return err
		}
		return a.rc.SavePoolConfig(cfg)
	})
	change(func() error { return a.rc.SaveMTRoute(&MTRoute{Prefix: "49", Pools: []RoutePool{{Name: "sb"}}}) })
	change(func() error { _, err := a.filters.AddNumbers([]string{"123"}, "", ""); return err })
	change(func() error { return a.set.Put(Settings{CDRRetentionDays: 7, CDRChargeOn: CDRSubmit}) })
	change(func() error { return a.r.store.SetPaused("x", true) })
	waitUntil(t, "the settings", func() bool {
		return b.pm.Health("sb").Healthy && len(b.r.mtRoutes.ListRoutes()) == 1 && b.filters.Blocked("123") &&
			b.set.Get().CDRRetentionDays == 7 && b.r.store.Paused("x")
	})
	sub, _ := b.pm.GetSubmitter("sb")
	change(func() error { _, err := a.filters.RemoveNumbers([]string{"123"}); return err })
	waitUntil(t, "the filter", func() bool { return !b.filters.Blocked("123") })
	if now, _ := b.pm.GetSubmitter("sb"); now != sub {
		t.Error("the pool was connected again although it did not change")
	}
	change(func() error { c := pool(7); _ = a.pm.Replace(t.Context(), c); return a.rc.SavePoolConfig(c) })
	waitUntil(t, "the changed pool", func() bool { return b.pm.GetConfig("sb").WindowSize == 7 })
	// A stored pool that cannot be read holds up no other.
	change(func() error { return a.r.store.SetJSON("pool:old", map[string]any{"name": "old", "password": "plain"}) })
	change(func() error {
		c := pool(3)
		c.Name = "new"
		_ = a.pm.Add(t.Context(), c)
		return a.rc.SavePoolConfig(c)
	})
	waitUntil(t, "the new pool", func() bool { return b.pm.Health("new").Healthy })
	change(func() error { return a.r.store.SetJSON("pool:new", map[string]any{"name": "new", "password": "plain"}) })
	change(func() error { _ = a.pm.Remove("sb"); return a.rc.DeletePoolConfig("sb") })
	waitUntil(t, "no pool", func() bool { return b.pm.GetConfig("sb") == nil })
	if b.pm.GetConfig("new") == nil {
		t.Error("a pool is gone because its record cannot be read")
	}
	change(func() error { _ = a.pm.Remove("new"); return a.rc.DeletePoolConfig("new") })
	waitUntil(t, "no lease left", func() bool { return countRows(t, a.r.store, "leases WHERE name LIKE 'pool:%'") == 0 })
}

// The receipt of a message can come to an instance that did not send it, before
// the answer is stored.
func TestInstances_ReceiptElsewhere(t *testing.T) {
	a, b := twoGateways(t, startDeliveringSMSC(t), SouthboundPoolConfig{Connections: 2})
	p := &PendingSubmit{GwMsgID: gwID("m"), ConnID: "engine", MSISDN: testDest, SourceAddr: "OTA", RawBody: []byte("x")}
	storeDelivery(t, a.router.store, &PendingSubmit{GwMsgID: p.GwMsgID, ConnID: p.ConnID, MSISDN: p.MSISDN, SourceAddr: p.SourceAddr, RawBody: p.RawBody, Sent: true})
	d := &smpp.Deliver{SourceAddr: testDest, DestAddr: "OTA", ESMClass: 0x04, Body: receipt(testDest, "OTA", "S-1", "DELIVRD", nil),
		Payload: []byte("id:S-1 sub:001 dlvrd:001 submit date:2612080900 done date:2612080900 stat:DELIVRD err:000 text:")}
	if err := b.router.HandleDeliver(d); err != nil {
		t.Fatal(err)
	}
	p.Sent, p.SmscMsgID = true, "S-1"
	a.router.store.Answered(p, func() {})
	if got := b.collect(1, 5*time.Second); got[p.GwMsgID] == nil {
		t.Errorf("got %v", got)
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

// Settings that could not be read are read again without another change.
func TestInstances_SettingsReadAgain(t *testing.T) {
	old := readAgainAfter
	readAgainAfter = 100 * time.Millisecond
	t.Cleanup(func() { readAgainAfter = old })
	a, b := twoStores(t)
	var reads atomic.Int32
	b.watch(storeHooks{taken: func([]*PendingSubmit) {}, look: b.followSettings})
	b.onSettings(func() error {
		if reads.Add(1) == 1 {
			return errors.New("the database is away")
		}
		return nil
	})
	if err := a.SetPaused("x", true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the second try", func() bool { return reads.Load() == 2 })
	time.Sleep(5 * readAgainAfter)
	if n := reads.Load(); n != 2 {
		t.Errorf("read %d times", n)
	}
}

// A lower max_binds counts the sessions that are there, whatever their place.
func TestInstances_LowerMaxBinds(t *testing.T) {
	s := openTestStore(t)
	place := func(n int) int64 {
		t.Helper()
		lease, err := s.takePlace("client:x", true, n)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	var all []int64
	for range 4 {
		all = append(all, place(4))
	}
	if err := s.freePlaces("client:x", all[0], all[1]); err != nil {
		t.Fatal(err)
	}
	if place(2) != 0 {
		t.Error("a third session with max_binds 2")
	}
	again := place(3)
	if again == 0 {
		t.Error("no third session with max_binds 3")
	}
	// The first session had the same place. Giving that back late is not about this one.
	if err := s.freePlaces("client:x", all[0]); err != nil {
		t.Fatal(err)
	}
	if place(3) != 0 {
		t.Error("the place of another session was given back")
	}
}

// acceptFrom stores a message of a client to a number.
func acceptFrom(t *testing.T, s *MessageStore, client, msisdn string) {
	t.Helper()
	res := make(chan error, 1)
	s.Accept(&PendingSubmit{GwMsgID: newMsgID(), ConnID: client, MSISDN: msisdn}, func(err error) { res <- err })
	if err := <-res; err != nil {
		t.Fatal(err)
	}
}

// The last client that sent to a number gets its MO, whatever the instance, as
// soon as its message is accepted.
func TestInstances_LastClientOfNumber(t *testing.T) {
	a, b := twoStores(t)
	for i := range 50 {
		s, client := a, "x"
		if i%2 == 1 {
			s, client = b, "y"
		}
		acceptFrom(t, s, client, "4917")
		for _, other := range []*MessageStore{a, b} {
			if c, err := other.ClientOf("4917"); err != nil || c != client {
				t.Fatalf("%d: %q, %v instead of %q", i, c, err, client)
			}
		}
	}
	acceptFrom(t, a, restAccount, "4917") // gets no MO
	a.abandon()
	if _, err := a.ClientOf("4917"); err == nil {
		t.Error("no error without the database: the MO would go to any client")
	}
	if c, err := b.ClientOf("4917"); err != nil || c != "y" {
		t.Errorf("%q, %v after the other instance has gone", c, err)
	}
}

// Of messages to a number that are stored together the last one counts, and
// two instances that write the same numbers do not block each other.
func TestInstances_ClientsOfTheSameNumbers(t *testing.T) {
	a, b := twoStores(t)
	var wg sync.WaitGroup
	for _, s := range []*MessageStore{a, b} {
		for i := range 4000 {
			wg.Add(1)
			s.Accept(&PendingSubmit{GwMsgID: newMsgID(), ConnID: fmt.Sprint("c", i%7), MSISDN: fmt.Sprint(4917, i*31%200)}, func(err error) {
				defer wg.Done()
				if err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()

	var accepted []*change
	for i, client := range []string{"first", "second", "third"} {
		accepted = append(accepted, &change{id: newUUIDv7(time.Now().Add(time.Duration(i) * time.Millisecond)),
			p: &PendingSubmit{ConnID: client, MSISDN: "4918"}})
	}
	for range 3 {
		accepted = append(accepted[1:], accepted[0])
		var batch pgx.Batch
		a.w.queueClients(&batch, accepted)
		if got := batch.QueuedQueries[0].Arguments[1]; !reflect.DeepEqual(got, []string{"third"}) {
			t.Errorf("%v is the last client", got)
		}
	}
}

// A router without a store remembers it by itself.
func TestLastClientWithoutAStore(t *testing.T) {
	r := NewRouter(nil, newTestMetrics(), Config{}, testLogger(t))
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), testLogger(t)))
	for _, client := range []string{"x", "y"} {
		r.HandleSubmit(client, 1, submitBody("1", 1, 1, "4917", 0, 0, 0, 0, []byte("x")))
		if c, err := r.clientOf("4917"); err != nil || c != client {
			t.Errorf("%q, %v", c, err)
		}
	}
}

// A server whose router has no store counts its own sessions.
func TestMaxBindsWithoutAStore(t *testing.T) {
	s := NewServer(Config{}, nil, newTestMetrics(), testLogger(t))
	for i := range 3 {
		err := s.admit(&Connection{SystemID: "x", connConfig: &ConnectionConfig{MaxBinds: 2}})
		if want := i == 2; errors.Is(err, errTooManyBinds) != want {
			t.Errorf("bind %d: %v", i+1, err)
		}
	}
}
