package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/idnteq/go-smsc/smpp"
)

func newTestFilters(t *testing.T) (*Filters, *MessageStore) {
	t.Helper()
	store := openTestStore(t)
	f, err := NewFilters(store)
	if err != nil {
		t.Fatal(err)
	}
	return f, store
}

func text(s string) func() (string, bool) { return func() (string, bool) { return s, true } }

func TestFilters_Numbers(t *testing.T) {
	f, store := newTestFilters(t)
	added, err := f.AddNumbers([]string{"+49 170 1234567", "491701234567", "4930111"}, "complaint", "otto")
	if err != nil || len(added) != 2 {
		t.Fatalf("added %v, %v", added, err)
	}
	if _, err := f.AddNumbers([]string{"12ab"}, "", ""); err == nil {
		t.Error("a word was taken as a number")
	}
	if hit := f.Check("acct", "SHOP", "+491701234567", nil); hit == nil || hit.Filter != FilterNumber || hit.SMPPStatus() != smpp.StatusInvDstAdr {
		t.Errorf("blocked number passed: %+v", hit)
	}
	if hit := f.Check("acct", "SHOP", "491701234568", nil); hit != nil {
		t.Errorf("other number refused: %+v", hit)
	}

	// The list survives a restart and pages.
	again, err := NewFilters(store)
	if err != nil || again.NumberCount() != 2 || !again.Blocked("4930111") {
		t.Fatalf("reloaded: %d numbers, %v", again.NumberCount(), err)
	}
	page, next, _ := again.ListNumbers(NumberQuery{Limit: 1})
	if len(page) != 1 || page[0].Number != "491701234567" || page[0].Note != "complaint" || page[0].AddedBy != "otto" || next == "" {
		t.Fatalf("first page %+v next %q", page, next)
	}
	page, next, _ = again.ListNumbers(NumberQuery{Limit: 1, After: next})
	if len(page) != 1 || page[0].Number != "4930111" || next != "" {
		t.Fatalf("second page %+v next %q", page, next)
	}
	if page, _, _ := again.ListNumbers(NumberQuery{Contains: "301"}); len(page) != 1 {
		t.Errorf("search: %+v", page)
	}

	if removed, _ := f.RemoveNumbers([]string{"4930111", "999"}); len(removed) != 1 || f.Blocked("4930111") {
		t.Errorf("removed %v", removed)
	}
}

