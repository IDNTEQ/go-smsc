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
		if err := store.EnqueueRetry(to+payload, &PendingDeliver{TargetConnID: to, PDUBody: body, ESMClass: 0x04, EnqueuedAt: time.Now()}); err != nil {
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
