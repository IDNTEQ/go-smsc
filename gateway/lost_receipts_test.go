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
			p := &PendingSubmit{GwMsgID: gwID("GW-" + id), ConnID: "engine", MSISDN: testDest, SourceAddr: "OTA", RawBody: body,
				Sent: true, SmscMsgID: "S-" + id, ReceiptDue: true}
			storeDelivery(t, r.store, p)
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
	for id, stat := range map[string]string{gwID("GW-comes"): "DELIVRD", gwID("GW-lost"): "DELIVRD"} {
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
		storeDelivery(t, store, &PendingSubmit{GwMsgID: gwID(id), ConnID: "rest-api", MSISDN: testDest, Sent: true,
			SmscMsgID: "S-" + id, ReceiptDue: true})
	}
	r.lost.routing(gwID("on its way")) // before the recovery: the pools connect first
	if err := r.RecoverDeliveries(); err != nil {
		t.Fatal(err)
	}
	corr, _ := r.smscCorrelation.Get("S-unusable")
	if err := r.routeReceipt(&smpp.Deliver{ESMClass: 0x04, Body: []byte{1}}, time.Now(), "S-unusable", "DELIVRD", corr, false); err == nil {
		t.Fatal("the receipt was usable")
	}
	stat := func(id string) string { return logEntry(t, store, gwID(id)).DLRStatus }
	waitUntil(t, "the receipt of the gateway", func() bool { return stat("unusable") == "DELIVRD" })
	storeEnd(t, store, result{id: gwID("on its way"), smscID: "S-on its way", stat: "EXPIRED"})
	r.lost.routed(gwID("on its way"))
	r.StopDeliveries()
	if s := stat("on its way"); s != "EXPIRED" {
		t.Errorf("a second receipt %s", s)
	}
}

// After a crash the client hears what the pool had said about each message:
// delivered, failed, or nothing.
func TestReceiptsAfterACrashSayWhatIsKnown(t *testing.T) {
	at := time.Date(2026, 12, 31, 7, 5, 0, 0, time.UTC)
	refused := &finalReceipt{Stat: "UNDELIV", Err: "001", Reason: "absent subscriber"}
	g := startReceiptGateway(t, context.Background(), Config{}, func(r *Router) {
		t.Cleanup(r.StopDeliveries)
		r.lostReceiptWait = 200 * time.Millisecond
		for _, p := range []PendingSubmit{
			{GwMsgID: gwID("delivered"), SmscMsgID: "S-1", ReceiptDue: true, DeliveredAt: at},
			{GwMsgID: gwID("failed"), Final: refused},
			{GwMsgID: gwID("unanswered")},
		} {
			p.ConnID, p.MSISDN, p.SourceAddr, p.Sent = "engine", testDest, "OTA", true
			p.RawBody = smpp.EncodeSubmitSM("OTA", 5, 0, testDest, 1, 1, 0, 0, 0, 1, []byte("hi"))
			storeDelivery(t, r.store, &p)
		}
	})
	if err := g.router.RecoverDeliveries(); err != nil {
		t.Fatal(err)
	}
	got := g.collect(3, 10*time.Second)
	for id, want := range map[string]string{
		"delivered":  "dlvrd:001 submit date:0000000000 done date:2612310705 stat:DELIVRD err:000",
		"failed":     "dlvrd:000 submit date:0000000000 done date:0000000000 stat:UNDELIV err:001",
		"unanswered": "dlvrd:000 submit date:0000000000 done date:0000000000 stat:UNKNOWN err:001",
	} {
		if r := got[gwID(id)]; r == nil || !strings.Contains(string(r.Payload), want) {
			t.Errorf("%s: %+v, want %s", id, r, want)
		}
	}
	for _, e := range endedLog(t, g.router.store, 3) {
		if want := map[bool]string{true: "delivered", false: "failed"}[e.GwMsgID == gwID("delivered")]; e.Status != want {
			t.Errorf("log of %s: %s", e.GwMsgID, e.Status)
		}
	}
}

// The record of a message lasts until its receipt is with the client, and not
// for ever when a pool sends none.
func TestReceiptDueRecordEnds(t *testing.T) {
	sc := startDeliveringSMSC(t)
	sc.plans["1"] = []answer{{later: 300 * time.Millisecond}}
	sc.plans["2"] = []answer{{later: time.Hour}}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{})
	records := func() int {
		_ = g.router.store.Sync()
		a, _ := g.router.store.ActiveDeliveries()
		return len(a)
	}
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
