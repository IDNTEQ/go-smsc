package gateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/internal/idnteq"
	"github.com/idnteq/go-smsc/smpp"
)

// stubSubmitter is a pool that is always up and never sends.
type stubSubmitter struct{}

func (stubSubmitter) SubmitRaw([]byte) (*smpp.SubmitResponse, error) {
	return &smpp.SubmitResponse{}, nil
}
func (stubSubmitter) ActiveConnections() int { return 1 }
func (stubSubmitter) IsHealthy() bool        { return true }
func (stubSubmitter) Close() error           { return nil }

// tokenFor creates user with role and returns a full token.
func tokenFor(t *testing.T, ts *testStack, user, role string) string {
	t.Helper()
	if err := ts.userStore.Create(user, "a-long-password", role); err != nil {
		t.Fatal(err)
	}
	tok, err := ts.userStore.generateJWT(user, role)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func do(mux http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func TestAdminRoles_PerEndpoint(t *testing.T) {
	ts := setupTestStack(t)
	viewer := tokenFor(t, ts, "vera", RoleViewer)
	operator := tokenFor(t, ts, "otto", RoleOperator)
	admin := tokenFor(t, ts, "ada", RoleAdmin)

	cases := []struct {
		method, path, body string
		tok                string
		want               int
	}{
		{"GET", "/admin/api/pools", "", viewer, 200},
		{"GET", "/admin/api/queues", "", viewer, 200},
		{"GET", "/admin/api/audit", "", viewer, 200},
		{"GET", "/admin/api/users", "", viewer, 403},
		{"GET", "/admin/api/apikeys", "", operator, 403},
		{"GET", "/admin/api/users", "", admin, 200},
		{"POST", "/admin/api/queues/acct/pause", "", viewer, 403},
		{"POST", "/admin/api/queues/acct/pause", "", operator, 200},
		{"POST", "/admin/api/queues/acct/resume", "", operator, 200},
		{"DELETE", "/admin/api/connections/acct", "", viewer, 403},
		{"DELETE", "/admin/api/connections/acct", "", operator, 404},
		{"POST", "/admin/api/connconfigs", `{"system_id":"x","password":"p","enabled":true}`, operator, 403},
		{"POST", "/admin/api/connconfigs", `{"system_id":"x","password":"p","enabled":true}`, admin, 201},
		{"DELETE", "/admin/api/pools/none", "", operator, 403},
		{"GET", "/admin/api/stats", "", "", 401},
	}
	for _, c := range cases {
		h := map[string]string{}
		if c.tok != "" {
			h = bearer(c.tok)
		}
		if rr := do(ts.mux, c.method, c.path, c.body, h); rr.Code != c.want {
			t.Errorf("%s %s: got %d, want %d: %s", c.method, c.path, rr.Code, c.want, rr.Body.String())
		}
	}
}

func TestAdminAuth_CookieBearerAndConsole(t *testing.T) {
	ts := setupTestStack(t)
	if err := ts.userStore.Create("ana", "a-long-password", RoleOperator); err != nil {
		t.Fatal(err)
	}
	rr := do(ts.mux, "POST", "/admin/api/login", `{"username":"ana","password":"a-long-password"}`, nil)
	if rr.Code != 200 {
		t.Fatalf("login: %d %s", rr.Code, rr.Body.String())
	}
	var cookie *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == SessionCookie {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie %+v", cookie)
	}
	var login struct{ Token string }
	_ = json.Unmarshal(rr.Body.Bytes(), &login)

	me := func(h map[string]string) map[string]any {
		rr := do(ts.mux, "GET", "/admin/api/me", "", h)
		if rr.Code != 200 {
			return map[string]any{"code": rr.Code}
		}
		var m map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &m)
		return m
	}
	if m := me(map[string]string{"Cookie": SessionCookie + "=" + cookie.Value}); m["via"] != ViaLocal || m["role"] != RoleOperator || m["mode"] != "production" {
		t.Errorf("cookie: %v", m)
	}
	if m := me(bearer(login.Token)); m["via"] != ViaToken {
		t.Errorf("bearer: %v", m)
	}

	// The console's identity: ignored without a key, trusted with it.
	secret := []byte(strings.Repeat("k", 40))
	id := idnteq.SignIdentity(secret, "smsc1", "carla", RoleAdmin, "", time.Now())
	hdr := map[string]string{idnteq.IdentityHeader: id}
	if m := me(hdr); m["code"] != 401 {
		t.Errorf("identity without key: %v", m)
	}
	ts.adminAPI.SetIdentity("smsc1", secret)
	if m := me(hdr); m["via"] != ViaConsole || m["user"] != "carla" || m["role"] != RoleAdmin {
		t.Errorf("identity: %v", m)
	}
	other := idnteq.SignIdentity(secret, "smsc2", "carla", RoleAdmin, "", time.Now())
	if m := me(map[string]string{idnteq.IdentityHeader: other}); m["code"] != 401 {
		t.Errorf("identity for another instance: %v", m)
	}
	// A bad identity falls back to the session.
	hdr = map[string]string{idnteq.IdentityHeader: other, "Authorization": "Bearer " + login.Token}
	if m := me(hdr); m["via"] != ViaToken {
		t.Errorf("fallback: %v", m)
	}

	// Logout clears the cookie.
	rr = do(ts.mux, "POST", "/admin/api/logout", "", map[string]string{"Cookie": SessionCookie + "=" + cookie.Value})
	if rr.Code != 204 || !strings.Contains(rr.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Errorf("logout: %d %q", rr.Code, rr.Header().Get("Set-Cookie"))
	}
}

func TestAdminAuth_PasswordScope(t *testing.T) {
	ts := setupTestStack(t)
	if err := ts.userStore.CreateUser("new", "first-password", RoleAdmin, true); err != nil {
		t.Fatal(err)
	}
	rr := do(ts.mux, "POST", "/admin/api/login", `{"username":"new","password":"first-password"}`, nil)
	var login struct {
		Token      string `json:"token"`
		MustChange bool   `json:"must_change"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &login)
	if !login.MustChange {
		t.Fatal("must_change not reported")
	}
	if rr := do(ts.mux, "GET", "/admin/api/stats", "", bearer(login.Token)); rr.Code != 403 {
		t.Errorf("stats with a password-scope token: %d", rr.Code)
	}
	if rr := do(ts.mux, "GET", "/admin/api/me", "", bearer(login.Token)); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"must_change":true`) {
		t.Errorf("me: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "PUT", "/admin/api/users/other/password", `{"new_password":"0123456789ab"}`, bearer(login.Token)); rr.Code != 403 {
		t.Errorf("another user's password: %d", rr.Code)
	}
	rr = do(ts.mux, "PUT", "/admin/api/users/new/password", `{"old_password":"first-password","new_password":"second-password"}`, bearer(login.Token))
	if rr.Code != 200 {
		t.Fatalf("change: %d %s", rr.Code, rr.Body.String())
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &login)
	if rr := do(ts.mux, "GET", "/admin/api/stats", "", bearer(login.Token)); rr.Code != 200 {
		t.Errorf("stats after the change: %d", rr.Code)
	}
}

// An admin asks for a new password while the user is signed in: the user's
// session can do nothing else from then on.
func TestAdminAuth_MustChangeAppliesToSessions(t *testing.T) {
	ts := setupTestStack(t)
	h := bearer(tokenFor(t, ts, "olga", RoleOperator))
	if rr := do(ts.mux, "GET", "/admin/api/stats", "", h); rr.Code != 200 {
		t.Fatalf("stats: %d", rr.Code)
	}
	if rr := do(ts.mux, "PUT", "/admin/api/users/olga", `{"must_change":true}`, bearer(tokenFor(t, ts, "ada", RoleAdmin))); rr.Code != 200 {
		t.Fatalf("must_change: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "GET", "/admin/api/stats", "", h); rr.Code != 403 {
		t.Errorf("stats with a password to change: %d", rr.Code)
	}
	if rr := do(ts.mux, "GET", "/admin/api/me", "", h); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"must_change":true`) {
		t.Errorf("me: %d %s", rr.Code, rr.Body.String())
	}
}

// The device gateway has as many connections as handsets, in the pool list and
// the live snapshot: the admin UI shows it as idle only without any.
func TestDeviceGatewayConnections(t *testing.T) {
	ts := setupTestStack(t)
	if err := ts.poolManager.AddSubmitter(DevicePoolName, &countingSubmitter{}); err != nil { // one active connection
		t.Fatal(err)
	}
	h := bearer(tokenFor(t, ts, "ada", RoleAdmin))
	var pools []PoolListEntry
	_ = json.Unmarshal(do(ts.mux, "GET", "/admin/api/pools", "", h).Body.Bytes(), &pools)
	if len(pools) != 1 || pools[0].Connections != 1 || pools[0].ActiveConnections != 1 {
		t.Errorf("pools: %+v", pools)
	}
	if s := ts.adminAPI.live.build(); len(s.Elements) != 1 || s.Elements[0].Kind != "device" || s.Elements[0].Connections != 1 {
		t.Errorf("live: %+v", s.Elements)
	}
}

func TestAdminAuth_TokenOlderThanPasswordChange(t *testing.T) {
	ts := setupTestStack(t)
	if err := ts.userStore.Create("old", "a-long-password", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	u, _ := ts.userStore.Get("old")
	u.PasswordChangedAt = time.Now().Add(-2 * time.Hour)
	_ = ts.userStore.put(u)
	tok, _ := ts.userStore.generateJWTWithTime("old", RoleAdmin, time.Now().Add(-time.Hour))
	if _, err := ts.userStore.ValidateJWT(tok); err != nil {
		t.Fatalf("before the change: %v", err)
	}
	if err := ts.userStore.ResetPassword("old", "another-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.userStore.ValidateJWT(tok); err == nil {
		t.Error("a token from before the password change still works")
	}
}

func TestAdminLogin_RateLimit(t *testing.T) {
	ts := setupTestStack(t)
	if err := ts.userStore.Create("ana", "a-long-password", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if rr := do(ts.mux, "POST", "/admin/api/login", `{"username":"ana","password":"wrong"}`, nil); rr.Code != 401 {
			t.Fatalf("attempt %d: %d", i, rr.Code)
		}
	}
	if rr := do(ts.mux, "POST", "/admin/api/login", `{"username":"ana","password":"a-long-password"}`, nil); rr.Code != 429 {
		t.Errorf("after 10 failures: %d", rr.Code)
	}
}

func TestAdminAudit_EntriesAndRedaction(t *testing.T) {
	ts := setupTestStack(t)
	admin := tokenFor(t, ts, "ada", RoleAdmin)
	h := bearer(admin)
	if rr := do(ts.mux, "POST", "/admin/api/connconfigs", `{"system_id":"esme1","password":"secret-one","enabled":true,"max_tps":0}`, h); rr.Code != 201 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "PUT", "/admin/api/connconfigs/esme1", `{"password":"secret-two","enabled":true,"max_tps":5}`, h); rr.Code != 200 {
		t.Fatalf("update: %d %s", rr.Code, rr.Body.String())
	}
	rr := do(ts.mux, "GET", "/admin/api/audit?q=esme1", "", h)
	var out struct {
		Entries []AuditEntry `json:"entries"`
		Next    string       `json:"next"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Entries) != 2 || out.Entries[0].Action != "account.update" || out.Entries[1].Action != "account.create" {
		t.Fatalf("entries %+v", out.Entries)
	}
	upd := strings.Join(out.Entries[0].Detail, "|")
	if !strings.Contains(upd, "max_tps: 0 → 5") || !strings.Contains(upd, "password changed") {
		t.Errorf("update detail %q", upd)
	}
	if strings.Contains(rr.Body.String(), "secret-") || strings.Contains(rr.Body.String(), "$2a$") {
		t.Errorf("a secret reached the audit log: %s", rr.Body.String())
	}
	if out.Entries[0].User != "ada" || out.Entries[0].Role != RoleAdmin || out.Entries[0].Via != ViaToken {
		t.Errorf("who: %+v", out.Entries[0])
	}

	// Paging and the user filter.
	rr = do(ts.mux, "GET", "/admin/api/audit?limit=1", "", h)
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if len(out.Entries) != 1 || out.Next == "" {
		t.Fatalf("page 1: %+v", out)
	}
	rr = do(ts.mux, "GET", "/admin/api/audit?limit=1&before="+out.Next, "", h)
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if len(out.Entries) != 1 || out.Entries[0].Action != "account.create" {
		t.Errorf("page 2: %+v", out.Entries)
	}
	rr = do(ts.mux, "GET", "/admin/api/audit?user=nobody", "", h)
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if len(out.Entries) != 0 {
		t.Errorf("user filter: %+v", out.Entries)
	}
}

func TestAuditDiff(t *testing.T) {
	type cfg struct {
		Name     string   `json:"name"`
		Password string   `json:"password"`
		Pools    []string `json:"pools"`
	}
	got := auditDiff(&cfg{Name: "a", Password: "x", Pools: []string{"p"}}, &cfg{Name: "b", Password: "y", Pools: []string{"p"}})
	if strings.Join(got, "|") != "name: a → b|password changed" {
		t.Errorf("diff %q", got)
	}
	got = auditDiff(nil, &cfg{Name: "n", Password: "x"})
	if strings.Join(got, "|") != "name: n|password changed" {
		t.Errorf("create %q", got)
	}
}

func TestAdminPools_Edit(t *testing.T) {
	ts := setupTestStack(t)
	port := startMockSMSC(t)
	h := bearer(tokenFor(t, ts, "ada", RoleAdmin))
	body := fmt.Sprintf(`{"name":"p1","host":"127.0.0.1","port":%d,"system_id":"testclient","password":"pool-secret","connections":1,"window_size":10,"max_tps":100}`, port)
	rr := do(ts.mux, "POST", "/admin/api/pools", body, h)
	if rr.Code != 201 || strings.Contains(rr.Body.String(), "pool-secret") {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	if raw := rawPoolRecord(t, ts.store, "p1"); strings.Contains(string(raw), "pool-secret") {
		t.Errorf("password stored in plain text: %s", raw)
	}

	// Edit: a new window, the password kept.
	body = fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"system_id":"testclient","connections":1,"window_size":20,"max_tps":50}`, port)
	rr = do(ts.mux, "PUT", "/admin/api/pools/p1", body, h)
	if rr.Code != 200 {
		t.Fatalf("edit: %d %s", rr.Code, rr.Body.String())
	}
	if c := ts.poolManager.GetConfig("p1"); c.WindowSize != 20 || c.Password != "pool-secret" {
		t.Errorf("after edit: %+v", c)
	}
	rr = do(ts.mux, "GET", "/admin/api/pools/p1", "", h)
	var view map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &view)
	if view["password_set"] != true || view["password"] != "" || view["window_size"] != float64(20) {
		t.Errorf("view %v", view)
	}

	// A new setting that cannot connect leaves the old pool running.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	body = fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"system_id":"testclient","connections":1,"window_size":30,"max_tps":0}`, dead)
	rr = do(ts.mux, "PUT", "/admin/api/pools/p1", body, h)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("dead edit: %d %s", rr.Code, rr.Body.String())
	}
	if c := ts.poolManager.GetConfig("p1"); c.Port != port || c.WindowSize != 20 {
		t.Errorf("old config lost: %+v", c)
	}
	if !ts.poolManager.Health("p1").Healthy {
		t.Error("old pool not healthy")
	}
	if saved, _ := ts.routeConfig.LoadAllPoolConfigs(); len(saved) != 1 || saved[0].WindowSize != 20 {
		t.Errorf("saved %+v", saved)
	}
	if rr := do(ts.mux, "PUT", "/admin/api/pools/p1", `{"name":"other"}`, h); rr.Code != 400 {
		t.Errorf("rename: %d", rr.Code)
	}
}

