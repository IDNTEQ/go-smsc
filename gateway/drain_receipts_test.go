package gateway

import (
	"strings"
	"testing"
	"time"
)

// A stop waits for the receipt that a protocol gateway sends right behind its
// last answer: it would not come again.
func TestDrainWaitsForTheReceiptOfTheLastMessage(t *testing.T) {
	sc := startDeliveringSMSC(t)
	sc.plans[testDest] = []answer{{wait: 100 * time.Millisecond, later: 300 * time.Millisecond}}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{})
	id := g.submit(t, testDest)
	waitUntil(t, "the message is with the pool", func() bool { return len(sc.submits(testDest)) == 1 })
	if !g.router.Drain(10*time.Second, nil) {
		t.Fatal("the drain reached its limit")
	}
	g.router.poolManager.Close()
	if d := g.collect(1, time.Second)[id]; d == nil || !strings.Contains(string(d.Payload), "stat:DELIVRD") {
		t.Fatalf("receipt %v, want DELIVRD", d)
	}
}

// A second signal ends that wait too, and a pool that sends no receipt does not
// hold up a stop for longer than receiptGrace after its answer.
func TestDrainReceiptWaitEnds(t *testing.T) {
	sc := startDeliveringSMSC(t)
	sc.plans[testDest] = []answer{{later: 5 * time.Second}}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{})
	g.submit(t, testDest)
	var c *correlation
	waitUntil(t, "the message is delivered", func() bool {
		g.router.smscCorrelation.Range(func(_ string, v *correlation) bool { c = v; return false })
		return c != nil && c.receiptDue.Load() != 0
	})
	enough := make(chan struct{})
	time.AfterFunc(100*time.Millisecond, func() { close(enough) })
	start := time.Now()
	g.router.Drain(time.Minute, enough)
	if took := time.Since(start); took < 50*time.Millisecond || took > 2*time.Second {
		t.Errorf("the second signal ended the wait after %v", took)
	}
	c.receiptDue.Store(start.Add(-receiptGrace).UnixNano())
	start = time.Now()
	g.router.Drain(time.Minute, nil)
	if took := time.Since(start); took > time.Second {
		t.Errorf("an old message held the stop up for %v", took)
	}
}
