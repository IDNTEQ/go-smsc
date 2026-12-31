package gateway

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
)

// callbackTarget is an HTTP target that answers with status after wait.
type callbackTarget struct {
	*httptest.Server
	mu        sync.Mutex
	status    int
	wait      time.Duration
	got       []map[string]any // what it took
	hits      int
	now, most int // requests at the same time
}

func startCallbackTarget(t *testing.T, status int) *callbackTarget {
	c := &callbackTarget{status: status}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		c.mu.Lock()
		c.hits++
		c.now++
		c.most = max(c.most, c.now)
		status, wait := c.status, c.wait
		c.mu.Unlock()
		select {
		case <-time.After(wait):
		case <-r.Context().Done():
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.now--
		if status == http.StatusOK && r.Context().Err() == nil {
			c.got = append(c.got, m)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *callbackTarget) set(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = status
}

func (c *callbackTarget) counts() (hits, got int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, len(c.got)
}

func webhookRouter(t *testing.T, store *MessageStore) *Router {
	r := NewRouter(store, newTestMetrics(), Config{ForwardQueueSize: 10, CallbackAllow: []string{"127.0.0.1"}}, zaptest.NewLogger(t))
	r.webhooks.pause = 50 * time.Millisecond
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), r.logger))
	t.Cleanup(r.StopDeliveries)
	return r
}

// receiptFor registers a callback for a message and gives it its receipt.
func receiptFor(t *testing.T, r *Router, id, url, status string) {
	t.Helper()
	if err := r.store.LogMessage(&MessageLogEntry{GwMsgID: id, Status: "delivered"}); err != nil {
		t.Fatal(err)
	}
	if err := r.store.replace(nil, "callback:"+id, &CallbackRecord{GwMsgID: id, CallbackURL: url, Reference: "ref"}); err != nil {
		t.Fatal(err)
	}
	if err := r.deliverDLRCallback(id, status, "491700000001", "SHOP"); err != nil {
		t.Fatal(err)
	}
}

func callbackEntry(store *MessageStore, id string) MessageLogEntry {
	list, _ := store.QueryMessages(MessageFilter{Limit: 10000})
	for _, e := range list {
		if e.GwMsgID == id {
			return *e
		}
	}
	return MessageLogEntry{}
}

func callbackState(store *MessageStore, id string) string { return callbackEntry(store, id).Callback }