func TestAdminRoutes_EditAndResolve(t *testing.T) {
	ts := setupTestStack(t)
	h := bearer(tokenFor(t, ts, "ada", RoleAdmin))
	for _, n := range []string{"a", "b"} {
		if err := ts.poolManager.AddSubmitter(n, stubSubmitter{}); err != nil {
			t.Fatal(err)
		}
	}
	if rr := do(ts.mux, "POST", "/admin/api/routes/mt", `{"prefix":"27","pools":[{"name":"a"}]}`, h); rr.Code != 201 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "POST", "/admin/api/routes/mt", `{"prefix":"1","pools":[{"name":"nope"}]}`, h); rr.Code != 400 {
		t.Errorf("unknown pool: %d", rr.Code)
	}
	if rr := do(ts.mux, "PUT", "/admin/api/routes/mt/27", `{"prefix":"2782","strategy":"round_robin","pools":[{"name":"b"}]}`, h); rr.Code != 200 {
		t.Fatalf("edit: %d %s", rr.Code, rr.Body.String())
	}
	if len(ts.router.mtRoutes.ListRoutes()) != 1 {
		t.Fatalf("routes %v", ts.router.mtRoutes.ListRoutes())
	}
	if saved, _ := ts.routeConfig.LoadAllMTRoutes(); len(saved) != 1 || saved[0].Prefix != "2782" {
		t.Errorf("saved %+v", saved)
	}
	rr := do(ts.mux, "GET", "/admin/api/routes/mt/resolve?msisdn=%2B27821234567", "", h)
	var res map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res["route"] != "2782" || res["pool"] != "b" || res["strategy"] != "round_robin" {
		t.Errorf("resolve %v", res)
	}
	rr = do(ts.mux, "GET", "/admin/api/routes/mt/resolve?msisdn=441234", "", h)
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res["route"] != nil || res["pool"] != "" {
		t.Errorf("no route: %v", res)
	}

	// MO: edit moves the key.
	mo := `{"dest_pattern":"123","target":{"type":"smpp","conn_id":"x"}}`
	if rr := do(ts.mux, "POST", "/admin/api/routes/mo", mo, h); rr.Code != 201 {
		t.Fatalf("mo create: %d %s", rr.Code, rr.Body.String())
	}
	mo2 := `{"dest_pattern":"124*","source_prefix":"27","target":{"type":"http","callback_url":"http://127.0.0.1/mo"}}`
	if rr := do(ts.mux, "PUT", "/admin/api/routes/mo/123:", mo2, h); rr.Code != 200 {
		t.Fatalf("mo edit: %d %s", rr.Code, rr.Body.String())
	}
	if l := ts.router.moRoutes.ListRoutes(); len(l) != 1 || l[0].DestPattern != "124*" {
		t.Errorf("mo routes %+v", l)
	}
	if saved, _ := ts.routeConfig.LoadAllMORoutes(); len(saved) != 1 || saved[0].SourcePrefix != "27" {
		t.Errorf("mo saved %+v", saved)
	}
}

