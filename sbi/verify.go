package sbi

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// TokenVerifier checks the OAuth2 access tokens of requests to a service this
// NF offers (TS 33.501 13.4.1, TS 29.510 6.3.5.2.4): a JWS signed by the NRF,
// not expired, issued for this NF and for the service.
type TokenVerifier struct {
	keys       jwt.VerificationKeySet
	parser     *jwt.Parser
	nfType     string
	instanceID string
	plmn       *PlmnID
}

// tokenAlgorithms are the signatures accepted: asymmetric only, so neither
// "none" nor a MAC made with the public key passes.
var tokenAlgorithms = []string{"ES256", "ES384", "ES512", "RS256", "RS384", "RS512", "PS256", "PS384", "PS512"}

// minRSABits is the shortest RSA key accepted (RFC 7518 3.3).
const minRSABits = 2048

// NewTokenVerifier returns a verifier for the NF instance instanceID of type
// nfType. keys are the NRF's public keys; a token signed with any of them is
// accepted, so a new key can be added before the NRF uses it. plmn is the
// NF's PLMN, nil if it is not configured.
func NewTokenVerifier(keys []crypto.PublicKey, nfType, instanceID string, plmn *PlmnID) (*TokenVerifier, error) {
	if len(keys) == 0 {
		return nil, errors.New("no key to verify access tokens with")
	}
	v := &TokenVerifier{nfType: nfType, instanceID: instanceID, plmn: plmn,
		parser: jwt.NewParser(jwt.WithValidMethods(tokenAlgorithms), jwt.WithExpirationRequired())}
	for _, k := range keys {
		switch k := k.(type) {
		case *ecdsa.PublicKey:
		case *rsa.PublicKey:
			if k.N.BitLen() < minRSABits {
				return nil, fmt.Errorf("an RSA key of %d bits, at least %d are needed", k.N.BitLen(), minRSABits)
			}
		default:
			return nil, fmt.Errorf("a key of type %T, want RSA or ECDSA", k)
		}
		v.keys.Keys = append(v.keys.Keys, k)
	}
	return v, nil
}

// ParsePublicKeys reads the public keys of a PEM file: PUBLIC KEY blocks and
// certificates (their key; the chain and the dates are not checked, the file
// itself is trusted).
func ParsePublicKeys(data []byte) ([]crypto.PublicKey, error) {
	var keys []crypto.PublicKey
	for {
		var b *pem.Block
		if b, data = pem.Decode(data); b == nil {
			break
		}
		switch b.Type {
		case "PUBLIC KEY":
			k, err := x509.ParsePKIXPublicKey(b.Bytes)
			if err != nil {
				return nil, err
			}
			keys = append(keys, k)
		case "CERTIFICATE":
			c, err := x509.ParseCertificate(b.Bytes)
			if err != nil {
				return nil, err
			}
			keys = append(keys, c.PublicKey)
		default:
			return nil, fmt.Errorf("a %s block: only PUBLIC KEY and CERTIFICATE belong here", b.Type)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("no PEM public key or certificate")
	}
	return keys, nil
}

// AccessTokenClaims are the claims of an access token (TS 29.510 6.3.5.2.4)
// that a producer checks. The audience is an NF type or a list of NF instance
// ids.
type AccessTokenClaims struct {
	jwt.RegisteredClaims
	Scope                  string  `json:"scope"`
	ProducerPlmnID         *PlmnID `json:"producerPlmnId,omitempty"`
	ProducerNfSetID        string  `json:"producerNfSetId,omitempty"`
	ProducerNfServiceSetID string  `json:"producerNfServiceSetId,omitempty"`
}

// errScope: a valid token that is not for the service.
var errScope = errors.New("the token's scope does not include the service")

// missingClaimsError is a token without claims TS 29.510 makes mandatory.
type missingClaimsError []string

func (e missingClaimsError) Error() string { return "claims missing: " + strings.Join(e, ", ") }

// Verify checks a token for the service scope.
func (v *TokenVerifier) Verify(token, scope string) (*AccessTokenClaims, error) {
	var c AccessTokenClaims
	t, err := v.parser.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return v.keys, nil })
	if err != nil && (t == nil || !errors.Is(err, jwt.ErrTokenRequiredClaimMissing)) {
		return nil, err
	}
	if _, ok := t.Header["crit"]; ok {
		return nil, errors.New("the token has critical header parameters, none is supported") // RFC 7515 4.1.11
	}
	var missing missingClaimsError
	for _, m := range []struct {
		name  string
		empty bool
	}{{"iss", c.Issuer == ""}, {"sub", c.Subject == ""}, {"aud", len(c.Audience) == 0}, {"scope", c.Scope == ""}, {"exp", c.ExpiresAt == nil}} {
		if m.empty {
			missing = append(missing, m.name)
		}
	}
	if missing != nil {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(c.Audience, func(a string) bool { return a == v.nfType || strings.EqualFold(a, v.instanceID) }) {
		return nil, errors.New("the token is for another NF")
	}
	if c.ProducerPlmnID != nil && v.plmn != nil && *c.ProducerPlmnID != *v.plmn {
		return nil, errors.New("the token is for another PLMN")
	}
	if c.ProducerNfSetID != "" || c.ProducerNfServiceSetID != "" {
		return nil, errors.New("the token is for an NF set and this NF is in none")
	}
	if !slices.Contains(strings.Fields(c.Scope), scope) {
		return nil, errScope
	}
	return &c, nil
}

// Protect serves next only to requests with a valid token for the service
// scope. Others get 401 or 403 with the challenge of TS 29.500 6.7.3; realm is
// the service's API URI. refused, if not nil, is told about each.
func (v *TokenVerifier) Protect(scope, realm string, next http.Handler, refused func(r *http.Request, err error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		challenge := fmt.Sprintf("Bearer realm=%q", realm)
		status, cause := http.StatusUnauthorized, ""
		var params []InvalidParam
		var err error
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if token = strings.TrimSpace(token); !strings.EqualFold(scheme, "Bearer") || token == "" {
			err = errors.New("no access token")
		} else if _, err = v.Verify(token, scope); err == nil {
			next.ServeHTTP(w, r)
			return
		} else if errors.Is(err, errScope) {
			status = http.StatusForbidden
			challenge += fmt.Sprintf(`, error="insufficient_scope", scope=%q`, scope)
		} else {
			challenge += `, error="invalid_token"`
			var missing missingClaimsError
			if errors.As(err, &missing) {
				cause = CauseAccessTokenClaimMissing
				for _, m := range missing {
					params = append(params, InvalidParam{Param: m})
				}
			}
		}
		if refused != nil {
			refused(r, err)
		}
		w.Header().Set("WWW-Authenticate", challenge)
		writeProblem(w, ProblemDetails{Status: status, Cause: cause, Detail: err.Error(), InvalidParams: params})
	})
}
