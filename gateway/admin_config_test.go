package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// configStack is a test stack with an account, a pool on a mock SMSC, routes
// and filters.
func configStack(t *testing.T) (*testStack, map[string]string, int) {
	t.Helper()
	ts := setupTestStack(t)
	h := bearer(tokenFor(t, ts, "ada", RoleAdmin))
	port := startMockSMSC(t)
	steps := []struct{ path, body string }{
		{"/admin/api/connconfigs", `{"system_id":"shop","password":"shop-secret-1","enabled":true,"cost_per_sms":0.05}`},
		{"/admin/api/pools", fmt.Sprintf(`{"name":"net","host":"127.0.0.1","port":%d,"system_id":"test","password":"pool-secret-2","connections":1,"max_tps":0}`, port)},
		{"/admin/api/routes/mt", `{"prefix":"49","pools":[{"name":"net"}]}`},
		{"/admin/api/routes/mo", `{"dest_pattern":"123","target":{"type":"smpp","conn_id":"shop"}}`},
		{"/admin/api/filters/numbers", `{"numbers":["4917"]}`},
		{"/admin/api/filters/senders", `{"pattern":"BANK"}`},
	}
	for _, s := range steps {
		if rr := do(ts.mux, "POST", s.path, s.body, h); rr.Code >= 300 {
			t.Fatalf("POST %s: %d %s", s.path, rr.Code, rr.Body.String())
		}
	}
	return ts, h, port
}

func exportConfig(t *testing.T, ts *testStack, h map[string]string) (string, *ConfigFile) {
	t.Helper()
	rr := do(ts.mux, "GET", "/admin/api/config/export", "", h)
	if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("export: %d %v", rr.Code, rr.Header())
	}
	var cf ConfigFile
	if err := json.Unmarshal(rr.Body.Bytes(), &cf); err != nil {
		t.Fatal(err)
	}
	return rr.Body.String(), &cf
}

func preview(t *testing.T, ts *testStack, h map[string]string, file any) *ConfigPlan {
	t.Helper()
	b, _ := json.Marshal(file)
	rr := do(ts.mux, "POST", "/admin/api/config/preview", string(b), h)
	if rr.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rr.Code, rr.Body.String())
	}
	var p ConfigPlan
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	return &p
}

func applyConfig(ts *testStack, h map[string]string, file any, base string) (int, string) {
	b, _ := json.Marshal(map[string]any{"config": file, "base": base})
	rr := do(ts.mux, "POST", "/admin/api/config/apply", string(b), h)
	return rr.Code, rr.Body.String()
}

func TestConfig_ExportHasNoSecretInClear(t *testing.T) {
	ts, h, _ := configStack(t)
	raw, cf := exportConfig(t, ts, h)
	for _, secret := range []string{"shop-secret-1", "pool-secret-2", "$2a$", "$2b$"} {
		if strings.Contains(raw, secret) {
			t.Errorf("export holds %q", secret)
		}
	}
	if len(cf.Accounts) != 1 || cf.Accounts[0].PasswordSealed == "" || len(cf.Pools) != 1 || cf.Pools[0].PasswordSealed == "" {
		t.Fatalf("export: %s", raw)
	}
	if len(cf.MTRoutes) != 1 || len(cf.MORoutes) != 1 || len(cf.Filters.Numbers) != 1 || len(cf.Filters.Senders) != 1 || cf.Settings == nil {
		t.Errorf("export: %s", raw)
	}
	// Viewers and operators cannot export.
	if rr := do(ts.mux, "GET", "/admin/api/config/export", "", bearer(tokenFor(t, ts, "otto", RoleOperator))); rr.Code != http.StatusForbidden {
		t.Errorf("operator export: %d", rr.Code)
	}
	// Its own export is no change.
	if p := preview(t, ts, h, cf); len(p.Changes) != 0 || len(p.Errors) != 0 || len(p.Sections) != 8 {
		t.Errorf("own export: %+v", p)
	}
}