func TestAdminSessions_Kick(t *testing.T) {
	logger := zaptest.NewLogger(t)
	store := openTestStore(t)
	metrics := newTestMetrics()
	router := NewRouter(store, metrics, Config{}, logger)
	srv := NewServer(Config{}, nil, metrics, logger)
	us := NewAdminUserStore(store, []byte("test-jwt-secret"))
	_ = us.Create("otto", "a-long-password", RoleOperator)
	tok, _ := us.generateJWT("otto", RoleOperator)
	api := NewAdminAPI(router, NewPoolManager(router.HandleDeliver, logger), NewRouteConfigStore(store, testSecretBox), NewAPIKeyStore(store), us, NewConnectionConfigStore(store), metrics, srv, logger)
	mux := http.NewServeMux()
	api.RegisterRoutes(mux)

	near, far := net.Pipe()
	defer func() { _ = far.Close() }()
	c := NewConnection("esme1", near, logger)
	c.SystemID = "esme1"
	c.bound.Store(true)
	srv.conns["esme1"] = []*Connection{c}

	if rr := do(mux, "DELETE", "/admin/api/connections/esme1", "", bearer(tok)); rr.Code != 200 {
		t.Fatalf("kick: %d %s", rr.Code, rr.Body.String())
	}
	_ = far.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := far.Read(make([]byte, 1)); err != io.EOF && err != io.ErrClosedPipe {
		t.Errorf("session still open: %v", err)
	}
	if ev := srv.Events.List(); len(ev) == 0 || !strings.Contains(ev[0].Text, "esme1 session closed by otto") {
		t.Errorf("events %+v", ev)
	}
}

