package sbi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMultipart_RoundTrip(t *testing.T) {
	jb := []byte(`{"smsPayload":{"contentId":"sms"}}`)
	bin := []byte{0x01, 0x02, 0x00, 0xff}
	ct, body, err := EncodeMultipart(jb, ContentTypeSMS, SMSContentID, bin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ct, "multipart/related;") || !strings.Contains(ct, `type="application/json"`) {
		t.Fatalf("content type %q", ct)
	}
	mp, err := ParseMultipart(ct, body)
	if err != nil {
		t.Fatal(err)
	}
	var d SmsData
	if err := json.Unmarshal(mp.JSON, &d); err != nil {
		t.Fatal(err)
	}
	p, ok := mp.Part(&d.SmsPayload)
	if !ok || p.ContentType != ContentTypeSMS || !bytes.Equal(p.Data, bin) {
		t.Fatalf("part %+v %v", p, ok)
	}
}

// A peer may bracket the Content-ID, reference it with cid:, put the root
// last with start=, or omit the binary part.
func TestMultipart_Variants(t *testing.T) {
	body := "--b\r\nContent-Type: application/vnd.3gpp.sms\r\nContent-ID: <sms@x>\r\n\r\n\x03\x01\r\n" +
		"--b\r\nContent-Type: application/json; charset=utf-8\r\nContent-ID: <root>\r\n\r\n{\"smsPayload\":{\"contentId\":\"cid:sms@x\"}}\r\n--b--\r\n"
	mp, err := ParseMultipart(`multipart/related; boundary=b; type="application/json"; start="<root>"`, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var d SmsData
	_ = json.Unmarshal(mp.JSON, &d)
	if p, ok := mp.Part(&d.SmsPayload); !ok || !bytes.Equal(p.Data, []byte{3, 1}) {
		t.Fatalf("part %+v %v", p, ok)
	}
	if mp, err := ParseMultipart("application/json", []byte(`{}`)); err != nil || len(mp.Binary) != 0 {
		t.Fatalf("JSON only: %v", err)
	}
	for _, c := range []struct{ ct, body string }{
		{"text/plain", "x"},
		{"multipart/related", "--b--"},
		{"multipart/related; boundary=b", "--b--\r\n"},
		{"multipart/related; boundary=b", "--b\r\nContent-Type: application/vnd.3gpp.sms\r\n\r\nx\r\n--b--\r\n"},
		{`multipart/related; boundary=b; start="<nope>"`, "--b\r\nContent-Type: application/json\r\n\r\n{}\r\n--b--\r\n"},
	} {
		if _, err := ParseMultipart(c.ct, []byte(c.body)); err == nil {
			t.Errorf("%q %q parsed", c.ct, c.body)
		}
	}
}

func FuzzParseMultipart(f *testing.F) {
	_, body, _ := EncodeMultipart([]byte(`{"smsPayload":{"contentId":"sms"}}`), ContentTypeSMS, "sms", []byte{1, 2, 3})
	f.Add([]byte(body))
	f.Add([]byte("--gosmsc-x\r\nContent-Type: application/json\r\n\r\n{}\r\n--gosmsc-x--\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		mp, err := ParseMultipart(`multipart/related; boundary=gosmsc-x; type="application/json"`, b)
		if err != nil {
			return
		}
		if mp.JSON == nil {
			t.Fatal("parsed without a root part")
		}
		_, _ = DeliveryReport(`multipart/related; boundary=gosmsc-x`, b)
	})
}

func TestClient_H2CAndProblem(t *testing.T) {
	var proto atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(r.Proto + " " + r.Header.Get("User-Agent"))
		if r.URL.Path == "/bad" {
			w.Header().Set("Retry-After", "7")
			WriteProblem(w, http.StatusServiceUnavailable, CauseNFCongestion, "busy")
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &p
	srv.Start()
	defer srv.Close()

	c := NewClient(ClientOptions{Timeout: 2 * time.Second})
	cons := Consumer{NFType: NFTypeSMSGMSC, NFInstanceID: "11111111-1111-4111-8111-111111111111"}
	var out struct{ OK bool }
	if _, err := c.JSON(context.Background(), &Request{Op: "t", Method: http.MethodPost, URL: srv.URL + "/ok", Consumer: cons}, map[string]int{"a": 1}, &out); err != nil || !out.OK {
		t.Fatalf("ok: %v %+v", err, out)
	}
	if got := proto.Load().(string); got != "HTTP/2.0 SMS_GMSC-11111111-1111-4111-8111-111111111111" {
		t.Errorf("request %q, want HTTP/2 prior knowledge with the NF type as user agent", got)
	}
	_, err := c.Do(context.Background(), &Request{Op: "t", Method: http.MethodGet, URL: srv.URL + "/bad", Consumer: cons})
	e := AsError(err)
	if e == nil || e.Status != 503 || e.Cause() != CauseNFCongestion || e.RetryAfter != 7 {
		t.Fatalf("problem: %v", err)
	}
	_, err = c.Do(context.Background(), &Request{Op: "t", Method: http.MethodGet, URL: "http://127.0.0.1:1/x", Consumer: cons})
	var te *TransportError
	if !errorsAs(err, &te) || te.Sent {
		t.Fatalf("refused connection: %v", err)
	}
}

func errorsAs(err error, te **TransportError) bool {
	e, ok := err.(*TransportError)
	if ok {
		*te = e
	}
	return ok
}

// A request that reached the peer and got no answer in time is "sent".
func TestClient_TimeoutAfterSendIsSent(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &p
	srv.Start()
	defer srv.Close()
	defer close(release)
	c := NewClient(ClientOptions{})
	_, err := c.Do(context.Background(), &Request{Op: "t", Method: http.MethodPost, URL: srv.URL, Body: []byte("x"), Timeout: 200 * time.Millisecond})
	te, ok := err.(*TransportError)
	if !ok || !te.Sent {
		t.Fatalf("got %v", err)
	}
}

func TestOAuth2_TokenCachedAndRenewedOn401(t *testing.T) {
	var tokens, calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("nfType") != NFTypeSMSGMSC || r.Form.Get("scope") != "nsmsf-sms" || r.Form.Get("targetNfType") != NFTypeSMSF {
			http.Error(w, "bad form "+r.Form.Encode(), 400)
			return
		}
		n := tokens.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AccessTokenRsp{AccessToken: "tok" + string(rune('0'+n)), TokenType: "Bearer", ExpiresIn: 3600})
	})
	mux.HandleFunc("GET /x", func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 || r.Header.Get("Authorization") == "" {
			WriteProblem(w, 401, "", "expired")
			return
		}
		w.WriteHeader(204)
	})
	srv := newH2C(mux)
	defer srv.Close()
	c := NewClient(ClientOptions{})
	c.SetTokens(NewTokenSource(func() string { return srv.URL }, NewClient(ClientOptions{})))
	req := func() error {
		_, err := c.Do(context.Background(), &Request{Op: "t", Method: http.MethodGet, URL: srv.URL + "/x",
			Consumer: Consumer{NFType: NFTypeSMSGMSC, NFInstanceID: "id"}, TargetNFType: NFTypeSMSF, Scope: "nsmsf-sms"})
		return err
	}
	if err := req(); err != nil {
		t.Fatal(err)
	}
	if err := req(); err != nil { // 401 once: a fresh token and again
		t.Fatal(err)
	}
	if tokens.Load() != 2 || calls.Load() != 3 {
		t.Fatalf("tokens %d calls %d", tokens.Load(), calls.Load())
	}
}