func TestConfig_ImportPreviewAndApply(t *testing.T) {
	ts, h, port := configStack(t)
	_, cf := exportConfig(t, ts, h)

	cf.Accounts[0].MaxTPS = 50
	cf.Accounts = append(cf.Accounts, ConfigAccount{ConnectionConfig: ConnectionConfig{SystemID: "bank", Enabled: true}, Password: "bank-secret-3"})
	cf.MTRoutes = []*MTRoute{{Prefix: "*", Pools: []RoutePool{{Name: "net"}}}}
	cf.MORoutes = []*MORoute{}
	cf.Filters.Numbers = append(cf.Filters.Numbers, BlockedNumber{Number: "+4918"})
	cf.Filters.Senders = nil // not part of the import: stays
	cf.Filters.Keywords = []FilterRule{{Pattern: "casino"}}
	cf.Settings.CDRRetentionDays = 7
	cf.Pools = nil // not part of the import

	p := preview(t, ts, h, cf)
	if len(p.Errors) != 0 {
		t.Fatalf("errors: %v", p.Errors)
	}
	got := map[string]bool{}
	for _, c := range p.Changes {
		got[c.Section+" "+c.Op+" "+c.ID] = true
	}
	for _, want := range []string{"settings update settings", "accounts update shop", "accounts create bank", "mt_routes create *", "mt_routes delete 49", "mo_routes delete 123:", "numbers create 1 number", "keywords create casino"} {
		if !got[want] {
			t.Errorf("no change %q in %v", want, got)
		}
	}
	if len(p.Changes) != 8 {
		t.Errorf("changes: %+v", p.Changes)
	}

	// A change since the preview: apply refuses.
	_ = ts.router.Filters().PutRule("keywords", "", FilterRule{Pattern: "lottery"})
	if code, body := applyConfig(ts, h, cf, p.Base); code != http.StatusConflict {
		t.Fatalf("stale apply: %d %s", code, body)
	}
	p = preview(t, ts, h, cf)
	if code, body := applyConfig(ts, h, cf, p.Base); code != http.StatusOK {
		t.Fatalf("apply: %d %s", code, body)
	}

	if acc, _ := ts.adminAPI.connConfigStore.Authenticate("bank", "bank-secret-3"); acc == nil {
		t.Error("new account cannot sign in")
	}
	if acc, _ := ts.adminAPI.connConfigStore.Authenticate("shop", "shop-secret-1"); acc == nil || acc.MaxTPS != 50 {
		t.Errorf("shop: %+v", acc)
	}
	if ts.router.mtRoutes.Match("4917") == nil || ts.router.mtRoutes.Match("4917").Prefix != "*" || len(ts.router.moRoutes.ListRoutes()) != 0 {
		t.Error("routes not imported")
	}
	f := ts.router.Filters()
	if !f.Blocked("4918") || f.Rule("keywords", "casino") == nil || f.Rule("keywords", "lottery") != nil || f.Rule("senders", "bank") == nil {
		t.Error("filters not imported")
	}
	if ts.router.settings.Get().CDRRetentionDays != 7 {
		t.Error("settings not imported")
	}
	if ts.poolManager.GetConfig("net") == nil {
		t.Error("the pool went though pools were not in the file")
	}
	entries, _, _ := ts.adminAPI.Audit().List(AuditQuery{Text: "configuration"})
	if len(entries) == 0 || entries[0].Action != "config.import" || len(entries[0].Detail) != 9 { // the 8 changes and the lottery rule made after the first preview
		t.Errorf("audit: %+v", entries)
	}

	// The pools: delete one, the sealed password opens on the same key.
	_, cf = exportConfig(t, ts, h)
	cf.Pools = append(cf.Pools, ConfigPool{SouthboundPoolConfig: SouthboundPoolConfig{Name: "net2", Host: "127.0.0.1", Port: port, SystemID: "test", Connections: 1, MaxTPS: new(int)}, PasswordSealed: cf.Pools[0].PasswordSealed})
	p = preview(t, ts, h, cf)
	if len(p.Errors) == 0 || !strings.Contains(strings.Join(p.Errors, " "), "net2") {
		t.Errorf("a password sealed for another pool opened: %+v", p)
	}
	cf.Pools[1].PasswordSealed, cf.Pools[1].Password = "", "pool-secret-2"
	cf.MTRoutes = []*MTRoute{{Prefix: "*", Pools: []RoutePool{{Name: "net2"}}}}
	cf.Pools = cf.Pools[1:]
	p = preview(t, ts, h, cf)
	if len(p.Errors) != 0 || len(p.Changes) != 3 {
		t.Fatalf("pool swap: %+v", p)
	}
	if code, body := applyConfig(ts, h, cf, p.Base); code != http.StatusOK {
		t.Fatalf("apply pools: %d %s", code, body)
	}
	if ts.poolManager.GetConfig("net") != nil || ts.poolManager.GetConfig("net2") == nil {
		t.Error("pools not swapped")
	}
}

