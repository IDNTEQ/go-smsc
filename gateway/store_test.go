package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
	"github.com/jackc/pgx/v5"
)

// shortClaims makes claims end soon, for one test.
func shortClaims(t *testing.T) {
	old, oldEvery := claimTime, claimEvery
	claimTime, claimEvery = time.Second, 200*time.Millisecond
	t.Cleanup(func() { claimTime, claimEvery = old, oldEvery })
}

func countRows(t *testing.T, s *MessageStore, from string) (n int) {
	t.Helper()
	if err := s.db.QueryRow(t.Context(), "SELECT count(*) FROM "+from).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// What a gateway had when it crashed is the next one's: what was not sent
// waits, what may have been sent is left for RecoverDeliveries.
func TestStore_TakesOverAfterACrash(t *testing.T) {
	shortClaims(t)
	url := pgtest.URL(t)
	first := openStore(t, url, zap.NewNop())
	storeNew(t, first, &PendingSubmit{GwMsgID: gwID("new"), ConnID: "a", MSISDN: "1", RawBody: []byte("x")})
	storeDelivery(t, first, &PendingSubmit{GwMsgID: gwID("sent"), ConnID: "a", MSISDN: "1", Sent: true})
	storeDelivery(t, first, &PendingSubmit{GwMsgID: gwID("forwarded"), ConnID: "a", MSISDN: "1", Sent: true, SmscMsgID: "S1"})

	// Another one does not get them while the first is alive.
	second, err := NewMessageStore(t.Context(), url, "other", zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.Close() })
	if list, err := second.activeDeliveries(); err != nil || len(list) != 0 {
		t.Errorf("taken from one that runs: %+v %v", list, err)
	}

	first.abandon()
	start := time.Now()
	waitUntil(t, "the takeover", second.Alone)
	if took := time.Since(start); took > 2*claimTime+2*time.Second {
		t.Errorf("took over after %s", took)
	}
	waitUntil(t, "all numbers", func() bool { return len(*second.numbers.Load()) == numberGroups })
	due, err := second.DrainSubmitRetries(0)
	if err != nil || len(due) != 1 || due[0].GwMsgID != gwID("new") || string(due[0].RawBody) != "x" {
		t.Errorf("waiting: %+v %v", due, err)
	}
	active, err := second.activeDeliveries()
	if err != nil || len(active) != 1 || active[0].GwMsgID != gwID("sent") {
		t.Errorf("may have been sent: %+v %v", active, err)
	}
	if r, err := second.FindSubmit("S1"); err != nil || r == nil || r.GwMsgID != gwID("forwarded") {
		t.Errorf("the message of a receipt: %+v %v", r, err)
	}
}

// A gateway that was taken over, for example because it was frozen for a
// while, sends none of its messages any more, and hears of it.
func TestStore_FencedAfterATakeover(t *testing.T) {
	shortClaims(t)
	url := pgtest.URL(t)
	first := openStore(t, url, zap.NewNop())
	p := &PendingSubmit{GwMsgID: gwID("m"), ConnID: "a", MSISDN: "1"}
	storeNew(t, first, p)
	second := openStore(t, url, zap.NewNop()) // the same name: takes over at once
	if err := first.MarkSent(p); !errors.Is(err, errNotOurs) {
		t.Errorf("the first may send it: %v", err)
	}
	select {
	case <-first.Lost():
	case <-time.After(5 * time.Second):
		t.Error("the first does not hear of it")
	}
	if due, err := second.DrainSubmitRetries(0); err != nil || len(due) != 1 {
		t.Fatalf("the second: %v %v", due, err)
	}
	if err := second.MarkSent(p); err != nil {
		t.Errorf("the second may not send it: %v", err)
	}
	// What the first still wants to write does not touch it.
	first.Answered(&PendingSubmit{GwMsgID: p.GwMsgID, SmscMsgID: "S1"}, func() {})
	if err := first.Wait(p); err != nil {
		t.Error(err)
	}
	_ = first.Close()
	if n := countRows(t, second, "messages WHERE state = 1 AND NOT waits"); n != 1 {
		t.Error("the first changed a message of the second")
	}
}