// queued returns what waits in the store.
func queued(t *testing.T, store *MessageStore) map[string]queuedCallback {
	t.Helper()
	out := map[string]queuedCallback{}
	if err := store.ScanPrefix(webhookPrefix, func(key string, data []byte) error {
		var c queuedCallback
		if err := json.Unmarshal(data, &c); err != nil {
			return err
		}
		out[key] = c
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// makeDue starts another router on the store, after it changed what waits: due
// now, and older by age.
func makeDue(t *testing.T, r *Router, age time.Duration) *Router {
	t.Helper()
	r.StopDeliveries()
	for key, c := range queued(t, r.store) {
		c.Queued = c.Queued.Add(-age)
		if err := r.store.replace([]string{key}, r.webhooks.newKey(targetOf(c.URL), time.Now()), &c); err != nil {
			t.Fatal(err)
		}
	}
	next := webhookRouter(t, r.store)
	next.webhooks.resume()
	return next
}

// A receipt callback that fails has four attempts on its schedule, over
// restarts, always with the same content. The message log says how it is.
func TestReceiptCallbackSchedule(t *testing.T) {
	store := openTestStore(t)
	r := webhookRouter(t, store)
	target := startCallbackTarget(t, http.StatusServiceUnavailable)
	receiptFor(t, r, "GW-1", target.URL+"/dlr?token=secret", "UNDELIV")
	for i, wait := range []time.Duration{5 * time.Second, 30 * time.Second, 3 * time.Minute} {
		waitUntil(t, "the attempt", func() bool {
			return strings.Contains(callbackEntry(store, "GW-1").CallbackReason, fmt.Sprintf("attempts: %d", i+1))
		})
		if s := callbackState(store, "GW-1"); s != callbackWaiting {
			t.Errorf("state %q after attempt %d", s, i+1)
		}
		waitUntil(t, "the next attempt in the store", func() bool {
			for key, c := range queued(t, store) {
				var due int64
				_, _ = fmt.Sscanf(key[strings.Index(key[len(webhookPrefix):], ":")+len(webhookPrefix)+1:], "%d", &due)
				if left := time.Until(time.Unix(0, due)); c.Attempts == i+1 && left > wait-2*time.Second && left <= wait {
					return true
				}
			}
			return false
		})
		r = makeDue(t, r, 0)
	}
	waitUntil(t, "the end", func() bool { return callbackState(store, "GW-1") == callbackFailed })
	e := callbackEntry(store, "GW-1")
	if !strings.Contains(e.CallbackReason, "503") || strings.Contains(e.CallbackReason, "secret") || e.Status != "delivered" {
		t.Errorf("log entry %+v", e)
	}
	waitUntil(t, "the queue empty", func() bool { return len(queued(t, store)) == 0 })
	if hits, _ := target.counts(); hits != 4 {
		t.Errorf("%d attempts, want 4", hits)
	}

	target.set(http.StatusOK)
	receiptFor(t, r, "GW-2", target.URL, "UNDELIV")
	waitUntil(t, "the callback", func() bool { return callbackState(store, "GW-2") == callbackDelivered })
	target.mu.Lock()
	defer target.mu.Unlock()
	if m := target.got[0]; m["id"] != "GW-2" || m["status"] != "UNDELIV" || m["to"] != "491700000001" || m["from"] != "SHOP" || m["reference"] != "ref" {
		t.Errorf("callback %v", m)
	}
}

// An MO whose HTTP target fails is not reported as delivered. It reaches the
// target later, once, or is given up when it is too old.
func TestMOCallbackFailureIsNotDelivery(t *testing.T) {
	store := openTestStore(t)
	r := webhookRouter(t, store)
	target := startCallbackTarget(t, http.StatusServiceUnavailable)
	mo := func(text string) (bool, error) {
		r.SetMORoutes([]*MORoute{{DestPattern: "1234", Target: MOTarget{Type: "http", CallbackURL: target.URL}}})
		return r.RouteMO(&smpp.Deliver{SourceAddr: "491700000001", DestAddr: "1234", Payload: []byte(text)})
	}
	if delivered, err := mo("one"); delivered || err != nil {
		t.Fatalf("target down: delivered %v, %v; want stored", delivered, err)
	}
	target.set(http.StatusOK)
	r = makeDue(t, r, 0)
	waitUntil(t, "the MO", func() bool { _, got := target.counts(); return got == 1 })
	if delivered, err := mo("two"); !delivered || err != nil {
		t.Errorf("target up: delivered %v, %v", delivered, err)
	}
	if hits, got := target.counts(); hits != 3 || got != 2 || target.got[0]["body"] != "one" || target.got[0]["from"] != "491700000001" {
		t.Errorf("%d requests, target got %v", hits, target.got)
	}
	target.set(http.StatusServiceUnavailable)
	_, _ = mo("three")
	r = makeDue(t, r, 2*time.Hour)
	waitUntil(t, "the old MO given up", func() bool { return len(queued(t, store)) == 0 })
	if hits, _ := target.counts(); hits != 5 {
		t.Errorf("%d requests, want 5", hits)
	}
}

// A target that hangs gets few requests at the same time, and one at a time
// after a while. Another one is not affected, and memory holds no more than a
// part of the queue. When it answers again it gets everything.
func TestHangingTargetIsAlone(t *testing.T) {
	store := openTestStore(t)
	r := webhookRouter(t, store)
	r.webhooks.client.Timeout = 300 * time.Millisecond
	hangs, good := startCallbackTarget(t, http.StatusOK), startCallbackTarget(t, http.StatusOK)
	hangs.wait = time.Hour
	const n = 1000
	start := time.Now()
	for i := range n {
		receiptFor(t, r, fmt.Sprint("H", i), fmt.Sprintf("%s/%d", hangs.URL, i), "DELIVRD")
	}
	for i := range n {
		receiptFor(t, r, fmt.Sprint("G", i), good.URL, "DELIVRD")
	}
	waitUntil(t, "the other target", func() bool { _, got := good.counts(); return got == n })
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
	waitUntil(t, "one request at a time", func() bool {
		r.webhooks.mu.Lock()
		defer r.webhooks.mu.Unlock()
		h := r.webhooks.targets[targetOf(hangs.URL)]
		if len(h.next) > webhookRead {
			t.Errorf("%d callbacks in memory", len(h.next))
		}
		return h.limit == 1 && len(h.flying) <= 1
	})
	good.mu.Lock()
	if good.most > webhookMax {
		t.Errorf("%d requests at the same time", good.most)
	}
	good.mu.Unlock()
	hangs.mu.Lock()
	if hangs.most > webhookFirst {
		t.Errorf("%d requests at the same time to the target that hangs", hangs.most)
	}
	hangs.wait = 0
	hangs.mu.Unlock()
	makeDue(t, r, 0)
	waitUntil(t, "everything at the target", func() bool { _, got := hangs.counts(); return got == n })
	waitUntil(t, "the queue empty", func() bool { return len(queued(t, store)) == 0 })
}

// A target that refuses single callbacks (4xx) works: the others go on.
func TestRefusedCallbackIsNotTheTarget(t *testing.T) {
	r := webhookRouter(t, openTestStore(t))
	target := startCallbackTarget(t, http.StatusBadRequest)
	for i := range 50 {
		receiptFor(t, r, fmt.Sprint("GW", i), target.URL, "DELIVRD")
	}
	waitUntil(t, "an attempt for each", func() bool { hits, _ := target.counts(); return hits == 50 })
	r.webhooks.mu.Lock()
	defer r.webhooks.mu.Unlock()
	if l := r.webhooks.targets[targetOf(target.URL)].limit; l != webhookFirst {
		t.Errorf("limit %d", l)
	}
}

// What is too old for a target that is down goes without an attempt for each,
// and the message log says so.
func TestFailingTargetExpires(t *testing.T) {
	store := openTestStore(t)
	r := webhookRouter(t, store)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String()
	_ = ln.Close()
	for i := range 200 {
		receiptFor(t, r, fmt.Sprint("GW", i), url, "DELIVRD")
	}
	makeDue(t, r, 2*time.Hour)
	waitUntil(t, "the queue empty", func() bool { return len(queued(t, store)) == 0 })
	list, err := store.QueryMessages(MessageFilter{Limit: 1000})
	if err != nil || len(list) != 200 {
		t.Fatalf("%d entries, %v", len(list), err)
	}
	for _, e := range list {
		if e.Callback != callbackFailed || e.CallbackReason == "" {
			t.Errorf("%+v", e)
		}
	}
}

// A stop does not wait for a target that hangs, and nothing is lost.
func TestStopWithHangingTarget(t *testing.T) {
	store := openTestStore(t)
	r := webhookRouter(t, store)
	target := startCallbackTarget(t, http.StatusOK)
	target.wait = time.Hour
	for i := range 20 {
		receiptFor(t, r, fmt.Sprint("GW", i), target.URL, "DELIVRD")
	}
	start := time.Now()
	r.StopDeliveries()
	if took := time.Since(start); took > receiptGrace+time.Second {
		t.Errorf("the stop took %s", took)
	}
	receiptFor(t, r, "GW-late", target.URL, "DELIVRD")
	for _, c := range queued(t, store) {
		if c.Attempts != 0 {
			t.Errorf("a cut off request counts as an attempt: %+v", c)
		}
	}
	if n := len(queued(t, store)); n != 21 {
		t.Errorf("%d callbacks stored, want 21", n)
	}
}

// Busy targets that use all requests there may be leave room for a new one.
func TestNewTargetNextToBusyOnes(t *testing.T) {
	r := webhookRouter(t, openTestStore(t))
	r.webhooks.total = 4
	busy, other := startCallbackTarget(t, http.StatusOK), startCallbackTarget(t, http.StatusOK)
	busy.wait = 10 * time.Millisecond
	for i := range 1000 {
		receiptFor(t, r, fmt.Sprint("B", i), busy.URL, "DELIVRD")
	}
	receiptFor(t, r, "GW", other.URL, "DELIVRD")
	waitUntil(t, "the callback", func() bool { _, got := other.counts(); return got == 1 })
	if _, got := busy.counts(); got > 900 {
		t.Errorf("only after %d of the busy target", got)
	}
}

// Callbacks that earlier versions were sending again go on. A receipt says what
// the message status says.
func TestCallbacksOfEarlierVersions(t *testing.T) {
	store := openTestStore(t)
	target := startCallbackTarget(t, http.StatusOK)
	old := map[string]any{"gw_msg_id": "GW-old", "callback_url": target.URL, "reference": "ref", "retries": 1, "next_attempt": time.Now().Add(time.Hour)}
	for _, key := range []string{"callback:GW-old", "callback-retry:1:GW-old"} {
		if err := store.SetJSON(key, old); err != nil {
			t.Fatal(err)
		}
	}
	// One with the content of its first attempt and no result in the status yet.
	if err := store.SetJSON("callback-retry:2:GW-new", map[string]any{"gw_msg_id": "GW-new", "callback_url": target.URL,
		"payload": DLRCallbackPayload{Event: "dlr", ID: "GW-new", Status: "UNDELIV"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMessageStatus(&MessageStatus{GwMsgID: "GW-old", To: "491700000002", From: "SHOP", Status: "failed", DLRStatus: "EXPIRED"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetJSON("mo-callback:1-1", map[string]any{"url": target.URL, "payload": MOCallbackPayload{Event: "mo", Body: "hello"}}); err != nil {
		t.Fatal(err)
	}
	webhookRouter(t, store).webhooks.resume()
	waitUntil(t, "the callbacks", func() bool { _, got := target.counts(); return got == 3 })
	target.mu.Lock()
	defer target.mu.Unlock()
	got := map[any]map[string]any{}
	for _, m := range target.got {
		got[m["id"]] = m // an MO has none
	}
	if got[nil]["body"] != "hello" {
		t.Errorf("MO %v", got[nil])
	}
	if got["GW-new"]["status"] != "UNDELIV" {
		t.Errorf("callback %v", got["GW-new"])
	}
	if m := got["GW-old"]; m["status"] != "EXPIRED" || m["to"] != "491700000002" || m["reference"] != "ref" {
		t.Errorf("callback %v", m)
	}
}