func TestConfig_ImportErrors(t *testing.T) {
	ts, h, _ := configStack(t)
	other := mustSecretBox([]byte("another-secret-key-of-32-bytes!!"))
	cases := []struct {
		name string
		file string
		want string
	}{
		{"format", `{"format":"x","version":1}`, "not a go-smsc configuration"},
		{"empty", `{"format":"go-smsc-config","version":1}`, "no section"},
		{"new account no password", `{"format":"go-smsc-config","version":1,"accounts":[{"system_id":"new"}]}`, "needs a password"},
		{"sealed with another key", `{"format":"go-smsc-config","version":1,"accounts":[{"system_id":"new","password_sealed":"` + other.Seal("$2a$10$x", accountSecretContext("new")) + `"}]}`, "another key"},
		{"route to no pool", `{"format":"go-smsc-config","version":1,"mt_routes":[{"prefix":"1","pools":[{"name":"none"}]}]}`, "no pool named none"},
		{"bad number", `{"format":"go-smsc-config","version":1,"filters":{"numbers":[{"number":"abc"}]}}`, "not a number"},
		{"bad settings", `{"format":"go-smsc-config","version":1,"settings":{"cdr_retention_days":-1,"cdr_charge_on":"submit"}}`, "cdr_retention_days"},
		{"device pool", `{"format":"go-smsc-config","version":1,"pools":[{"name":"device","host":"x","port":1}]}`, "built-in next hop"},
		{"5g pool", `{"format":"go-smsc-config","version":1,"pools":[{"name":"5g","host":"x","port":1}]}`, "built-in next hop"},
		{"map pool without response after delivery", `{"format":"go-smsc-config","version":1,"pools":[{"name":"ss7","host":"x","port":1,"path":"map"}]}`, "needs response_after_delivery"},
		{"unknown path", `{"format":"go-smsc-config","version":1,"pools":[{"name":"ss7","host":"x","port":1,"path":"sigtran"}]}`, "path must be smpp, map or diameter"},
		{"keep-alive too long", `{"format":"go-smsc-config","version":1,"pools":[{"name":"op","host":"x","port":1,"max_tps":5,"enquire_link_sec":601}]}`, "enquire_link_sec must be 5 to 600"},
		{"negative rate", `{"format":"go-smsc-config","version":1,"pools":[{"name":"op","host":"x","port":1,"max_tps":-1}]}`, "max_tps must be 0"},
	}
	for _, c := range cases {
		rr := do(ts.mux, "POST", "/admin/api/config/preview", c.file, h)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), c.want) {
			t.Errorf("%s: %d %s", c.name, rr.Code, rr.Body.String())
		}
	}
	// An existing account keeps its password when the file's is sealed with another key.
	file := `{"format":"go-smsc-config","version":1,"accounts":[{"system_id":"shop","enabled":true,"cost_per_sms":0.05,"password_sealed":"` + other.Seal("$2a$10$x", accountSecretContext("shop")) + `"}]}`
	rr := do(ts.mux, "POST", "/admin/api/config/preview", file, h)
	if !strings.Contains(rr.Body.String(), "current password stays") {
		t.Errorf("warning: %s", rr.Body.String())
	}
	// Apply with errors is refused.
	if code, _ := applyConfig(ts, h, json.RawMessage(cases[2].file), preview(t, ts, h, json.RawMessage(cases[2].file)).Base); code != http.StatusBadRequest {
		t.Errorf("apply with errors: %d", code)
	}
}

// A password changed after the preview makes the preview out of date, though
// nothing else differs: applying it would bring the old password back.
func TestConfig_PasswordChangeMakesThePreviewStale(t *testing.T) {
	ts, h, port := configStack(t)
	_, cf := exportConfig(t, ts, h)
	cf.Settings.CDRRetentionDays++
	p := preview(t, ts, h, cf)
	change := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"system_id":"test","password":"pool-secret-4","connections":1,"max_tps":0}`, port)
	if rr := do(ts.mux, "PUT", "/admin/api/pools/net", change, h); rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if code, body := applyConfig(ts, h, cf, p.Base); code != http.StatusConflict {
		t.Errorf("apply after a password change: %d %s", code, body)
	}
	if got := ts.poolManager.GetConfig("net").Password; got != "pool-secret-4" {
		t.Errorf("the old pool password is back: %q", got)
	}
}
