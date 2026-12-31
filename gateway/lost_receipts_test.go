package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

// The gateway was cut off after the pool's answer to two messages and before
// their receipts. One receipt still comes and goes to the client as it is; for
// the other the gateway makes one. What comes after that is dropped.
func TestReceiptsLostInACrash(t *testing.T) {
	g := startReceiptGateway(t, context.Background(), Config{EarlyReceiptWaitMs: 50}, func(r *Router) {
		t.Cleanup(r.StopDeliveries)
		r.lostReceiptWait = time.Second
		for _, id := range []string{"comes", "lost"} {
			body := smpp.EncodeSubmitSM("OTA", 5, 0, testDest, 1, 1, 0, 0, 0, 1, []byte("hi"))
			p := &PendingSubmit{GwMsgID: "GW-" + id, ConnID: "engine", MSISDN: testDest, SourceAddr: "OTA", RawBody: body,
				Sent: true, SmscMsgID: "S-" + id, ReceiptDue: true}
			if err := r.store.RecordDelivery(p); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.RecoverDeliveries(); err != nil {
			t.Fatal(err)
		}
	})
	late := func(id string) {
		body := receipt(testDest, "OTA", id, "DELIVRD", nil)
		if err := g.router.HandleDeliver(&smpp.Deliver{SourceAddr: testDest, DestAddr: "OTA", ESMClass: 0x04, Body: body,
			Payload: []byte("id:" + id + " sub:001 dlvrd:001 submit date:2612080900 done date:2612080900 stat:DELIVRD err:000 text:")}); err != nil {
			t.Fatal(err)
		}
	}
	late("S-comes")
	got := g.collect(2, 5*time.Second)
	for id, stat := range map[string]string{"GW-comes": "DELIVRD", "GW-lost": "UNKNOWN"} {
		if got[id] == nil || !strings.Contains(string(got[id].Payload), "stat:"+stat) {
			t.Errorf("%s: %v, want %s", id, got[id], stat)
		}
	}
	late("S-lost")
	if more := g.collect(1, 500*time.Millisecond); len(more) != 0 {
		t.Errorf("a second receipt: %v", more)
	}
	waitUntil(t, "no delivery records left", func() bool { a, _ := g.router.store.ActiveDeliveries(); return len(a) == 0 })
	if n := g.router.store.PendingSubmitRetryCount(); n != 0 {
		t.Errorf("%d queued to be sent again", n)
	}
}

// The record of a message lasts until its receipt is with the client, and not
// for ever when a pool sends none.
func TestReceiptDueRecordEnds(t *testing.T) {
	sc := startDeliveringSMSC(t)
	sc.plans["1"] = []answer{{later: 300 * time.Millisecond}}
	sc.plans["2"] = []answer{{later: time.Hour}}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{})
	records := func() int { a, _ := g.router.store.ActiveDeliveries(); return len(a) }
	g.submit(t, "1")
	waitUntil(t, "the answer", func() bool { return g.router.totalForwarded.Load() == 1 })
	if n := records(); n != 1 {
		t.Fatalf("%d records before the receipt", n)
	}
	g.collect(1, 5*time.Second)
	waitUntil(t, "the record ends with the receipt", func() bool { return records() == 0 })

	g.submit(t, "2")
	waitUntil(t, "the answer", func() bool { return g.router.totalForwarded.Load() == 2 })
	g.router.stopAwaitingReceipts()
	if n := records(); n != 1 {
		t.Fatalf("%d records, the receipt can still come", n)
	}
	g.router.smscCorrelation.Range(func(_ string, c *correlation) bool {
		c.receiptDue.Store(time.Now().Add(-receiptPatience - time.Second).UnixNano())
		return true
	})
	g.router.stopAwaitingReceipts()
	if n := records(); n != 0 {
		t.Fatalf("%d records after a minute", n)
	}
	g.router.smscCorrelation.Delete("D-2") // the cleanup waits for every correlation
}