func TestNRF_ProfileRoots(t *testing.T) {
	prio := 1
	r := &SearchResult{NFInstances: []NFProfile{
		{NFInstanceID: "a", NFType: NFTypeSMSF, NFStatus: "REGISTERED", FQDN: "smsf-a.example", NFServices: []NFService{
			{ServiceName: ServiceNsmsfSMS, Scheme: "https", NFServiceStatus: "REGISTERED"}}},
		{NFInstanceID: "b", NFType: NFTypeSMSF, NFStatus: "REGISTERED", Priority: &prio, NFServiceList: map[string]NFService{
			"1": {ServiceName: ServiceNsmsfSMS, Scheme: "http", IPEndPoints: []IPEndPoint{{IPv4Address: "127.0.10.31", Port: 7777}}, APIPrefix: "/p/"}}},
		{NFInstanceID: "c", NFType: NFTypeSMSF, NFStatus: "SUSPENDED", IPv4Addresses: []string{"10.0.0.1"}},
	}}
	if root, id := r.BestRoot(ServiceNsmsfSMS, "https"); root != "http://127.0.10.31:7777/p" || id != "b" {
		t.Fatalf("best %q %q", root, id)
	}
	if root := r.NFInstances[0].APIRoot(ServiceNsmsfSMS, "http"); root != "https://smsf-a.example" {
		t.Fatalf("FQDN root %q", root)
	}
	https := NFProfile{NFInstanceID: "d", FQDN: "smsf-d.example", NFServices: []NFService{{ServiceName: ServiceNsmsfSMS, Scheme: "https",
		IPEndPoints: []IPEndPoint{{IPv4Address: "10.0.0.4", Port: 8443}}}}}
	if root := https.APIRoot(ServiceNsmsfSMS, "https"); root != "https://smsf-d.example:8443" {
		t.Fatalf("https root %q, want the FQDN with the endpoint's port", root)
	}
	if HostRoot("http", "fd00::1", 0) != "http://[fd00::1]" || HostRoot("https", "fd00::1", 8443) != "https://[fd00::1]:8443" {
		t.Fatal("IPv6 roots")
	}
	if _, err := ParsePlmnID("001-01"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"00101", "1-01", "001-1", "abc-de"} {
		if _, err := ParsePlmnID(bad); err == nil {
			t.Errorf("PLMN %q accepted", bad)
		}
	}
}