func TestAccountQueues_CountsPauseAndPurge(t *testing.T) {
	dir := t.TempDir()
	logger := zaptest.NewLogger(t)
	store, err := NewMessageStore(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Second)
	add := func(id, conn string, p PendingSubmit) {
		p.GwMsgID, p.ConnID, p.MSISDN, p.EnqueuedAt = id, conn, "27820000001", past
		if err := store.EnqueueSubmitRetry(&p); err != nil {
			t.Fatal(err)
		}
	}
	add("a1", "A", PendingSubmit{})
	add("a2", "A", PendingSubmit{RetryCount: 1})
	add("a3", "A", PendingSubmit{RetryCount: 1, AwaitHandset: true, NextAttempt: time.Now().Add(time.Hour)})
	add("b1", "B", PendingSubmit{})
	_ = store.EnqueueRetry("r1", &PendingDeliver{TargetConnID: "B", EnqueuedAt: time.Now()})

	want := []AccountQueue{{Account: "A", Ready: 1, Retry: 1, Coverage: 1}, {Account: "B", Ready: 1, Receipts: 1}}
	if got := store.AccountQueues(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("queues %+v", got)
	}
	if err := store.SetPaused("A", true); err != nil {
		t.Fatal(err)
	}
	got, err := store.DrainSubmitRetries(0)
	if err != nil || len(got) != 1 || got[0].ConnID != "B" {
		t.Fatalf("drain with A paused: %v %+v", err, got)
	}
	store.EndDelivery("b1")

	// Counts and the pause survive a restart.
	_ = store.Close()
	store, err = NewMessageStore(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	want = []AccountQueue{{Account: "A", Ready: 1, Retry: 1, Coverage: 1, Paused: true}, {Account: "B", Receipts: 1}}
	if got := store.AccountQueues(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after restart %+v", got)
	}

	// Purge: every message of the account, due or not, ends with a receipt.
	f := finalReceipt{Stat: "DELETED", Err: "000"}
	purged, err := store.PurgeSubmitRetries("A", f)
	if err != nil || len(purged) != 3 {
		t.Fatalf("purge: %v %d", err, len(purged))
	}
	active, _ := store.ActiveDeliveries()
	if len(active) != 3 || active[0].Final == nil || active[0].Final.Stat != "DELETED" {
		t.Errorf("active after purge %+v", active)
	}
	if q := store.SubmitQueues(); q != [queueCount]int{} {
		t.Errorf("submit queues %v", q)
	}
	if err := store.SetPaused("A", false); err != nil {
		t.Fatal(err)
	}
	if got := store.AccountQueues(); len(got) != 1 || got[0].Account != "B" {
		t.Errorf("after purge %+v", got)
	}
}

func TestRouter_PausedAccountIsStoredNotForwarded(t *testing.T) {
	r, store := newTestRouter(t)
	if err := store.SetPaused("rest-api", true); err != nil {
		t.Fatal(err)
	}
	p := &PendingSubmit{GwMsgID: "m1", ConnID: "rest-api", MSISDN: "1", EnqueuedAt: time.Now()}
	r.enqueueForward(forwardTask{msg: p})
	if len(r.forwardCh) != 0 {
		t.Error("forwarded while paused")
	}
	if q := store.AccountQueues(); len(q) != 1 || q[0].Ready != 1 {
		t.Errorf("queues %+v", q)
	}
	n, err := r.PurgeQueue("rest-api")
	if err != nil || n != 1 {
		t.Fatalf("purge %d %v", n, err)
	}
	r.StopDeliveries() // waits for the receipts
	if st, _ := store.GetMessageStatus("m1"); st == nil || st.Status != "failed" || st.DLRStatus != "DELETED" {
		t.Errorf("status %+v", st)
	}
}

func TestUI_ManifestPagesAndStatic(t *testing.T) {
	mux := http.NewServeMux()
	RegisterUIRoutes(mux, Manifest("smsc1", false, false))

	rr := do(mux, "GET", "/.well-known/idnteq.json", "", nil)
	var m idnteq.Manifest
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m.Contract != 2 || m.Product != "go-smsc" || m.Instance != "smsc1" || len(m.Widgets) != 5 || m.Stages[0] != "go_smsc" {
		t.Errorf("manifest %+v", m)
	}
	for _, c := range m.Capabilities {
		if c == idnteq.CapIdentity {
			t.Error("identity without a key")
		}
	}
	if !strings.Contains(fmt.Sprint(Manifest("x", true, false).Capabilities), "identity") {
		t.Error("identity missing with a key")
	}

	rr = do(mux, "GET", "/admin/accounts/ota1", "", map[string]string{"X-Forwarded-Prefix": "/p/smsc1", idnteq.EmbedHeader: "1"})
	body := rr.Body.String()
	if rr.Code != 200 || !strings.Contains(body, `<base href="/p/smsc1/admin/">`) || !strings.Contains(body, `data-embed="1"`) {
		t.Errorf("embedded page %d %s", rr.Code, body)
	}
	if csp := rr.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Errorf("csp %q", csp)
	}
	rr = do(mux, "GET", "/admin/?embed=1", "", map[string]string{"X-Forwarded-Prefix": `/x"><script>`})
	if body := rr.Body.String(); !strings.Contains(body, `<base href="/admin/">`) || !strings.Contains(body, `data-embed="1"`) {
		t.Errorf("standalone page %s", body)
	}
	rr = do(mux, "GET", "/admin/", "", nil)
	if !strings.Contains(rr.Body.String(), `data-embed=""`) {
		t.Errorf("not embedded %s", rr.Body.String())
	}

	rr = do(mux, "GET", "/ui/widgets.js", "", nil)
	if rr.Code != 200 || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/javascript") {
		t.Errorf("widgets.js %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	for _, p := range []string{"/ui/index.html", "/ui/../webui/index.html", "/ui/nope.js", "/ui/kit/../index.html"} {
		if rr := do(mux, "GET", p, "", nil); rr.Code == 200 {
			t.Errorf("%s: %d", p, rr.Code)
		}
	}
	if rr := do(mux, "GET", "/", "", nil); rr.Code != 302 || rr.Header().Get("Location") != "admin/" {
		t.Errorf("root %d %q", rr.Code, rr.Header().Get("Location"))
	}
	if rr := do(mux, "GET", "/admin/api/nothing", "", nil); rr.Code != 404 || !strings.Contains(rr.Body.String(), "error") {
		t.Errorf("unknown API %d %s", rr.Code, rr.Body.String())
	}
}

