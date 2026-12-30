package sbi

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	verifyInstance = "6c2f9a50-0000-4000-8000-0000000000e1"
	verifyScope    = ServiceNiwmscSMS
)

func ecKey(t *testing.T, c elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(c, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func rsaKey(t *testing.T, bits int) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// goodClaims are those an NRF issues to an SMSF for our NF type.
func goodClaims() jwt.MapClaims {
	return jwt.MapClaims{"iss": "6c2f9a50-0000-4000-8000-000000000001", "sub": "6c2f9a50-0000-4000-8000-00000000000f",
		"aud": NFTypeSMSIWMSC, "scope": verifyScope, "exp": time.Now().Add(time.Minute).Unix()}
}

func signed(t *testing.T, m jwt.SigningMethod, key any, c jwt.MapClaims, header ...string) string {
	t.Helper()
	tok := jwt.NewWithClaims(m, c)
	for i := 0; i+1 < len(header); i += 2 {
		tok.Header[header[i]] = []string{header[i+1]}
	}
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTokenVerifier(t *testing.T) {
	ec, ec2, rs := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256()), rsaKey(t, 2048)
	v, err := NewTokenVerifier([]crypto.PublicKey{&ec.PublicKey, &rs.PublicKey}, NFTypeSMSIWMSC, verifyInstance, &PlmnID{MCC: "001", MNC: "01"})
	if err != nil {
		t.Fatal(err)
	}
	with := func(k string, val any) jwt.MapClaims {
		c := goodClaims()
		if val == nil {
			delete(c, k)
		} else {
			c[k] = val
		}
		return c
	}
	pub, _ := x509.MarshalPKIXPublicKey(&rs.PublicKey)
	es := jwt.SigningMethodES256
	good := signed(t, es, ec, goodClaims())
	parts := strings.Split(good, ".")
	forged, _ := json.Marshal(with("scope", verifyScope+" nudm-uecm"))

	for _, c := range []struct{ name, token, want string }{ // want "" = accepted
		{"ES256 by NF type", good, ""},
		{"RS256", signed(t, jwt.SigningMethodRS256, rs, goodClaims()), ""},
		{"RS512", signed(t, jwt.SigningMethodRS512, rs, goodClaims()), ""},
		{"by instance id", signed(t, es, ec, with("aud", []string{"6c2f9a50-0000-4000-8000-000000000999", strings.ToUpper(verifyInstance)})), ""},
		{"several scopes", signed(t, es, ec, with("scope", "nsmsf-sms "+verifyScope)), ""},
		{"own PLMN", signed(t, es, ec, with("producerPlmnId", map[string]string{"mcc": "001", "mnc": "01"})), ""},

		{"expired", signed(t, es, ec, with("exp", time.Now().Add(-time.Second).Unix())), "expired"},
		{"no expiry", signed(t, es, ec, with("exp", nil)), "claims missing: exp"},
		{"no issuer", signed(t, es, ec, with("iss", nil)), "claims missing: iss"},
		{"no subject", signed(t, es, ec, with("sub", nil)), "claims missing: sub"},
		{"no audience", signed(t, es, ec, with("aud", nil)), "claims missing: aud"},
		{"no scope", signed(t, es, ec, with("scope", nil)), "claims missing: scope"},
		{"another NF type", signed(t, es, ec, with("aud", NFTypeSMSF)), "another NF"},
		{"another instance", signed(t, es, ec, with("aud", []string{"6c2f9a50-0000-4000-8000-000000000999"})), "another NF"},
		{"another PLMN", signed(t, es, ec, with("producerPlmnId", map[string]string{"mcc": "999", "mnc": "70"})), "another PLMN"},
		{"an NF set", signed(t, es, ec, with("producerNfSetId", "set1.smsfset.5gc.mnc001.mcc001")), "NF set"},
		{"another service", signed(t, es, ec, with("scope", "nsmsf-sms")), "scope"},
		{"scope with our prefix", signed(t, es, ec, with("scope", verifyScope+"-x "+verifyScope+":read")), "scope"},
		{"another key", signed(t, es, ec2, goodClaims()), "signature"},
		{"claims changed", parts[0] + "." + base64.RawURLEncoding.EncodeToString(forged) + "." + parts[2], "signature"},
		{"no signature", signed(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, goodClaims()), "signing method none"},
		{"MAC with the public key", signed(t, jwt.SigningMethodHS256, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}), goodClaims()), "signing method HS256"},
		{"critical header", signed(t, es, ec, goodClaims(), "crit", "b64"), "critical"},
		{"not a token", "abc", "malformed"},
	} {
		_, err := v.Verify(c.token, verifyScope)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func TestTokenVerifier_Protect(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	v, err := NewTokenVerifier([]crypto.PublicKey{&ec.PublicKey}, NFTypeSMSIWMSC, verifyInstance, nil)
	if err != nil {
		t.Fatal(err)
	}
	served, refused := 0, 0
	h := v.Protect(verifyScope, "http://smsc/niwmsc-smservice/v1", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { served++ }),
		func(*http.Request, error) { refused++ })
	other, noScope := goodClaims(), goodClaims()
	other["scope"] = "nsmsf-sms"
	delete(noScope, "scope")
	for _, c := range []struct {
		name, authorization string
		status              int
		challenge, cause    string
	}{
		{"none", "", 401, `Bearer realm="http://smsc/niwmsc-smservice/v1"`, ""},
		{"basic", "Basic YTpi", 401, `Bearer realm="http://smsc/niwmsc-smservice/v1"`, ""},
		{"invalid", "Bearer x.y.z", 401, `Bearer realm="http://smsc/niwmsc-smservice/v1", error="invalid_token"`, ""},
		{"claim missing", "Bearer " + signed(t, jwt.SigningMethodES256, ec, noScope), 401, `Bearer realm="http://smsc/niwmsc-smservice/v1", error="invalid_token"`, CauseAccessTokenClaimMissing},
		{"scope", "Bearer " + signed(t, jwt.SigningMethodES256, ec, other), 403, `Bearer realm="http://smsc/niwmsc-smservice/v1", error="insufficient_scope", scope="niwmsc-smservice"`, ""},
		{"good", "bearer " + signed(t, jwt.SigningMethodES256, ec, goodClaims()), 200, "", ""},
	} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		if c.authorization != "" {
			req.Header.Set("Authorization", c.authorization)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		var pd ProblemDetails
		_ = json.Unmarshal(rr.Body.Bytes(), &pd)
		if rr.Code != c.status || rr.Header().Get("WWW-Authenticate") != c.challenge || pd.Cause != c.cause {
			t.Errorf("%s: %d %q %+v", c.name, rr.Code, rr.Header().Get("WWW-Authenticate"), pd)
		}
	}
	if served != 1 || refused != 5 {
		t.Errorf("served %d refused %d", served, refused)
	}
}

func TestParsePublicKeys(t *testing.T) {
	ec, weak := ecKey(t, elliptic.P384()), rsaKey(t, 1024)
	pub, err := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "nrf"}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &ec.PublicKey, ec)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	block := func(typ string, b []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}) }
	keys, err := ParsePublicKeys(append(block("PUBLIC KEY", pub), block("CERTIFICATE", der)...))
	if err != nil || len(keys) != 2 || !ec.PublicKey.Equal(keys[0]) || !ec.PublicKey.Equal(keys[1]) {
		t.Fatalf("%v %v", keys, err)
	}
	for name, b := range map[string][]byte{"empty": nil, "no PEM": []byte("x"), "private key": block("PRIVATE KEY", private), "broken": block("PUBLIC KEY", []byte("x"))} {
		if _, err := ParsePublicKeys(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewTokenVerifier([]crypto.PublicKey{&weak.PublicKey}, "X", "y", nil); err == nil {
		t.Error("RSA 1024 accepted")
	}
	if _, err := NewTokenVerifier(nil, "X", "y", nil); err == nil {
		t.Error("no key accepted")
	}
}