func TestMTTarget_URLs(t *testing.T) {
	root := "http://h:1/"
	if u := TargetSMSF.MTURL(root, "imsi-001010000000001", "msisdn-1"); u != "http://h:1/nsmsf-sms/v2/ue-contexts/imsi-001010000000001/send-mt-sms" {
		t.Error(u)
	}
	if u := TargetIPSMGW.MTURL(root, "", "msisdn-4930"); u != "http://h:1/nipsmgw-smservice/v1/mt-sm-infos/msisdn-4930/sendsms" {
		t.Error(u)
	}
	if u := TargetSMSRouter.MTURL(root, "", "msisdn-4930"); u != "http://h:1/nrouter-smservice/v1/mt-sm-infos/msisdn-4930/sendsms" {
		t.Error(u)
	}
	if MSISDNOf("imsi-1", "msisdn-4930", "msisdn-1") != "4930" || MSISDNOf("extid-a@b") != "" || GPSIOf("+4930") != "msisdn-4930" {
		t.Error("GPSI helpers")
	}
}

// newH2C starts a test server that speaks HTTP/2 with prior knowledge only,
// as an NF without TLS does.
func newH2C(h http.Handler) *httptest.Server {
	srv := httptest.NewUnstartedServer(h)
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &p
	srv.Start()
	return srv
}

// The token request does not make the request itself "sent": a refused
// connection after a token is still certainly not sent.
func TestOAuth2_TokenDoesNotMarkSent(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AccessTokenRsp{AccessToken: "t", TokenType: "Bearer", ExpiresIn: 60})
	})
	nrf := newH2C(mux)
	defer nrf.Close()
	c := NewClient(ClientOptions{})
	c.SetTokens(NewTokenSource(func() string { return nrf.URL }, NewClient(ClientOptions{})))
	_, err := c.Do(context.Background(), &Request{Op: "t", Method: http.MethodPost, URL: "http://127.0.0.1:1/x", Body: []byte("x"),
		Consumer: Consumer{NFType: NFTypeSMSGMSC}, TargetNFType: NFTypeSMSF, Scope: ServiceNsmsfSMS})
	te, ok := err.(*TransportError)
	if !ok || te.Sent {
		t.Fatalf("got %v", err)
	}
}

// A redirection from https to http is refused.
func TestClient_NoTLSDowngradeOnRedirect(t *testing.T) {
	plain := newH2C(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer plain.Close()
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/x", http.StatusTemporaryRedirect)
	}))
	tlsSrv.EnableHTTP2 = true
	tlsSrv.StartTLS()
	defer tlsSrv.Close()
	tc := tlsSrv.Client().Transport.(*http.Transport).TLSClientConfig
	c := NewClient(ClientOptions{TLS: tc})
	if _, err := c.Do(context.Background(), &Request{Op: "t", Method: http.MethodPost, URL: tlsSrv.URL + "/x", Body: []byte("x")}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("redirect to http: %v", err)
	}
}
