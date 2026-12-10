package gateway

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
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
	r.SetSouthboundSubmitter(south)
	t.Cleanup(r.StopDeliveries)
	t.Cleanup(cancel)
	go r.RunSubmitRetryLoop(ctx, 20*time.Millisecond)
	return r
}

func forward(r *Router, n int) {
	body := binary.BigEndian.AppendUint32(nil, uint32(n))
	r.enqueueForward(forwardTask{connID: "engine", gwMsgID: fmt.Sprint("GW-", n), destAddr: fmt.Sprint(99900000 + n), rawBody: body})
}

// What does not fit in the forward queue follows as fast as the SMSC takes it,
// once each, and does not use up its retries.
func TestForwardQueueOverflow(t *testing.T) {
	const messages = 5000
	south := &countingSubmitter{}
	r := forwardQueueRouter(t, south, Config{ForwardQueueSize: 100, MaxSubmitRetries: 1, SubmitRetryInterval: time.Hour})
	for n := range messages {
		forward(r, n)
	}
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
	forward(r, 1)
	waitUntil(t, "second attempt", func() bool { return south.total() == 2 })
	if wait := south.sent[1][1].Sub(south.sent[1][0]); wait < 300*time.Millisecond {
		t.Fatalf("sent again after %s", wait)
	}
}