func TestFilters_SenderRules(t *testing.T) {
	f, _ := newTestFilters(t)
	if err := f.PutRule("senders", "", FilterRule{Pattern: "Bank", Except: []string{"bank-otp"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.PutRule("senders", "", FilterRule{Pattern: "+4480*"}); err != nil {
		t.Fatal(err)
	}
	if err := f.PutRule("senders", "", FilterRule{Pattern: "BANK"}); err == nil {
		t.Error("a second rule for the same sender ID was taken")
	}
	if err := f.PutRule("senders", "", FilterRule{Pattern: "*"}); err == nil {
		t.Error("a rule for every sender was taken")
	}
	cases := []struct {
		account, source string
		blocked         bool
	}{
		{"shop", "BANK", true},
		{"shop", "bank", true},
		{"bank-otp", "BANK", false},
		{"shop", "BANKS", false},
		{"shop", "448012345", true},
		{"shop", "+448012345", true},
		{"shop", "4479", false},
	}
	for _, c := range cases {
		hit := f.Check(c.account, c.source, "491701234567", nil)
		if (hit != nil) != c.blocked {
			t.Errorf("%s from %s: %+v", c.source, c.account, hit)
		}
	}
	// Renaming a rule moves it.
	if err := f.PutRule("senders", "bank", FilterRule{Pattern: "BANKX"}); err != nil {
		t.Fatal(err)
	}
	if f.Rule("senders", "bank") != nil || f.Rule("senders", "bankx") == nil {
		t.Error("renamed rule not moved")
	}
	if err := f.DeleteRule("senders", "BANKX"); err != nil || f.Rule("senders", "bankx") != nil {
		t.Errorf("delete: %v", err)
	}
}

func TestFilters_KeywordRules(t *testing.T) {
	f, _ := newTestFilters(t)
	_ = f.PutRule("keywords", "", FilterRule{Pattern: "Free  Money"})
	_ = f.PutRule("keywords", "", FilterRule{Pattern: "casino", Match: MatchContains, Except: []string{"ads"}})
	if err := f.PutRule("keywords", "", FilterRule{Pattern: "x", Match: "regex"}); err == nil {
		t.Error("unknown match taken")
	}
	cases := []struct {
		account, text string
		blocked       bool
	}{
		{"a", "Get FREE money now", true},
		{"a", "free\nmoney", true},
		{"a", "freemoney", false},
		{"a", "free moneyback", false},
		{"a", "Ünd free money!", true},
		{"a", "the onlinecasinos", true},
		{"ads", "casino night", false},
		{"a", "hello", false},
	}
	for _, c := range cases {
		hit := f.Check(c.account, "SHOP", "491701234567", text(c.text))
		if (hit != nil) != c.blocked {
			t.Errorf("%q from %s: %+v", c.text, c.account, hit)
		}
	}
	// No text to check (binary): it passes.
	if hit := f.Check("a", "SHOP", "4917", func() (string, bool) { return "", false }); hit != nil {
		t.Errorf("binary refused: %+v", hit)
	}
}

func TestSubmitText(t *testing.T) {
	gsm := BuildSubmitSMBody("SHOP", "491701234567", []byte("free money"))
	if s, ok := SubmitText(gsm); !ok || s != "free money" {
		t.Errorf("GSM: %q %v", s, ok)
	}
	ucs2, _ := smpp.EncodeUCS2("Grüße Casino")
	body := withCoding(BuildSubmitSMBody("SHOP", "4917", ucs2), 0x08)
	if s, ok := SubmitText(body); !ok || s != "Grüße Casino" {
		t.Errorf("UCS2: %q %v", s, ok)
	}
	// A user data header is skipped.
	udh := append([]byte{0x05, 0x00, 0x03, 0x01, 0x02, 0x01}, []byte("casino")...)
	body = withESM(BuildSubmitSMBody("SHOP", "4917", udh), 0x40)
	if s, ok := SubmitText(body); !ok || s != "casino" {
		t.Errorf("UDH: %q %v", s, ok)
	}
	// 8-bit data (SIM OTA) has no text.
	body = withCoding(BuildSubmitSMBody("SHOP", "4917", []byte{0x02, 0x70, 0x00}), 0xF6)
	if _, ok := SubmitText(body); ok {
		t.Error("8-bit data read as text")
	}
}

// withCoding sets data_coding of a body made by BuildSubmitSMBody.
func withCoding(body []byte, dcs byte) []byte {
	s, _ := parseSubmitSM(body)
	off := submitFieldOffset(body, s) + 7
	body[off] = dcs
	return body
}

// withESM sets esm_class of a body made by BuildSubmitSMBody.
func withESM(body []byte, esm byte) []byte {
	s, _ := parseSubmitSM(body)
	body[submitFieldOffset(body, s)] = esm
	return body
}

// submitFieldOffset is the offset of esm_class: after service_type, the
// source and the destination.
func submitFieldOffset(body []byte, s *submitSM) int {
	return 1 + 2 + len(s.SourceAddr) + 1 + 2 + len(s.DestAddr) + 1
}

func TestFilters_AdminAPI(t *testing.T) {
	ts := setupTestStack(t)
	viewer := bearer(tokenFor(t, ts, "vera", RoleViewer))
	operator := bearer(tokenFor(t, ts, "otto", RoleOperator))
	admin := bearer(tokenFor(t, ts, "ada", RoleAdmin))

	if rr := do(ts.mux, "POST", "/admin/api/filters/numbers", `{"numbers":["4917"]}`, viewer); rr.Code != http.StatusForbidden {
		t.Errorf("viewer added a number: %d", rr.Code)
	}
	rr := do(ts.mux, "POST", "/admin/api/filters/numbers", `{"numbers":["+4917","4918","4917"],"note":"spam"}`, operator)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"added":2`) {
		t.Fatalf("operator add: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "GET", "/admin/api/filters/numbers", "", viewer); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"total":2`) {
		t.Errorf("list: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "POST", "/admin/api/filters/senders", `{"pattern":"BANK"}`, operator); rr.Code != http.StatusForbidden {
		t.Errorf("operator made a sender rule: %d", rr.Code)
	}
	if rr := do(ts.mux, "POST", "/admin/api/filters/senders", `{"pattern":"BANK","except":["bank"]}`, admin); rr.Code != http.StatusCreated {
		t.Fatalf("sender rule: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "PUT", "/admin/api/filters/senders/bank", `{"pattern":"BANK","except":["bank","bank2"]}`, admin); rr.Code != http.StatusOK {
		t.Fatalf("edit sender rule: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "POST", "/admin/api/filters/keywords", `{"pattern":"casino","match":"contains"}`, admin); rr.Code != http.StatusCreated {
		t.Fatalf("keyword rule: %d %s", rr.Code, rr.Body.String())
	}
	rr = do(ts.mux, "POST", "/admin/api/filters/check", `{"account":"shop","from":"SHOP","to":"4919","text":"Casinos"}`, viewer)
	if !strings.Contains(rr.Body.String(), `"filter":"keyword"`) {
		t.Errorf("check: %s", rr.Body.String())
	}
	if rr := do(ts.mux, "DELETE", "/admin/api/filters/numbers/4918", "", operator); rr.Code != http.StatusNoContent {
		t.Errorf("remove: %d", rr.Code)
	}
	if rr := do(ts.mux, "DELETE", "/admin/api/filters/keywords/casino", "", admin); rr.Code != http.StatusNoContent {
		t.Errorf("delete rule: %d", rr.Code)
	}

	// Every change is in the audit log.
	entries, _, _ := ts.adminAPI.Audit().List(AuditQuery{})
	var actions []string
	for _, e := range entries {
		actions = append(actions, e.Action)
	}
	for _, want := range []string{"filter.number.add", "filter.number.remove", "filter.sender.create", "filter.sender.update", "filter.keyword.create", "filter.keyword.delete"} {
		if !strings.Contains(strings.Join(actions, " "), want) {
			t.Errorf("no %s in %v", want, actions)
		}
	}
}

// A REST submit to a blocked number is refused, logged with the reason and
// counted as a rejected submit in the CDRs.
func TestFilters_RESTSubmit(t *testing.T) {
	ts := setupTestStack(t)
	key, _, _ := ts.keyStore.CreateKey("test", 0)
	if _, err := ts.router.Filters().AddNumbers([]string{"4917"}, "", "t"); err != nil {
		t.Fatal(err)
	}
	rr := do(ts.mux, "POST", "/api/v1/sms", `{"to":"+4917","from":"SHOP","body":"hi"}`, bearer(key))
	if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "number blocked") {
		t.Fatalf("submit: %d %s", rr.Code, rr.Body.String())
	}
	var resp SMSSubmitResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	_ = ts.store.Sync()
	log, _ := ts.store.QueryMessages(MessageFilter{Status: "rejected"})
	if len(log) != 1 || log[0].Reason != "number blocked" || log[0].ConnID != restAccount {
		t.Fatalf("log: %+v", log)
	}
	recs, _, _ := ts.router.cdrs.List(CDRQuery{})
	if len(recs) != 1 || recs[0].Outcome != CDRRejected || recs[0].Event != CDRSubmit || recs[0].MsgID != resp.ID {
		t.Fatalf("CDRs: %+v", recs)
	}
}
