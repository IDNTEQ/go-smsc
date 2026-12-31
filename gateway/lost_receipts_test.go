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

// A receipt that cannot go north does not count as the client's receipt, and
// one that is on its way north when the wait ends does.
func TestLostReceiptClaims(t *testing.T) {
	store := openTestStore(t)
	r := NewRouter(store, newTestMetrics(), Config{}, store.logger)
	r.lostReceiptWait = 200 * time.Millisecond
	for _, id := range []string{"unusable", "on its way"} {
		if err := store.SetMessageStatus(&MessageStatus{GwMsgID: id, Status: "accepted"}); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordDelivery(&PendingSubmit{GwMsgID: id, ConnID: "rest-api", MSISDN: testDest, Sent: true,
			SmscMsgID: "S-" + id, ReceiptDue: true}); err != nil {
			t.Fatal(err)
		}
	}
	r.lost.routing("on its way") // before the recovery: the pools connect first
	if err := r.RecoverDeliveries(); err != nil {
		t.Fatal(err)
	}
	corr, _ := r.smscCorrelation.Get("S-unusable")
	if err := r.routeReceipt(&smpp.Deliver{ESMClass: 0x04, Body: []byte{1}}, time.Now(), "S-unusable", "DELIVRD", corr, false); err == nil {
		t.Fatal("the receipt was usable")
	}
	stat := func(id string) string { st, _ := store.GetMessageStatus(id); return st.DLRStatus }
	waitUntil(t, "an UNKNOWN receipt", func() bool { return stat("unusable") == "UNKNOWN" })
	store.EndDelivery("on its way")
	r.lost.routed("on its way")
	r.StopDeliveries()
	if s := stat("on its way"); s != "" {
		t.Errorf("a second receipt %s", s)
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