// Until a gateway notices that it was taken over, it gets no new messages:
// nobody would look after them.
func TestStore_TakesNothingAfterATakeover(t *testing.T) {
	old := claimEvery
	claimEvery = time.Hour // it does not notice by itself
	t.Cleanup(func() { claimEvery = old })
	url := pgtest.URL(t)
	first := openStore(t, url, zap.NewNop())
	waits := &PendingSubmit{GwMsgID: gwID("waits"), ConnID: "a", MSISDN: "1"}
	storeWaiting(t, first, waits)
	if err := first.Sync(); err != nil {
		t.Fatal(err)
	}
	// A transaction of the first that hangs does not stop the takeover.
	tx, err := first.db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock_shared($1, $2)", int32(guardedOwners), first.id); err != nil {
		t.Fatal(err)
	}
	second := openStore(t, url, zap.NewNop())
	_ = tx.Rollback(t.Context())

	if list, err := first.take("", 0); !errors.Is(err, ErrClaimLost) || len(list) != 0 {
		t.Errorf("the first took %d messages: %v", len(list), err)
	}
	res := make(chan error, 1)
	first.Accept(&PendingSubmit{GwMsgID: gwID("late"), ConnID: "a", MSISDN: "1"}, func(err error) { res <- err })
	if err := <-res; err == nil {
		t.Error("the first accepted a message")
	}
	select {
	case <-first.Lost():
	default:
		t.Error("the first does not know that it was taken over")
	}
	if n := countRows(t, second, "messages"); n != 1 {
		t.Errorf("%d messages, want 1", n)
	}
	if list, err := second.take("", 0); err != nil || len(list) != 1 {
		t.Errorf("the second got %v, %v", list, err)
	}
}

// The answers to a receipt and to its repetition can come together.
func TestStore_ReceiptDroppedTwice(t *testing.T) {
	s := openTestStore(t)
	for i := range 2 {
		if err := s.EnqueueRetry(fmt.Sprint(i), &PendingDeliver{TargetConnID: "a", MSISDN: "1", PDUBody: []byte{byte(i)}}, false); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.storedDelivers("a", 10)
	if err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := s.DropDeliver(list[0]); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := s.PendingRetryCount(); n != 1 {
		t.Errorf("%d receipts wait, want 1", n)
	}
}

// While the database is away, new messages are refused at once. The results of
// others are kept and stored when it is back.
func TestStore_DatabaseAway(t *testing.T) {
	proxy := pgtest.NewProxy(t, pgtest.URL(t))
	s := openStore(t, proxy.URL, zap.NewNop())
	ended, sent, late := &PendingSubmit{GwMsgID: gwID("ended"), ConnID: "a", MSISDN: "1"}, &PendingSubmit{GwMsgID: gwID("sent"), ConnID: "a", MSISDN: "1"}, gwID("late")
	storeNew(t, s, ended, sent)

	proxy.Cut()
	refused := func() error {
		res := make(chan error, 1)
		s.Accept(&PendingSubmit{GwMsgID: newMsgID(), ConnID: "a", MSISDN: "1"}, func(err error) { res <- err })
		select {
		case err := <-res:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("no answer about a new message")
			return nil
		}
	}
	for range 5 {
		if err := refused(); !errors.Is(err, errDown) {
			t.Fatalf("accepted without a database: %v", err)
		}
	}
	if since, err := s.Down(); since.IsZero() || err == nil {
		t.Error("the store says that the database is there")
	}
	s.End(result{id: ended.GwMsgID, account: "a", stat: "DELIVRD"}, nil)
	marked := make(chan error, 1)
	go func() { marked <- s.MarkSent(sent) }()
	select {
	case err := <-marked:
		t.Fatalf("a message may be sent without a database: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	proxy.Restore()
	if err := <-marked; err != nil {
		t.Error(err)
	}
	if e := logEntry(t, s, ended.GwMsgID); e.Status != "delivered" {
		t.Errorf("the result is lost: %+v", e)
	}
	storeNew(t, s, &PendingSubmit{GwMsgID: late, ConnID: "a", MSISDN: "1"})
	if n := countRows(t, s, "messages"); n != 2 {
		t.Errorf("%d messages, want 2: refused ones are stored", n)
	}
	if since, _ := s.Down(); !since.IsZero() {
		t.Error("still down")
	}
}

// The connection breaks between the commit and its answer. A new message was
// refused then, so it must not be sent; another change is not made twice.
func TestStore_AnswerOfACommitLost(t *testing.T) {
	proxy := pgtest.NewProxy(t, pgtest.URL(t))
	s := openStore(t, proxy.URL, zap.NewNop())
	settings, err := NewSettingsStore(s)
	if err != nil {
		t.Fatal(err)
	}
	cdrs := NewCDRLog(s, settings, func(string) float64 { return 0 })
	p := &PendingSubmit{GwMsgID: gwID("m"), ConnID: "a", MSISDN: "1"}
	storeNew(t, s, p)

	proxy.Mute()
	res := make(chan error, 1)
	s.Accept(&PendingSubmit{GwMsgID: gwID("doubtful"), ConnID: "a", MSISDN: "1"}, func(err error) { res <- err })
	s.End(result{id: p.GwMsgID, account: "a", stat: "UNDELIV"}, nil)
	_ = s.LogMessage(&MessageLogEntry{ConnID: "a", Status: "rejected"})
	time.Sleep(200 * time.Millisecond) // committed by now
	proxy.Cut()
	if err := <-res; !errors.Is(err, errDown) {
		t.Fatalf("accepted: %v", err)
	}
	proxy.Restore()
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, "messages"); n != 0 {
		t.Errorf("%d messages left: one was refused, the other has ended", n)
	}
	if n := countRows(t, s, "message_log"); n != 2 {
		t.Errorf("%d log entries, want 2", n)
	}
	if list, _, err := cdrs.List(CDRQuery{}); err != nil || len(list) != 2 {
		t.Errorf("%d CDRs, want 2, %v", len(list), err)
	}
}

// The same while waiting messages are taken: the next attempt gets them.
func TestStore_AnswerOfATakeLost(t *testing.T) {
	proxy := pgtest.NewProxy(t, pgtest.URL(t))
	s := openStore(t, proxy.URL, zap.NewNop())
	p, warm := &PendingSubmit{GwMsgID: gwID("m"), ConnID: "a", MSISDN: "1"}, &PendingSubmit{GwMsgID: gwID("warm"), ConnID: "a", MSISDN: "1"}
	storeWaiting(t, s, warm) // the statement is prepared with it
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	if list, err := s.take("", 0); err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
	storeWaiting(t, s, p)
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	direct, err := pgx.Connect(t.Context(), proxy.Direct)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = direct.Close(context.Background()) })
	go func() { // the answer of the SELECT comes, that of the UPDATE does not
		for taken := false; !taken; {
			_ = direct.QueryRow(t.Context(), "SELECT NOT waits FROM messages WHERE id = $1", uuidOf(p.GwMsgID)).Scan(&taken)
		}
		proxy.Cut()
		time.Sleep(50 * time.Millisecond)
		proxy.Restore()
	}()
	id := uuidOf(p.GwMsgID)
	proxy.MuteAfter(string(id[:]))
	list, err := s.take("", 0)
	if err != nil || len(list) != 1 || list[0].GwMsgID != p.GwMsgID {
		t.Fatalf("%v, %v", list, err)
	}
	if n := s.PendingSubmitRetryCount(); n != 0 {
		t.Errorf("%d wait", n)
	}
	if err := s.MarkSent(list[0]); err != nil {
		t.Error(err)
	}
}

