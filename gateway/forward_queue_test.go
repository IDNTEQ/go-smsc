package gateway

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
	"github.com/jackc/pgx/v5"
)

// countingSubmitter accepts messages after a short time and counts the copies.
// The first failures copies of each message are refused with "system error".
type countingSubmitter struct {
	mu       sync.Mutex
	failures int
	sent     map[uint32][]time.Time
}

func (s *countingSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	time.Sleep(time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := binary.BigEndian.Uint32(body)
	s.sent[n] = append(s.sent[n], time.Now())
	if len(s.sent[n]) <= s.failures {
		return &smpp.SubmitResponse{Error: &smpp.StatusError{Command: "submit_sm", Status: smpp.StatusSysErr}}, nil
	}
	return &smpp.SubmitResponse{MessageID: fmt.Sprint("smsc-", n)}, nil
}
func (s *countingSubmitter) ActiveConnections() int { return 1 }
func (s *countingSubmitter) IsHealthy() bool        { return true }
func (s *countingSubmitter) Close() error           { return nil }

func (s *countingSubmitter) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.sent {
		n += len(c)
	}
	return n
}

func forwardQueueRouter(t *testing.T, south *countingSubmitter, cfg Config) *Router {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	south.sent = map[uint32][]time.Time{}
	r := NewRouter(openTestStore(t), newTestMetrics(), cfg, zaptest.NewLogger(t))
	routeAllTo(t, r, south)
	t.Cleanup(r.StopDeliveries)
	t.Cleanup(cancel)
	go r.RunSubmitRetryLoop(ctx, 20*time.Millisecond)
	return r
}

func testMessage(n int) *PendingSubmit {
	return &PendingSubmit{GwMsgID: gwID(fmt.Sprint("GW-", n)), ConnID: "engine", MSISDN: fmt.Sprint(99900000 + n),
		RawBody: binary.BigEndian.AppendUint32(nil, uint32(n)), EnqueuedAt: time.Now()}
}

// forward accepts messages and sends them on their way, in this order.
func forward(t testing.TB, r *Router, numbers ...int) {
	t.Helper()
	list := make([]*PendingSubmit, len(numbers))
	for i, n := range numbers {
		list[i] = testMessage(n)
	}
	enqueue(t, r, list...)
}

func enqueue(t testing.TB, r *Router, list ...*PendingSubmit) {
	t.Helper()
	storeNew(t, r.store, list...)
	for _, p := range list {
		r.enqueueForward(forwardTask{msg: p})
	}
}

