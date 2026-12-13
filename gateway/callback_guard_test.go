package gateway

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCallbackPolicy_InternalAddresses(t *testing.T) {
	p, err := NewCallbackPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"127.0.0.1", "127.0.10.30", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254",
		"0.0.0.0", "0.1.2.3", "100.64.0.1", "224.0.0.1", "255.255.255.255", "198.18.0.1",
		"::1", "::", "fe80::1", "fe80::1%eth0", "fd00::1", "ff02::1", "::ffff:127.0.0.1", "::ffff:169.254.169.254",
		"::127.0.0.1", "64:ff9b::a9fe:a9fe", "2002:7f00:1::1",
	} {
		if p.allowedIP(netip.MustParseAddr(s)) {
			t.Errorf("%s allowed", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2001:4860:4860::8888", "::ffff:8.8.8.8"} {
		if !p.allowedIP(netip.MustParseAddr(s)) {
			t.Errorf("%s refused", s)
		}
	}
}

func TestCallbackPolicy_AllowList(t *testing.T) {
	p, err := NewCallbackPolicy([]string{"127.0.10.0/24", " 10.0.0.5 ", "Hooks.Internal.", "fd00::/8"})
	if err != nil {
		t.Fatal(err)
	}
	for s, want := range map[string]bool{
		"127.0.10.30": true, "127.0.0.1": false, "10.0.0.5": true, "10.0.0.6": false,
		"fd12::1": true, "::ffff:127.0.10.1": true, "169.254.169.254": false,
	} {
		if got := p.allowedIP(netip.MustParseAddr(s)); got != want {
			t.Errorf("%s: allowed %v, want %v", s, got, want)
		}
	}
	if !p.hosts["hooks.internal"] {
		t.Errorf("host name not listed: %v", p.hosts)
	}
	for _, bad := range []string{"bad host", "http://x", "-a.b", "a..b", "10.0.0.0/33"} {
		if _, err := NewCallbackPolicy([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := (Config{Mode: "lab", AuditRetentionDays: 1, CallbackAllow: []string{"bad host"}}).Validate(); err == nil {
		t.Error("Validate accepted a bad GW_CALLBACK_ALLOW")
	}
}

func TestCallbackPolicy_CheckURL(t *testing.T) {
	ctx := context.Background()
	p, _ := NewCallbackPolicy([]string{"127.0.10.0/24", "hooks.internal"})
	for _, u := range []string{
		"ftp://example.com/x", "http://", "not a url", "/relative",
		"http://169.254.169.254/latest/meta-data/", "http://127.0.0.1:8080/mo", "http://[::1]/mo",
		"https://10.0.0.1/mo", "http://[fe80::1%25eth0]/mo", "http://localhost/mo",
	} {
		if err := p.CheckURL(ctx, u); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
	for _, u := range []string{"http://127.0.10.40:8820/mo", "https://hooks.internal/mo", "http://8.8.8.8/x"} {
		if err := p.CheckURL(ctx, u); err != nil {
			t.Errorf("%s refused: %v", u, err)
		}
	}
}

// TestCallbackPolicy_DialChecked: a name that resolves to an internal address
// passes no configuration check here (as after DNS rebinding) and is still
// refused when the callback connects.
func TestCallbackPolicy_DialChecked(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))

	p, _ := NewCallbackPolicy(nil)
	c := p.Client(5 * time.Second)
	for _, u := range []string{srv.URL, "http://localhost:" + port + "/"} {
		resp, err := c.Post(u, "application/json", strings.NewReader("{}"))
		if err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s: callback reached the internal address", u)
		} else if !strings.Contains(err.Error(), "internal address") {
			t.Errorf("%s: %v", u, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("server hit %d times", hits.Load())
	}

	// Listed by name: the connection is not checked.
	byName, _ := NewCallbackPolicy([]string{"localhost"})
	resp, err := byName.Client(5*time.Second).Post("http://localhost:"+port+"/", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("listed host: %v", err)
	}
	_ = resp.Body.Close()
	if hits.Load() != 1 {
		t.Errorf("listed host: server hit %d times", hits.Load())
	}
}

// TestCallbackPolicy_NoRedirect: an allowed callback target that redirects
// elsewhere is not followed, and the callback counts as failed.
func TestCallbackPolicy_NoRedirect(t *testing.T) {
	var inner atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { inner.Add(1) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	r, _ := newTestRouter(t) // allows 127.0.0.1
	if err := r.postCallback(redirect.URL, map[string]string{"event": "mo"}); err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("redirect: %v", err)
	}
	if inner.Load() != 0 {
		t.Error("redirect followed")
	}
}

func TestCallbackPolicy_RefusedAtConfiguration(t *testing.T) {
	ts := setupTestStack(t) // allows 127.0.0.1 only
	h := bearer(tokenFor(t, ts, "ada", RoleAdmin))
	for _, u := range []string{"http://169.254.169.254/latest", "http://10.0.0.1/mo", "http://localhost/mo"} {
		body := `{"dest_pattern":"123","target":{"type":"http","callback_url":"` + u + `"}}`
		if rr := do(ts.mux, "POST", "/admin/api/routes/mo", body, h); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "callback_url") {
			t.Errorf("MO route to %s: %d %s", u, rr.Code, rr.Body.String())
		}
	}
	if rr := do(ts.mux, "POST", "/admin/api/routes/mo", `{"dest_pattern":"123","target":{"type":"http","callback_url":"http://127.0.0.1:9/mo"}}`, h); rr.Code != http.StatusCreated {
		t.Errorf("allowed MO route: %d %s", rr.Code, rr.Body.String())
	}

	key, err := ts.keyStore.Create("cb", 0)
	if err != nil {
		t.Fatal(err)
	}
	kh := map[string]string{"Authorization": "Bearer " + key}
	if rr := do(ts.mux, "POST", "/api/v1/sms", `{"to":"27831234567","body":"x","callback_url":"http://169.254.169.254/"}`, kh); rr.Code != http.StatusBadRequest {
		t.Errorf("submit: %d %s", rr.Code, rr.Body.String())
	}
	batch := `{"callback_url":"http://127.0.0.1:9/dlr","messages":[{"to":"27831234567","body":"a"},{"to":"27831234568","body":"b","callback_url":"http://192.168.1.1/"}]}`
	if rr := do(ts.mux, "POST", "/api/v1/sms/batch", batch, kh); rr.Code != http.StatusBadRequest {
		t.Errorf("batch: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(ts.mux, "POST", "/api/v1/sms", `{"to":"27831234567","body":"x","callback_url":"http://127.0.0.1:9/dlr"}`, kh); rr.Code != http.StatusAccepted {
		t.Errorf("allowed submit: %d %s", rr.Code, rr.Body.String())
	}
}