func TestAdminLive_FirstSnapshot(t *testing.T) {
	ts := setupTestStack(t)
	tok := tokenFor(t, ts, "vera", RoleViewer)
	ts.adminAPI.SetMode("lab")
	_ = ts.connConfigStoreCreate("esme1")
	srv := httptest.NewServer(ts.mux)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/admin/api/live", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type %q", res.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	if !sc.Scan() || sc.Text() != "event: snapshot" {
		t.Fatalf("first line %q", sc.Text())
	}
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "data: ") {
		t.Fatalf("data line %q", sc.Text())
	}
	var s LiveSnapshot
	if err := json.Unmarshal([]byte(strings.TrimPrefix(sc.Text(), "data: ")), &s); err != nil {
		t.Fatal(err)
	}
	if s.Mode != "lab" || len(s.ESMEs) != 1 || s.ESMEs[0].ID != "esme1" || s.ESMEs[0].Sessions != 0 || s.Events == nil {
		t.Errorf("snapshot %+v", s)
	}

	// The next one comes from the builder.
	go ts.adminAPI.live.publish()
	for sc.Scan() {
		if sc.Text() == "event: snapshot" {
			return
		}
	}
	t.Error("no second snapshot")
}

func (ts *testStack) connConfigStoreCreate(id string) error {
	return ts.adminAPI.connConfigStore.Create(&ConnectionConfig{SystemID: id, Password: "p", Enabled: true})
}

