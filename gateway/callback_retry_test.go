package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

// callbackTarget is an HTTP target that fails until up is set.
type callbackTarget struct {
	*httptest.Server
	mu   sync.Mutex
	up   bool
	got  []map[string]any
	hits int
	wait time.Duration // before each answer
}

func startCallbackTarget(t *testing.T) *callbackTarget {
	c := &callbackTarget{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.hits++
		time.Sleep(c.wait)
		if !c.up {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		c.got = append(c.got, m)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *callbackTarget) set(up bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.up = up
}

// makeDue moves every waiting MO callback to now.
func makeDue(t *testing.T, store *MessageStore, age time.Duration) (n int) {
	t.Helper()
	all := map[string]pendingMOCallback{}
	if err := store.ScanPrefix("mo-callback:", func(key string, data []byte) error {
		var mo pendingMOCallback
		if err := json.Unmarshal(data, &mo); err != nil {
			return err
		}
		all[key] = mo
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for key, mo := range all {
		mo.NextAttempt = time.Now().Add(-time.Second)
		mo.Payload.Timestamp = mo.Payload.Timestamp.Add(-age)
		if err := store.SetJSON(key, &mo); err != nil {
			t.Fatal(err)
		}
	}
	return len(all)
}

// An MO whose HTTP target fails is not reported as delivered. It waits in the
// store and reaches the target later, once and in order.
func TestMOCallback_FailureIsNotDelivery(t *testing.T) {
	r, store := newTestRouter(t)
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), r.logger))
	target := startCallbackTarget(t)
	r.SetMORoutes([]*MORoute{{DestPattern: "1234", Target: MOTarget{Type: "http", CallbackURL: target.URL}}})
	mo := func(text string) (bool, error) {
		return r.RouteMO(&smpp.Deliver{SourceAddr: "491700000001", DestAddr: "1234", Payload: []byte(text)})
	}
	for _, text := range []string{"one", "two"} {
		if delivered, err := mo(text); delivered || err != nil {
			t.Fatalf("target down: delivered %v, %v; want stored", delivered, err)
		}
	}
	if n := makeDue(t, store, 0); n != 2 {
		t.Fatalf("%d MO waiting, want 2", n)
	}
	r.drainMOCallbacks(time.Hour) // still down: one attempt, not one per MO
	if target.hits != 3 {
		t.Errorf("%d requests, want 3", target.hits)
	}
	r.drainMOCallbacks(time.Hour) // not due
	if target.hits != 3 {
		t.Errorf("sent again before it was due")
	}
	target.set(true)
	if n := makeDue(t, store, 0); n != 2 {
		t.Fatalf("%d MO waiting, want 2", n)
	}
	r.drainMOCallbacks(time.Hour)
	if len(target.got) != 2 || target.got[0]["body"] != "one" || target.got[1]["body"] != "two" || target.got[0]["from"] != "491700000001" {
		t.Errorf("target got %v", target.got)
	}
	if n := makeDue(t, store, 0); n != 0 {
		t.Errorf("%d MO still waiting", n)
	}
	if delivered, err := mo("three"); !delivered || err != nil {
		t.Errorf("target up: delivered %v, %v", delivered, err)
	}

	// Too old: given up after a last attempt.
	target.set(false)
	_, _ = mo("four")
	makeDue(t, store, 2*time.Hour)
	r.drainMOCallbacks(time.Hour)
	if n := makeDue(t, store, 0); n != 0 {
		t.Errorf("an old MO still waits")
	}
}

// A receipt callback that is sent again says what the first one said; one
// stored by an earlier version takes the result from the message status.
func TestDLRCallback_RetryKeepsTheStatus(t *testing.T) {
	r, store := newTestRouter(t)
	target := startCallbackTarget(t)
	for _, id := range []string{"GW-new", "GW-old"} {
		if err := store.SetJSON("callback:"+id, &CallbackRecord{GwMsgID: id, CallbackURL: target.URL, Reference: "ref"}); err != nil {
			t.Fatal(err)
		}
	}
	r.deliverDLRCallback("GW-new", "UNDELIV", "491700000001", "SHOP", false)
	if err := store.SetMessageStatus(&MessageStatus{GwMsgID: "GW-old", To: "491700000002", From: "SHOP", Status: "failed", DLRStatus: "EXPIRED"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"GW-new", "GW-old"} {
		if err := store.SetJSON("callback-retry:1:"+id, &CallbackRecord{GwMsgID: id, NextAttempt: time.Now().Add(-time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	target.set(true)
	r.drainCallbackRetries()
	want := map[string][2]string{"GW-new": {"UNDELIV", "491700000001"}, "GW-old": {"EXPIRED", "491700000002"}}
	if len(target.got) != 2 {
		t.Fatalf("target got %v", target.got)
	}
	for _, m := range target.got {
		if w := want[m["id"].(string)]; m["status"] != w[0] || m["to"] != w[1] || m["from"] != "SHOP" || m["reference"] != "ref" {
			t.Errorf("callback %v, want %v", m, w)
		}
	}
}

// A target with a long queue gets a bounded part of a round; the rest stays
// due.
func TestMOCallback_RoundIsBounded(t *testing.T) {
	r, store := newTestRouter(t)
	slow := startCallbackTarget(t)
	slow.up, slow.wait = true, moCallbackRound/5
	for i := range 20 {
		if err := store.SetJSON(fmt.Sprintf("mo-callback:%020d-1", i), &pendingMOCallback{URL: slow.URL,
			Payload: MOCallbackPayload{Event: "mo", Timestamp: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	r.drainMOCallbacks(time.Hour)
	if d := time.Since(start); d > 2*moCallbackRound {
		t.Errorf("the round took %v", d)
	}
	if left := makeDue(t, store, 0); left+len(slow.got) != 20 || left == 0 || len(slow.got) == 0 {
		t.Errorf("%d sent, %d left, want 20 in all", len(slow.got), left)
	}
}
