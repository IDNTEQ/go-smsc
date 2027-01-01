package gateway

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
)

// Stored receipts follow as fast as their client takes them, each once. A
// client that is away and one that does not answer do not hold up the others,
// and one receipt that is always refused does not hold up the next ones.
func TestStoredReceiptsPerClient(t *testing.T) {
	logger := zaptest.NewLogger(t)
	store := openTestStore(t)
	port := freePort(t)
	cfg := Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", port), RetryDrainLimit: 50}
	srv := NewServer(cfg, testAccounts(t, store, "good:pw", "stuck:pw", "away:pw"), newTestMetrics(), logger)
	r := NewRouter(store, newTestMetrics(), cfg, logger)
	srv.SetRouter(r)
	r.SetServer(srv)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)

	const messages = 600
	put := func(to, payload string) {
		body := BuildDeliverSMBody("1", "2", 0x04, []byte(payload))
		if err := store.EnqueueRetry(to+payload, &PendingDeliver{TargetConnID: to, PDUBody: body, ESMClass: 0x04, EnqueuedAt: time.Now()}, false); err != nil {
			t.Fatal(err)
		}
	}
	for i := range messages { // the oldest ones are not for the good client
		put("away", fmt.Sprint(i))
		put("stuck", fmt.Sprint(i))
	}
	put("good", "poison")
	for i := range messages {
		put("good", fmt.Sprint(i))
	}

	release := make(chan struct{})
	var good atomic.Int32
	client := func(id string, h smpp.DeliverHandler) {
		c := smpp.NewClientWithWorkers(smpp.Config{Host: "127.0.0.1", Port: port, SystemID: id, Password: "pw"}, h, 100, 1000, logger)
		if err := c.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
	}
	client("stuck", func(*smpp.Deliver) error { <-release; return nil })
	client("good", func(d *smpp.Deliver) error {
		if string(d.Payload) == "poison" {
			return fmt.Errorf("refused")
		}
		good.Add(1)
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(r.StopDeliveries)
	t.Cleanup(func() { close(release) })
	t.Cleanup(cancel)
	start := time.Now()
	go r.RunRetryLoop(ctx, 100*time.Millisecond, time.Hour)
	waitUntil(t, "the good client's receipts", func() bool { return good.Load() >= messages })
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("%d receipts took %s", messages, d)
	}
	time.Sleep(300 * time.Millisecond)
	if n := good.Load(); n != messages {
		t.Errorf("the client got %d receipts, want %d once each", n, messages)
	}
	for _, q := range store.AccountQueues() {
		want := map[string]int{"good": 1, "away": messages, "stuck": messages}[q.Account]
		if q.Receipts != want {
			t.Errorf("%s: %d receipts waiting, want %d", q.Account, q.Receipts, want)
		}
	}

	// Those older than the limit go.
	r.redeliverStored(0)
	if n := store.PendingRetryCount(); n != 0 {
		t.Errorf("%d expired receipts left", n)
	}
}

// A stored MO waits for its client during the reconnect grace and then goes to
// another one; a receipt never does.
func TestStoredMOAfterTheGrace(t *testing.T) {
	srv := NewServer(Config{}, nil, newTestMetrics(), zaptest.NewLogger(t))
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{ReconnectGraceSec: 60}, srv.logger)
	r.SetServer(srv)
	other := NewConnection("other", nil, srv.logger)
	other.SystemID, other.connConfig = "other", &ConnectionConfig{}
	_ = srv.admit(other)
	other.bound.Store(true)
	// "gone" has only a transmitter left.
	tx := NewConnection("gone", nil, srv.logger)
	tx.SystemID, tx.connConfig, tx.BindMode = "gone", &ConnectionConfig{}, smpp.BindTransmitter
	_ = srv.admit(tx)
	tx.bound.Store(true)

	srv.disconnects["gone"] = time.Now()
	if r.mayGoToAny("gone") {
		t.Error("an MO goes to another client within the grace")
	}
	srv.disconnects["gone"] = time.Now().Add(-time.Hour)
	if !r.mayGoToAny("gone") || srv.RoundRobinConnID() != "other" {
		t.Error("an MO does not go to the other client after the grace")
	}
	for id, esm := range map[string]byte{"mo": 0, "receipt": 0x04} {
		if err := r.store.EnqueueRetry(id, &PendingDeliver{TargetConnID: "gone", ESMClass: esm, EnqueuedAt: time.Now()}, false); err != nil {
			t.Fatal(err)
		}
	}
	batch := r.claimStored("other", []string{"gone"})
	if len(batch) != 1 || smpp.IsDLR(batch[0].ESMClass) {
		t.Errorf("for the other client: %+v, want the MO only", batch)
	}
	if again := r.claimStored("other", []string{"gone"}); len(again) != 0 {
		t.Errorf("claimed twice: %+v", again)
	}
}

// An entry that expires while its client answers is counted out once.
func TestDropDeliverTwice(t *testing.T) {
	store := openTestStore(t)
	for _, id := range []string{"a", "b"} {
		if err := store.EnqueueRetry(id, &PendingDeliver{TargetConnID: "engine", EnqueuedAt: time.Now()}, false); err != nil {
			t.Fatal(err)
		}
	}
	list, err := store.storedDelivers("engine", 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("%d entries, %v", len(list), err)
	}
	for range 2 {
		if err := store.DropDeliver(list[0]); err != nil {
			t.Fatal(err)
		}
	}
	if n := store.PendingRetryCount(); n != 1 {
		t.Errorf("%d entries counted, want 1", n)
	}
}

// An MO that waits for one client's answer does not go to another client in a
// later pass.
func TestStoredMOGoesToOneClient(t *testing.T) {
	logger := zaptest.NewLogger(t)
	store := openTestStore(t)
	port := freePort(t)
	cfg := Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", port)}
	srv := NewServer(cfg, testAccounts(t, store, "a:pw", "b:pw", "c:pw", "d:pw"), newTestMetrics(), logger)
	r := NewRouter(store, newTestMetrics(), cfg, logger)
	srv.SetRouter(r)
	r.SetServer(srv)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	release := make(chan struct{})
	var got atomic.Int32
	for _, id := range []string{"a", "b", "c", "d"} {
		c := smpp.NewClient(smpp.Config{Host: "127.0.0.1", Port: port, SystemID: id, Password: "pw"},
			func(*smpp.Deliver) error { got.Add(1); <-release; return nil }, logger)
		if err := c.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
	}
	if err := store.EnqueueRetry("mo", &PendingDeliver{PDUBody: BuildDeliverSMBody("1", "2", 0, []byte("x")), EnqueuedAt: time.Now()}, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.StopDeliveries)
	for range 40 {
		r.redeliverStored(time.Hour)
	}
	waitUntil(t, "the MO at a client", func() bool { return got.Load() > 0 })
	time.Sleep(200 * time.Millisecond)
	close(release)
	waitUntil(t, "the store empty", func() bool { return store.PendingRetryCount() == 0 })
	if n := got.Load(); n != 1 {
		t.Errorf("%d clients got the MO, want 1", n)
	}
}
