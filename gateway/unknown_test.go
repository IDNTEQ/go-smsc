package gateway

import (
	"strings"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

// An SMSC that got a message and does not answer may have it. The client is
// told that the outcome is unknown, and no second copy is sent, also not when
// the SMSC is back.
func TestPlainPoolWithoutAnAnswer(t *testing.T) {
	for name, lose := range map[string]func(*hop){
		"no answer in time": func(*hop) {},
		"connection lost":   func(h *hop) { h.mu.Lock(); defer h.mu.Unlock(); _ = h.conn.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			h := startHop(t, true)
			g := startReceiptGateway(t, t.Context(), Config{MaxSubmitRetries: 5}, func(r *Router) {
				r.SetPoolManager(NewPoolManager(r.HandleDeliver, r.logger))
				t.Cleanup(r.StopDeliveries)
				t.Cleanup(r.poolManager.Close)
				addHop(t, r, "smsc", h, nil, smpp.PoolConfig{Connections: 1, WindowSize: 5, ReconnectDelay: 50 * time.Millisecond})
				r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "smsc"}}}})
				go r.RunSubmitRetryLoop(t.Context(), 20*time.Millisecond)
			})
			id := g.submit(t, testDest)
			waitUntil(t, "the message with the SMSC", func() bool { return h.holding() == 1 })
			lose(h)
			if d := g.collect(1, 10*time.Second)[id]; d == nil || !strings.Contains(string(d.Payload), "stat:UNKNOWN") {
				t.Fatalf("receipt %v, want UNKNOWN", d)
			}
			time.Sleep(300 * time.Millisecond)
			h.mu.Lock()
			defer h.mu.Unlock()
			if n := h.taken[testDest]; n != 1 {
				t.Errorf("the SMSC got the message %d times", n)
			}
			if log, err := g.router.store.QueryMessages(MessageFilter{}); err != nil || len(log) != 1 ||
				log[0].DLRStatus != "UNKNOWN" || log[0].Status != "failed" || log[0].Reason == "" {
				t.Errorf("message log %+v %v", log, err)
			}
		})
	}
}
