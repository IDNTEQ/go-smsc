package gateway

import (
	"context"
	"crypto/sha256"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/internal/pgtest"
)

// openTestStore opens a store in a schema of its own.
func openTestStore(t testing.TB) *MessageStore {
	t.Helper()
	return openStore(t, pgtest.URL(t), testLogger(t))
}

// openStore opens the store in the database at url: the second time for a
// gateway that starts again.
func openStore(t testing.TB, url string, logger *zap.Logger) *MessageStore {
	t.Helper()
	return openStoreAs(t, url, "test", logger)
}

func testLogger(t testing.TB) *zap.Logger { return zaptest.NewLogger(t, zaptest.Level(zap.InfoLevel)) }

// openStoreAs opens the store for the instance with a name.
func openStoreAs(t testing.TB, url, name string, logger *zap.Logger) *MessageStore {
	t.Helper()
	store, err := NewMessageStore(context.Background(), url, name, logger)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// gwID returns the message id that stands for a name in a test.
func gwID(name string) string {
	h := sha256.Sum256([]byte(name))
	var u msgUUID
	copy(u[:], h[:])
	setUUIDTime(&u, testStart)
	return idString(u)
}

var testStart = time.Now()

// storeNew stores accepted messages.
func storeNew(t testing.TB, s *MessageStore, list ...*PendingSubmit) {
	t.Helper()
	res := make(chan error, len(list))
	for _, p := range list {
		s.Accept(p, func(err error) { res <- err })
	}
	for range list {
		if err := <-res; err != nil {
			t.Fatal(err)
		}
	}
}

// storeWaiting stores messages that wait for their next attempt or for room.
func storeWaiting(t testing.TB, s *MessageStore, list ...*PendingSubmit) {
	t.Helper()
	storeNew(t, s, list...)
	for _, p := range list {
		if err := s.Wait(p); err != nil {
			t.Fatal(err)
		}
	}
}

// storeDelivery stores a message as far as p says it came: sent, accepted by
// the next hop (SmscMsgID), with a result (Final).
func storeDelivery(t testing.TB, s *MessageStore, p *PendingSubmit) {
	t.Helper()
	storeNew(t, s, p)
	if p.Sent {
		q := *p
		q.Sent = false
		if err := s.MarkSent(&q); err != nil {
			t.Fatal(err)
		}
	}
	if p.SmscMsgID != "" {
		s.Answered(p, func() {})
	}
	if p.Final != nil {
		if err := s.SetFinal(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
}

// storeEnd ends a message as its receipt does.
func storeEnd(t testing.TB, s *MessageStore, r result) {
	t.Helper()
	res := make(chan error, 1)
	s.End(r, func(err error) { res <- err })
	if err := <-res; err != nil {
		t.Fatal(err)
	}
}

// endedLog waits until n messages have their result in the log, which comes
// after the receipt, and returns them.
func endedLog(t *testing.T, s *MessageStore, n int) []*MessageLogEntry {
	t.Helper()
	var out []*MessageLogEntry
	waitUntil(t, "the results in the log", func() bool {
		log, err := s.QueryMessages(MessageFilter{Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		out = slices.DeleteFunc(log, func(e *MessageLogEntry) bool { return e.Status == "accepted" || e.Status == "forwarded" })
		return len(out) == n
	})
	return out
}

// logEntry returns the log entry of a message.
func logEntry(t testing.TB, s *MessageStore, id string) *MessageLogEntry {
	t.Helper()
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	e, err := s.GetMessage(id)
	if err != nil {
		t.Fatal(err)
	}
	if e == nil {
		t.Fatalf("no log entry %s", id)
	}
	return e
}

// activeDeliveries returns what would be taken over from this gateway and was
// sent, or still owes its client a receipt.
func (s *MessageStore) activeDeliveries() ([]*PendingSubmit, error) {
	rows, err := s.db.Query(context.Background(), "SELECT "+submitColumns+" FROM messages WHERE owner = $1 AND (state = 1 OR final IS NOT NULL OR receipt_due) ORDER BY id", s.id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanSubmit)
}

// storedDelivers returns receipts and MO that wait for an account.
func (s *MessageStore) storedDelivers(account string, limit int) ([]*storedDeliver, error) {
	rows, err := s.db.Query(context.Background(), "SELECT "+deliverColumns+" FROM to_clients WHERE account = $1 ORDER BY key LIMIT $2", account, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanDeliver)
}

// recoverAll is RecoverDeliveries for a store in which the test has put what an
// instance left behind.
func (r *Router) recoverAll() error {
	list, err := r.store.activeDeliveries()
	if err != nil {
		return err
	}
	r.store.orphans = list
	return r.RecoverDeliveries()
}
