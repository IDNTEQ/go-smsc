package gateway

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/internal/idnteq"
)

func newTestCDRs(t *testing.T, s Settings) (*CDRLog, *MessageStore, *SettingsStore) {
	t.Helper()
	store := openTestStore(t)
	ss, err := NewSettingsStore(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := ss.Put(s); err != nil {
		t.Fatal(err)
	}
	costs := map[string]float64{"shop": 0.05}
	l := NewCDRLog(store, ss, func(a string) float64 { return costs[a] })
	return l, store, ss
}

// The answer of the next hop makes one submit record, the receipt one delivery
// record.
func TestCDR_FromMessageLog(t *testing.T) {
	l, store, _ := newTestCDRs(t, Settings{CDRRetentionDays: 30, CDRChargeOn: CDRSubmit})
	storeDelivery(t, store, &PendingSubmit{GwMsgID: gwID("GW-1"), ConnID: "shop", SourceAddr: "SHOP", MSISDN: "4917", Sent: true, SmscMsgID: "S1", Route: "49", Pool: "net"})
	storeEnd(t, store, result{id: gwID("GW-1"), account: "shop", smscID: "S1", stat: "DELIVRD"})
	// Refused by the gateway, and failed before the next hop took it.
	_ = store.LogMessage(&MessageLogEntry{GwMsgID: gwID("refused"), ConnID: "shop", DestAddr: "4918", Status: "rejected", Reason: "number blocked"})
	_ = store.Sync()
	storeDelivery(t, store, &PendingSubmit{GwMsgID: gwID("GW-3"), ConnID: "other", MSISDN: "4919"})
	storeEnd(t, store, result{id: gwID("GW-3"), account: "other", stat: "EXPIRED"})

	recs, _, err := l.List(CDRQuery{})
	if err != nil || len(recs) != 4 {
		t.Fatalf("%d records, %v: %+v", len(recs), err, recs)
	}
	// Newest first.
	want := []struct{ msg, event, outcome, status string }{
		{gwID("GW-3"), CDRSubmit, CDRFailed, "EXPIRED"},
		{gwID("refused"), CDRSubmit, CDRRejected, ""},
		{gwID("GW-1"), CDRDelivery, CDRDelivered, "DELIVRD"},
		{gwID("GW-1"), CDRSubmit, CDRAccepted, ""},
	}
	for i, w := range want {
		r := recs[i]
		if r.MsgID != w.msg || r.Event != w.event || r.Outcome != w.outcome || r.Status != w.status {
			t.Errorf("record %d: %+v, want %+v", i, r, w)
		}
	}
	if acc := recs[3]; acc.Route != "49" || acc.Pool != "net" || acc.SmscMsgID != "S1" || acc.Cost != 0.05 || acc.Account != "shop" {
		t.Errorf("accepted record: %+v", acc)
	}
	if recs[2].Cost != 0 || recs[1].Cost != 0 || recs[1].Reason != "number blocked" {
		t.Errorf("only the accepted submit costs: %+v", recs[:3])
	}

	// Filters, summary and paging.
	if r, _, _ := l.List(CDRQuery{Account: "shop", Event: CDRSubmit}); len(r) != 2 {
		t.Errorf("shop submits: %+v", r)
	}
	page, next, _ := l.List(CDRQuery{Limit: 3})
	if len(page) != 3 || next == "" {
		t.Fatalf("page: %d next %q", len(page), next)
	}
	if rest, next2, _ := l.List(CDRQuery{Limit: 3, Before: next}); len(rest) != 1 || rest[0].MsgID != gwID("GW-1") || next2 != "" {
		t.Errorf("next page: %+v %q", rest, next2)
	}
	sum, _ := l.Summary(CDRQuery{})
	if len(sum) != 2 || sum[1].Account != "shop" || sum[1].Accepted != 1 || sum[1].Delivered != 1 || sum[1].Rejected != 1 || sum[1].Cost != 0.05 || sum[0].Failed != 1 {
		t.Errorf("summary: %+v", sum)
	}
	if r, _, _ := l.List(CDRQuery{From: time.Now().Add(time.Hour)}); len(r) != 0 {
		t.Errorf("from the future: %+v", r)
	}
}

func TestCDR_ChargeOnDeliveryAndOff(t *testing.T) {
	l, store, ss := newTestCDRs(t, Settings{CDRRetentionDays: 30, CDRChargeOn: CDRDelivery})
	storeDelivery(t, store, &PendingSubmit{GwMsgID: gwID("GW-1"), ConnID: "shop", Sent: true, SmscMsgID: "S1"})
	storeEnd(t, store, result{id: gwID("GW-1"), account: "shop", smscID: "S1", stat: "DELIVRD"})
	recs, _, _ := l.List(CDRQuery{})
	if len(recs) != 2 || recs[0].Cost != 0.05 || recs[1].Cost != 0 {
		t.Fatalf("charge on delivery: %+v", recs)
	}
	// Retention 0: no new records, and Prune removes the old ones.
	_ = ss.Put(Settings{CDRRetentionDays: 0, CDRChargeOn: CDRSubmit})
	_ = store.LogMessage(&MessageLogEntry{ConnID: "shop", Status: "rejected"})
	_ = store.Sync()
	if err := l.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if recs, _, _ := l.List(CDRQuery{}); len(recs) != 0 {
		t.Errorf("after prune: %+v", recs)
	}
}

func TestCDR_CSV(t *testing.T) {
	l, store, _ := newTestCDRs(t, DefaultSettings)
	storeDelivery(t, store, &PendingSubmit{GwMsgID: gwID("GW-1"), ConnID: "shop", SourceAddr: "=HYPERLINK(1)", MSISDN: "+4917", Sent: true, SmscMsgID: "S1"})
	_ = store.LogMessage(&MessageLogEntry{ConnID: "other", SourceAddr: "-x", DestAddr: "4918", Status: "rejected"})
	_ = store.Sync()
	var b strings.Builder
	n, err := l.WriteCSV(&b, CDRQuery{Account: "shop"})
	if err != nil || n != 1 {
		t.Fatalf("%d rows, %v", n, err)
	}
	rows, err := csv.NewReader(strings.NewReader(b.String())).ReadAll()
	if err != nil || len(rows) != 2 || strings.Join(rows[0], ",") != strings.Join(cdrColumns, ",") {
		t.Fatalf("csv: %v %q", err, b.String())
	}
	row := map[string]string{}
	for i, c := range cdrColumns {
		row[c] = rows[1][i]
	}
	if row["source"] != "'=HYPERLINK(1)" || row["dest"] != "+4917" || row["cost"] != "0.05" || row["outcome"] != "accepted" {
		t.Errorf("row: %v", row)
	}
	if csvText("-x") != "'-x" || csvText("-12") != "-12" {
		t.Error("csvText")
	}
}

func TestCDR_AdminAPIAndBillingRole(t *testing.T) {
	ts := setupTestStack(t)
	storeDelivery(t, ts.store, &PendingSubmit{GwMsgID: gwID("GW-1"), ConnID: "shop", MSISDN: "4917", Sent: true, SmscMsgID: "S1"})
	billing := bearer(tokenFor(t, ts, "bill", RoleBilling))
	viewer := bearer(tokenFor(t, ts, "vera", RoleViewer))
	admin := bearer(tokenFor(t, ts, "ada", RoleAdmin))

	cases := []struct {
		method, path, body string
		h                  map[string]string
		want               int
	}{
		{"GET", "/admin/api/cdrs", "", billing, 200},
		{"GET", "/admin/api/cdrs/summary", "", billing, 200},
		{"GET", "/admin/api/cdrs/export?from=2026-01-01", "", billing, 200},
		{"GET", "/admin/api/cdrs?from=yesterday", "", billing, 400},
		{"GET", "/admin/api/settings", "", billing, 200},
		{"GET", "/admin/api/me", "", billing, 200},
		{"GET", "/admin/api/pools", "", billing, 403},
		{"GET", "/admin/api/messages", "", billing, 403},
		{"GET", "/admin/api/live", "", billing, 403},
		{"PUT", "/admin/api/settings", `{"cdr_retention_days":10}`, billing, 403},
		{"GET", "/admin/api/cdrs", "", viewer, 200},
		{"PUT", "/admin/api/settings", `{"cdr_retention_days":10}`, viewer, 403},
		{"PUT", "/admin/api/settings", `{"cdr_charge_on":"never"}`, admin, 400},
		{"PUT", "/admin/api/settings", `{"cdr_retention_days":10,"cdr_charge_on":"delivery"}`, admin, 200},
	}
	for _, c := range cases {
		if rr := do(ts.mux, c.method, c.path, c.body, c.h); rr.Code != c.want {
			t.Errorf("%s %s: %d, want %d: %s", c.method, c.path, rr.Code, c.want, rr.Body.String())
		}
	}
	rr := do(ts.mux, "GET", "/admin/api/cdrs/export", "", billing)
	if !strings.HasPrefix(rr.Header().Get("Content-Disposition"), "attachment") || !strings.Contains(rr.Body.String(), gwID("GW-1")) {
		t.Errorf("export: %v %s", rr.Header(), rr.Body.String())
	}
	if s := ts.router.settings.Get(); s.CDRRetentionDays != 10 || s.CDRChargeOn != CDRDelivery {
		t.Errorf("settings: %+v", s)
	}
	entries, _, _ := ts.adminAPI.Audit().List(AuditQuery{Text: "cdr"})
	found := map[string]bool{}
	for _, e := range entries {
		found[e.Action] = true
	}
	if !found["cdr.export"] || !found["settings.update"] {
		t.Errorf("audit: %+v", entries)
	}

	// A local user can be given the billing role; other names are refused.
	if rr := do(ts.mux, "POST", "/admin/api/users", `{"username":"bea","password":"a-long-password","role":"billing"}`, admin); rr.Code != http.StatusCreated {
		t.Errorf("billing user: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "POST", "/admin/api/users", `{"username":"bo","password":"a-long-password","role":"boss"}`, admin); rr.Code != http.StatusBadRequest {
		t.Errorf("unknown role: %d", rr.Code)
	}
}

// The console's product role (contract version 2): billing replaces the
// console role; an unknown product role makes the identity count for nothing.
func TestCDR_ConsoleProductRole(t *testing.T) {
	ts := setupTestStack(t)
	secret := []byte("0123456789abcdef0123456789abcdef")
	ts.adminAPI.SetIdentity("smsc1", secret)
	id := func(productRole string) map[string]string {
		return map[string]string{idnteq.IdentityHeader: idnteq.SignIdentity(secret, "smsc1", "carla", RoleAdmin, productRole, time.Now())}
	}
	if rr := do(ts.mux, "GET", "/admin/api/cdrs", "", id("billing")); rr.Code != http.StatusOK {
		t.Errorf("billing CDRs: %d", rr.Code)
	}
	if rr := do(ts.mux, "GET", "/admin/api/pools", "", id("billing")); rr.Code != http.StatusForbidden {
		t.Errorf("billing pools: %d (the product role replaces admin)", rr.Code)
	}
	if rr := do(ts.mux, "GET", "/admin/api/cdrs", "", id("key_custodian")); rr.Code != http.StatusUnauthorized {
		t.Errorf("unknown product role: %d", rr.Code)
	}
	if rr := do(ts.mux, "GET", "/admin/api/pools", "", id("")); rr.Code != http.StatusOK {
		t.Errorf("no product role: %d", rr.Code)
	}
}

func TestManifest_NewPages(t *testing.T) {
	m := Manifest("smsc1", true, true)
	pages := map[string]idnteq.Page{}
	for _, p := range m.Pages {
		pages[p.Path] = p
	}
	if p := pages["/admin/cdrs"]; len(p.Roles) != 1 || p.Roles[0] != RoleBilling || p.Role != "" {
		t.Errorf("CDRs page: %+v", p)
	}
	if p := pages["/admin/config"]; p.Role != RoleAdmin {
		t.Errorf("configuration page: %+v", p)
	}
	if _, ok := pages["/admin/filters"]; !ok {
		t.Error("no filters page")
	}
}

// Two receipts for one message that arrive at the same time make one delivery
// record and one charge.
func TestCDR_ConcurrentReceiptsChargeOnce(t *testing.T) {
	l, store, _ := newTestCDRs(t, Settings{CDRRetentionDays: 30, CDRChargeOn: CDRDelivery})
	const messages, receipts = 20, 4
	var wg sync.WaitGroup
	for i := range messages {
		id, smsc := gwID(fmt.Sprint(i)), fmt.Sprint("S", i)
		storeDelivery(t, store, &PendingSubmit{GwMsgID: id, ConnID: "shop", Sent: true, SmscMsgID: smsc})
		for range receipts {
			wg.Go(func() { store.End(result{id: id, account: "shop", smscID: smsc, stat: "DELIVRD"}, nil) })
		}
	}
	wg.Wait()
	_ = store.Sync()
	recs, _, err := l.List(CDRQuery{Event: CDRDelivery, Limit: 500})
	if err != nil || len(recs) != messages {
		t.Errorf("%d delivery records for %d messages, %v", len(recs), messages, err)
	}
}

// A delivered message stays delivered: a contradicting second receipt, or the
// submit's own result that comes late, changes nothing and charges nothing.
func TestCDR_DeliveredIsFinal(t *testing.T) {
	l, store, _ := newTestCDRs(t, Settings{CDRRetentionDays: 30, CDRChargeOn: CDRDelivery})
	p := &PendingSubmit{GwMsgID: gwID("GW-1"), ConnID: "shop", Sent: true, SmscMsgID: "S1"}
	storeDelivery(t, store, p)
	for _, stat := range []string{"DELIVRD", "UNDELIV", "DELIVRD"} {
		storeEnd(t, store, result{id: p.GwMsgID, account: "shop", smscID: "S1", stat: stat})
		store.Answered(p, func() {})
	}
	e := logEntry(t, store, p.GwMsgID)
	if e.Status != "delivered" || e.DLRStatus != "DELIVRD" {
		t.Errorf("log: %+v", e)
	}
	recs, _, _ := l.List(CDRQuery{})
	if len(recs) != 2 || recs[0].Outcome != CDRDelivered || recs[1].Outcome != CDRAccepted {
		t.Errorf("records: %+v", recs)
	}
}

// The pages of the list are complete also when many records are of the same
// moment.
func TestCDR_PagesOfTheSameMoment(t *testing.T) {
	l, store, _ := newTestCDRs(t, Settings{CDRRetentionDays: 30, CDRChargeOn: CDRSubmit})
	const n = 25
	at := time.Now().Truncate(time.Microsecond)
	for i := range n {
		id := gwID(fmt.Sprint(i))
		store.w.put(&change{kind: changeLog, id: uuidOf(id), at: at, log: &MessageLogEntry{GwMsgID: id, ConnID: "shop", Status: "rejected"}})
	}
	if err := store.Sync(); err != nil {
		t.Fatal(err)
	}
	seen, before := map[string]bool{}, ""
	for range n {
		recs, next, err := l.List(CDRQuery{Limit: 4, Before: before})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			seen[r.ID] = true
		}
		if before = next; next == "" {
			break
		}
	}
	if len(seen) != n {
		t.Errorf("%d records, want %d", len(seen), n)
	}
}