// firstN returns 0 to n-1.
func firstN(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// What does not fit in the forward queue follows as fast as the SMSC takes it,
// once each, and does not use up its retries.
func TestForwardQueueOverflow(t *testing.T) {
	const messages = 5000
	south := &countingSubmitter{}
	r := forwardQueueRouter(t, south, Config{ForwardQueueSize: 100, MaxSubmitRetries: 1, SubmitRetryInterval: time.Hour})
	forward(t, r, firstN(messages)...)
	waitUntil(t, "overflow in the store", func() bool { return r.SubmitRetryCount() > messages-2000 })
	r.StartForwardWorkers(50)
	waitUntil(t, "all messages sent", func() bool { return south.total() >= messages && r.SubmitRetryCount() == 0 })
	time.Sleep(50 * time.Millisecond)
	if len(south.sent) != messages || south.total() != messages {
		t.Fatalf("%d messages in %d copies, want %d once each", len(south.sent), south.total(), messages)
	}
}

// A refused message waits for the retry interval.
func TestFailedSubmitWaits(t *testing.T) {
	south := &countingSubmitter{failures: 1}
	r := forwardQueueRouter(t, south, Config{MaxSubmitRetries: 3, SubmitRetryInterval: 300 * time.Millisecond})
	r.StartForwardWorkers(1)
	forward(t, r, 1)
	waitUntil(t, "second attempt", func() bool { return south.total() == 2 })
	if wait := south.sent[1][1].Sub(south.sent[1][0]); wait < 300*time.Millisecond {
		t.Fatalf("sent again after %s", wait)
	}
}

// fileSubmitter accepts messages and notes each one in a file first, so that
// another process can see what was sent.
type fileSubmitter struct {
	countingSubmitter
	f *os.File
}

func (s *fileSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	if _, err := s.f.Write(body); err != nil {
		return nil, err
	}
	return s.countingSubmitter.SubmitRaw(body)
}

const crashMessages = 3000

// TestCrashHelper is the process that TestNoMessageIsLostInACrash kills. It
// takes messages from the store and sends them until then.
func TestCrashHelper(t *testing.T) {
	dir := os.Getenv("CRASH_DIR")
	if dir == "" {
		return // an ordinary test run
	}
	f, err := os.Create(filepath.Join(dir, "sent"))
	if err != nil {
		t.Fatal(err)
	}
	store := openStore(t, os.Getenv("CRASH_DATABASE"), zap.NewNop())
	r := NewRouter(store, newTestMetrics(), Config{ForwardQueueSize: 500}, zap.NewNop())
	routeAllTo(t, r, &fileSubmitter{countingSubmitter{sent: map[uint32][]time.Time{}}, f})
	forward(t, r, firstN(crashMessages)...) // the first 500 wait in the queue, the others in the store
	r.StartForwardWorkers(5)
	r.RunSubmitRetryLoop(context.Background(), time.Millisecond)
}

func TestNoMessageIsLostInACrash(t *testing.T) {
	dir, url := t.TempDir(), pgtest.URL(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$")
	cmd.Env = append(os.Environ(), "CRASH_DIR="+dir, "CRASH_DATABASE="+url)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sentBytes := func() int64 {
		info, err := os.Stat(filepath.Join(dir, "sent"))
		if err != nil {
			return 0
		}
		return info.Size()
	}
	// By now most of the queue came from the store.
	waitUntil(t, "a part of the messages sent", func() bool { return sentBytes() >= 4*crashMessages/3 })
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	before, err := os.ReadFile(filepath.Join(dir, "sent"))
	if err != nil || len(before) >= 4*crashMessages {
		t.Fatalf("%d octets sent before the crash, %v", len(before), err)
	}

	store := openStore(t, url, zap.NewNop())
	south := restartRouter(t, store)
	copies := map[uint32]int{}
	for b := before; len(b) >= 4; b = b[4:] {
		copies[binary.BigEndian.Uint32(b)]++
	}
	waitUntil(t, "nothing left", func() bool { return len(activeIDs(t, store)) == 0 })
	south.mu.Lock()
	defer south.mu.Unlock()
	for n, at := range south.sent {
		copies[n] += len(at)
	}
	for n, c := range copies {
		if c != 1 {
			t.Errorf("message %d was sent %d times", n, c)
		}
	}
	// What has no stored result is reported as unknown, whether it was sent or
	// the crash came right before.
	unknown, sentUnknown := 0, 0
	stored, err := store.StoredDelivers("engine", false, []string{}, 10*crashMessages)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range stored {
		if strings.Contains(string(d.PDUBody), "stat:UNKNOWN") {
			unknown++
			var n uint32
			if _, err := fmt.Sscanf(d.MSISDN, "999%d", &n); err == nil && copies[n] == 1 {
				sentUnknown++
			}
		}
	}
	t.Logf("%d sent before the crash, %d unknown, %d of these were sent", len(before)/4, unknown, sentUnknown)
	if n := len(copies) + unknown - sentUnknown; n != crashMessages {
		t.Errorf("%d messages were sent or are unknown, want %d", n, crashMessages)
	}
}

// What waits in the forward queue when the gateway stops is sent after the
// next start, once.
func TestStopWithABacklog(t *testing.T) {
	const messages = 5000
	url := pgtest.URL(t)
	store := openStore(t, url, zap.NewNop())
	first := &countingSubmitter{sent: map[uint32][]time.Time{}}
	r := NewRouter(store, newTestMetrics(), Config{ForwardQueueSize: 300}, zaptest.NewLogger(t))
	routeAllTo(t, r, first)
	forward(t, r, firstN(messages)...)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.RunSubmitRetryLoop(ctx, time.Millisecond); close(done) }()
	r.StartForwardWorkers(3)
	waitUntil(t, "messages from the store sent", func() bool { return first.total() > 400 })
	cancel()
	r.StopDeliveries()
	<-done
	if first.total() == messages {
		t.Fatal("no backlog")
	}

	_ = store.Close()
	store = openStore(t, url, zap.NewNop())
	second := restartRouter(t, store)
	waitUntil(t, "the rest sent", func() bool { return first.total()+second.total() >= messages && len(activeIDs(t, store)) == 0 })
	for n := range uint32(messages) {
		if got := len(first.sent[n]) + len(second.sent[n]); got != 1 {
			t.Fatalf("message %d sent %d times", n, got)
		}
	}
}

// restartRouter starts a gateway on the store that another one left.
func restartRouter(t *testing.T, store *MessageStore) *countingSubmitter {
	t.Helper()
	south := &countingSubmitter{sent: map[uint32][]time.Time{}}
	r := NewRouter(store, newTestMetrics(), Config{ForwardQueueSize: 300}, zap.NewNop())
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zap.NewNop()))
	routeAllTo(t, r, south)
	if err := r.RecoverDeliveries(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); r.StopDeliveries() })
	r.StartForwardWorkers(20)
	go r.RunSubmitRetryLoop(ctx, time.Millisecond)
	return south
}

// activeIDs returns the messages of the store that have no result yet.
func activeIDs(t *testing.T, store *MessageStore) []string {
	t.Helper()
	if err := store.Sync(); err != nil {
		t.Fatal(err)
	}
	// One that the next hop accepted waits for its receipt only.
	rows, err := store.db.Query(t.Context(), "SELECT id FROM messages WHERE state < 2 OR final IS NOT NULL OR receipt_due")
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var u msgUUID
		err := row.Scan(&u)
		return idString(u), err
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// Messages that already wait for a forward worker, or were read from the store
// for their next attempt, when an operator pauses their account go back into
// the store and follow after the resume.
func TestPauseHoldsMessagesInTheForwardQueue(t *testing.T) {
	south := &countingSubmitter{}
	r := forwardQueueRouter(t, south, Config{ForwardQueueSize: 100, MaxSubmitRetries: 1, SubmitRetryInterval: time.Hour})
	forward(t, r, firstN(5)...)
	held := testMessage(5)
	held.NextAttempt, held.Deadline = time.Now(), time.Now().Add(time.Hour)
	if err := r.store.SetPaused("engine", true); err != nil {
		t.Fatal(err)
	}
	r.StartForwardWorkers(2)
	storeNew(t, r.store, held)
	r.retryHeld([]*PendingSubmit{held})
	waitUntil(t, "all messages back in the store", func() bool { return r.SubmitRetryCount() == 6 })
	if n := south.total(); n != 0 {
		t.Errorf("%d messages of the paused account sent", n)
	}
	if err := r.store.SetPaused("engine", false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "all messages sent after the resume", func() bool { return south.total() == 6 })
}