func TestAdminAPI_BodyLimit(t *testing.T) {
	ts := setupTestStack(t)
	h := bearer(tokenFor(t, ts, "ada", RoleAdmin))
	big := `{"system_id":"x","description":"` + strings.Repeat("a", 2<<20) + `"}`
	if rr := do(ts.mux, "POST", "/admin/api/connconfigs", big, h); rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("admin: %d", rr.Code)
	}
	key, err := ts.keyStore.Create("k", 0)
	if err != nil {
		t.Fatal(err)
	}
	big = `{"to":"1","body":"` + strings.Repeat("a", 2<<20) + `"}`
	if rr := do(ts.mux, "POST", "/api/v1/sms", big, bearer(key)); rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("rest: %d", rr.Code)
	}
}

func TestAPIKey_RateLimit(t *testing.T) {
	ts := setupTestStack(t)
	key, err := ts.keyStore.Create("slow", 2)
	if err != nil {
		t.Fatal(err)
	}
	codes := []int{}
	for i := 0; i < 3; i++ {
		rr := do(ts.mux, "GET", "/api/v1/sms/none", "", bearer(key))
		codes = append(codes, rr.Code)
	}
	if fmt.Sprint(codes) != "[404 404 429]" {
		t.Errorf("codes %v", codes)
	}
}