// A change that the database refuses does not hold up the others.
func TestStore_OneBadChange(t *testing.T) {
	s := openTestStore(t)
	first := &PendingSubmit{GwMsgID: gwID("twice"), ConnID: "a", MSISDN: "1"}
	storeNew(t, s, first)
	const n = 200
	res := make(chan error, n+1)
	for i := range n {
		if i == n/2 {
			s.Accept(first, func(err error) {
				if err == nil {
					err = errors.New("the same id twice")
				} else {
					err = nil
				}
				res <- err
			})
		}
		s.Accept(&PendingSubmit{GwMsgID: gwID(fmt.Sprint(i)), ConnID: "a\x00\xff", MSISDN: "1"}, func(err error) { res <- err })
	}
	for range n + 1 {
		if err := <-res; err != nil {
			t.Error(err)
		}
	}
	if got := countRows(t, s, "messages"); got != n+1 {
		t.Errorf("%d messages, want %d", got, n+1)
	}
}

// Old log entries go with their partition, and so do messages whose receipt
// never came. What waits stays.
func TestStore_Cleanup(t *testing.T) {
	s := openTestStore(t)
	const ttl = 24 * time.Hour
	old := time.Now().Add(-3 * ttl)
	id := func(name string, at time.Time) string {
		u := uuidOf(gwID(name))
		setUUIDTime(&u, at)
		return idString(u)
	}
	from := old.Truncate(6 * time.Hour)
	to := from.Add(6 * time.Hour)
	if _, err := s.db.Exec(t.Context(), fmt.Sprintf("CREATE TABLE message_log_%d_%d PARTITION OF message_log FOR VALUES FROM ('%s') TO ('%s')",
		from.Unix(), to.Unix(), from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))); err != nil {
		t.Fatal(err)
	}
	storeDelivery(t, s, &PendingSubmit{GwMsgID: id("no receipt", old), ConnID: "a", MSISDN: "1", Sent: true, SmscMsgID: "S1", DeliveredAt: old})
	storeWaiting(t, s, &PendingSubmit{GwMsgID: id("waits", old), ConnID: "a", MSISDN: "1", NextAttempt: time.Now().Add(time.Hour)})
	storeDelivery(t, s, &PendingSubmit{GwMsgID: newMsgID(), ConnID: "a", MSISDN: "1", Sent: true, SmscMsgID: "S2"})
	s.w.put(&change{kind: changeLog, id: uuidOf(id("old", old)), at: old, log: &MessageLogEntry{Status: "rejected"}})
	_ = s.LogMessage(&MessageLogEntry{Status: "rejected"})
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second time there is nothing to do
		if _, err := s.Cleanup(t.Context(), ttl); err != nil {
			t.Fatal(err)
		}
	}
	if n := countRows(t, s, "messages"); n != 2 {
		t.Errorf("%d messages, want 2", n)
	}
	if n := countRows(t, s, "message_log"); n != 1 {
		t.Errorf("%d log entries, want 1", n)
	}
	var parts int
	if err := s.db.QueryRow(t.Context(), "SELECT count(*) FROM pg_inherits WHERE inhparent = 'message_log'::regclass").Scan(&parts); err != nil || parts < 12 {
		t.Errorf("%d partitions ahead, %v", parts, err)
	}
}

