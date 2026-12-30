package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/sbi"
	"github.com/idnteq/go-smsc/smpp"
)

// nrfKeyFile makes a key of the NRF and a file with its public half.
func nrfKeyFile(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "nrf.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}), 0o600); err != nil {
		t.Fatal(err)
	}
	return key, file
}

// With OAuth2 the SMS-IWMSC takes an MO only with an access token of the
// configured NRF key, issued for it; the UDM's notification comes without
// one (TS 29.500 6.7.3).
func TestFiveG_MONeedsAnAccessToken(t *testing.T) {
	key, file := nrfKeyFile(t)
	h := startFiveG(t, func(c *FiveGConfig) { c.OAuth2, c.NRFKeys, c.SBIOpen = true, file, false })
	token := func(aud any) string {
		s, err := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"iss": udmID, "sub": smsfID, "aud": aud,
			"scope": sbi.ServiceNiwmscSMS, "exp": time.Now().Add(time.Minute).Unix()}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	h.core.mu.Lock()
	h.core.token = token(sbi.NFTypeUDM) // what the fake NRF gives go-smsc
	h.core.mu.Unlock()

	submit, _ := hex.DecodeString("01" + "2a" + "048121430000" + "02" + "e834")
	rpdu, _ := sbi.EncodeRPData(sbi.RPDataMSToNet, 5, "", 0, 0, testSC, 1, 1, submit)
	mo := func(token string) error {
		jb, _ := json.Marshal(sbi.SmsData{SmsPayload: sbi.RefToBinaryData{ContentID: "mo"}})
		ct, body, _ := sbi.EncodeMultipart(jb, sbi.ContentTypeSMS, "mo", rpdu)
		hdr := http.Header{}
		if token != "" {
			hdr.Set("Authorization", "Bearer "+token)
		}
		_, err := sbi.NewClient(sbi.ClientOptions{}).Do(context.Background(), &sbi.Request{Op: "MoForwardSm", Method: http.MethodPost, Header: hdr,
			URL: h.g.cfg.sbiRoot() + "/niwmsc-smservice/v1/mo-sm-infos/" + testSupi("99910000240") + "/sendsms", ContentType: ct, Body: body,
			Consumer: sbi.Consumer{NFType: sbi.NFTypeSMSF}})
		return err
	}
	for name, tok := range map[string]string{"no token": "", "for another NF": token(sbi.NFTypeSMSF)} {
		if e := sbi.AsError(mo(tok)); e == nil || e.Status != http.StatusUnauthorized {
			t.Errorf("%s: %v", name, e)
		}
	}
	if n := testutil.ToFloat64(h.g.m.mo.WithLabelValues("unauthorized")); n != 2 {
		t.Errorf("unauthorized %v, want 2", n)
	}
	select {
	case d := <-h.got:
		t.Fatalf("a refused MO went north: %+v", d)
	case <-time.After(200 * time.Millisecond):
	}
	for _, aud := range []any{sbi.NFTypeSMSIWMSC, []string{h.g.cfg.IWMSCInstanceID}} {
		if err := mo(token(aud)); err != nil {
			t.Fatalf("aud %v: %v", aud, err)
		}
		select {
		case <-h.got:
		case <-time.After(5 * time.Second):
			t.Fatal("no MO at the engine")
		}
	}

	// The notification of an open subscription is taken without a token.
	alerts := make(chan string, 1)
	h.g.SetAlertHandler(func(a *smpp.Alert) { alerts <- a.SourceAddr })
	if !h.g.subscribe(context.Background(), "msisdn-99910000241", false) {
		t.Fatal("no subscription")
	}
	h.core.mu.Lock()
	cb := h.core.callbacks["msisdn-99910000241"]
	h.core.mu.Unlock()
	rep := []sbi.MonitoringReport{{ReferenceID: 1, EventType: sbi.EventUEReachabilityForSMS, TimeStamp: time.Now().UTC().Format(time.RFC3339)}}
	if _, err := sbi.NewClient(sbi.ClientOptions{}).JSON(context.Background(), &sbi.Request{Op: "notify", Method: http.MethodPost, URL: cb}, rep, nil); err != nil {
		t.Fatal(err)
	}
	if a := <-alerts; a != "99910000241" {
		t.Errorf("alert for %s", a)
	}

	// The NRF is told that the service wants tokens.
	waitUntil(t, "the registration", func() bool {
		h.core.mu.Lock()
		defer h.core.mu.Unlock()
		return h.core.registered[sbi.NFTypeSMSIWMSC] != nil
	})
	h.core.mu.Lock()
	svc := h.core.registered[sbi.NFTypeSMSIWMSC].Services()
	h.core.mu.Unlock()
	if len(svc) != 1 || svc[0].Oauth2Required == nil || !*svc[0].Oauth2Required {
		t.Errorf("services %+v", svc)
	}
}

// A key file that cannot be used stops the start.
func TestFiveG_BadTokenKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nrf.pem")
	if err := os.WriteFile(file, []byte("no key"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{file, file + ".missing"} {
		cfg := FiveGConfig{SBIAddr: "127.0.0.1:7777", SCAddress: testSC, NRFURI: "http://127.0.0.1:1", PeerScheme: "https",
			DomainOrder: []string{"nas"}, AccessOrder: []string{"3gpp"}, MTPayload: "rp", Heartbeat: 10 * time.Second, Timeout: time.Second, MTTimeout: time.Second,
			AlertTTL: time.Hour, Window: 1, ReportStatus: "never", OAuth2: true, NRFKeys: f}
		if _, err := NewFiveG(cfg, nil, nil, nil, nil, zap.NewNop()); err == nil || !strings.Contains(err.Error(), "GW_5G_NRF_TOKEN_KEY") {
			t.Errorf("%s: %v", f, err)
		}
	}
}