// TestAdminPassword_OwnOnly: a viewer changes their own password with the
// current one, never another user's, and wrong current passwords are limited
// like sign-ins.
func TestAdminPassword_OwnOnly(t *testing.T) {
	ts := setupTestStack(t)
	vera := bearer(tokenFor(t, ts, "vera", RoleViewer))
	_ = tokenFor(t, ts, "ada", RoleAdmin)

	if rr := do(ts.mux, "PUT", "/admin/api/users/ada/password", `{"old_password":"a-long-password","new_password":"taken-over-123"}`, vera); rr.Code != http.StatusForbidden {
		t.Errorf("viewer sets another user's password: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "PUT", "/admin/api/users/vera/password", `{"new_password":"without-the-old-one"}`, vera); rr.Code != http.StatusBadRequest {
		t.Errorf("no current password: %d %s", rr.Code, rr.Body.String())
	}
	rr := do(ts.mux, "PUT", "/admin/api/users/vera/password", `{"old_password":"wrong-password","new_password":"vera-new-password"}`, vera)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "current password is wrong") {
		t.Errorf("wrong current password: %d %s", rr.Code, rr.Body.String())
	}
	rr = do(ts.mux, "PUT", "/admin/api/users/vera/password", `{"old_password":"a-long-password","new_password":"vera-new-password"}`, vera)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"token"`) {
		t.Fatalf("own password: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := ts.userStore.Authenticate("vera", "vera-new-password"); err != nil {
		t.Errorf("new password does not sign in: %v", err)
	}
	if _, err := ts.userStore.Authenticate("ada", "a-long-password"); err != nil {
		t.Errorf("ada's password changed: %v", err)
	}

	// Wrong current passwords are limited per address, like sign-ins.
	var newTok struct{ Token string }
	_ = json.Unmarshal(rr.Body.Bytes(), &newTok)
	vera = bearer(newTok.Token)
	last := 0
	for range 12 {
		last = do(ts.mux, "PUT", "/admin/api/users/vera/password", `{"old_password":"guess-guess-guess","new_password":"vera-other-password"}`, vera).Code
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("after many wrong passwords: %d", last)
	}
}