func TestStore_RefusesAnUnsafeServer(t *testing.T) {
	url := pgtest.URL(t) + "&synchronous_commit=off"
	if s, err := NewMessageStore(context.Background(), url, "test", zap.NewNop()); err == nil {
		_ = s.Close()
		t.Error("synchronous_commit=off is accepted")
	}
	if _, err := NewMessageStore(context.Background(), "postgres://u:hunter2@[", "test", zap.NewNop()); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a broken URL: %v", err)
	}
}

// The database goes away again and again while messages are accepted and sent.
// Every accepted message is sent once and none that was refused.
func TestDatabaseOutagesUnderLoad(t *testing.T) {
	proxy := pgtest.NewProxy(t, pgtest.URL(t))
	store := openStore(t, proxy.URL, zap.NewNop())
	south := &countingSubmitter{sent: map[uint32][]time.Time{}}
	r := NewRouter(store, newTestMetrics(), Config{ForwardQueueSize: 50, MaxSubmitRetries: 3, SubmitRetryInterval: 50 * time.Millisecond}, zap.NewNop())
	routeAllTo(t, r, south)
	r.StartForwardWorkers(4)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { cancel(); r.StopDeliveries() })
	go r.RunSubmitRetryLoop(ctx, 10*time.Millisecond)

	outages := make(chan struct{})
	go func() {
		defer close(outages)
		for i := range 6 {
			time.Sleep(150 * time.Millisecond)
			if i%2 == 1 {
				proxy.Mute()
				time.Sleep(20 * time.Millisecond)
			}
			proxy.Cut()
			time.Sleep(150 * time.Millisecond)
			proxy.Restore()
		}
	}()
	accepted := map[uint32]bool{}
	var mu sync.Mutex
	var clients sync.WaitGroup
	for c := range 20 {
		clients.Go(func() {
			for n := uint32(c); ; n += 20 {
				select {
				case <-outages:
					return
				default:
				}
				p := testMessage(int(n))
				if err := r.acceptNow(p); err != nil {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				mu.Lock()
				accepted[n] = true
				mu.Unlock()
				r.enqueueForward(forwardTask{msg: p})
			}
		})
	}
	clients.Wait()
	waitUntil(t, "nothing left to send", func() bool { return len(activeIDs(t, store)) == 0 })
	south.mu.Lock()
	defer south.mu.Unlock()
	for n := range accepted {
		if c := len(south.sent[n]); c != 1 {
			t.Errorf("message %d was sent %d times", n, c)
		}
	}
	if len(south.sent) != len(accepted) {
		t.Errorf("%d messages sent, %d accepted", len(south.sent), len(accepted))
	}
	t.Logf("%d messages", len(accepted))
}

// A receipt for an older message, known only to the store, comes while another
// one to the same handset is on its way: it is held first and then found.
func TestReceipt_OfAnOlderMessageWhileAnotherIsSent(t *testing.T) {
	store := openTestStore(t)
	r := NewRouter(store, newTestMetrics(), Config{EarlyReceiptWaitMs: 300}, zap.NewNop())
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), r.logger))
	old := &PendingSubmit{GwMsgID: gwID("old"), ConnID: "a", MSISDN: "+27831234567", Sent: true, SmscMsgID: "OLD-1"}
	storeDelivery(t, store, old)
	r.early.mu.Lock()
	r.early.inflight[old.MSISDN] = 1
	r.early.mu.Unlock()
	text := "id:OLD-1 sub:001 dlvrd:001 submit date:2701010000 done date:2701010000 stat:DELIVRD err:000 text:"
	body := receipt(old.MSISDN, "OTA", "OLD-1", "DELIVRD", nil)
	if err := r.HandleDeliver(&smpp.Deliver{SourceAddr: old.MSISDN, DestAddr: "OTA", ESMClass: 0x04, Payload: []byte(text), Body: body}); err != nil {
		t.Fatal(err)
	}
	if _, held := r.early.byID["OLD-1"]; !held {
		t.Error("not held")
	}
	if e := endedLog(t, store, 1)[0]; e.GwMsgID != old.GwMsgID || e.Status != "delivered" {
		t.Errorf("%+v", e)
	}
}
