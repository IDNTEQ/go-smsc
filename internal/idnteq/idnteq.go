// Package idnteq implements the product side of the IDNTEQ console integration
// contract, version 2: the manifest at /.well-known/idnteq.json, the console's
// signed identity header (with the product role), embedded mode and the proxy
// prefix.
//
// Adapted from the IDNTEQ console integration contract reference implementation
// (contract version 2).
package idnteq

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Contract is the version of the integration contract implemented here.
const Contract = 2

// Paths and headers of the contract.
const (
	ManifestPath   = "/.well-known/idnteq.json"
	WidgetsPath    = "/ui/widgets.js"
	EmbedHeader    = "X-Idnteq-Embed"
	IdentityHeader = "X-Idnteq-Identity"
	Issuer         = "idnteq-console"
)

// Capabilities.
const (
	CapMetrics  = "metrics"
	CapWidgets  = "widgets"
	CapIdentity = "identity"
	CapEmbed    = "embed"
)

// Roles, the same in the console and every product.
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
)

// RoleRank orders the roles: viewer 1, operator 2, admin 3, anything else 0.
func RoleRank(r string) int {
	switch r {
	case RoleViewer:
		return 1
	case RoleOperator:
		return 2
	case RoleAdmin:
		return 3
	}
	return 0
}

// ValidRole reports whether r is one of the three roles.
func ValidRole(r string) bool { return RoleRank(r) > 0 }

var productRoleRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// ValidProductRole reports whether r can name a product role (contract 2):
// lower case letters, digits and underscores, starting with a letter. Which
// product roles exist is up to each product.
func ValidProductRole(r string) bool { return productRoleRe.MatchString(r) }

// Manifest says who a product instance is and what it offers.
type Manifest struct {
	Contract     int      `json:"contract"`
	Product      string   `json:"product"`
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Commit       string   `json:"commit,omitempty"`
	Instance     string   `json:"instance"`
	Stages       []string `json:"stages"`
	Capabilities []string `json:"capabilities"`
	Pages        []Page   `json:"pages"`
	Widgets      []Widget `json:"widgets"`
}

// Page is one of the product's pages, by function.
type Page struct {
	Function string `json:"function"`
	Label    string `json:"label"`
	Path     string `json:"path"`           // relative to the product's base URL, starts with "/"
	Role     string `json:"role,omitempty"` // least role that may open it (viewer when empty)
	// Roles are the product roles that may also open it (contract 2).
	Roles []string `json:"roles,omitempty"`
}

// Widget is a custom element in the product's /ui/widgets.js.
type Widget struct {
	Tag        string   `json:"tag"`
	Name       string   `json:"name"`
	Size       string   `json:"size"` // small | medium | wide
	Attributes []string `json:"attributes,omitempty"`
}

// ManifestHandler serves the manifest (no sign-in).
func ManifestHandler(m Manifest) http.Handler {
	m.Contract = Contract
	for _, s := range []*[]string{&m.Stages, &m.Capabilities} {
		if *s == nil {
			*s = []string{}
		}
	}
	if m.Pages == nil {
		m.Pages = []Page{}
	}
	if m.Widgets == nil {
		m.Widgets = []Widget{}
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(b)
	})
}

// Embedded reports whether the page is shown inside the console's shell: the
// console's proxy sent X-Idnteq-Embed: 1, or the URL has ?embed=1.
func Embedded(r *http.Request) bool {
	return r.Header.Get(EmbedHeader) == "1" || r.URL.Query().Get("embed") == "1"
}

// Prefix is the path prefix the product is served under: "" standalone,
// "/p/<instance>" behind the console's proxy.
func Prefix(r *http.Request) string {
	p := r.Header.Get("X-Forwarded-Prefix")
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\"'<>\\ ") {
		return ""
	}
	return strings.TrimSuffix(p, "/")
}

// Identity is the user the console forwards.
type Identity struct {
	Issuer   string `json:"iss"`
	Audience string `json:"aud"`
	Subject  string `json:"sub"`
	Role     string `json:"role"`
	// ProductRole is the user's role in this product when the console gives
	// one (contract 2). It replaces Role; a product that does not know it
	// ignores the identity.
	ProductRole string `json:"product_role,omitempty"`
	IssuedAt    int64  `json:"iat"`
	Expires     int64  `json:"exp"`
}

const clockSkew = 30 * time.Second

// VerifyIdentity checks an identity token for the instance aud: signature,
// algorithm, issuer, audience, expiry and role.
func VerifyIdentity(secret []byte, aud, token string, now time.Time) (*Identity, error) {
	if len(secret) < 32 {
		return nil, errors.New("identity secret shorter than 32 bytes")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, mac(secret, parts[0]+"."+parts[1])) {
		return nil, errors.New("bad signature")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("bad header")
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(hb, &h) != nil || h.Alg != "HS256" {
		return nil, errors.New("algorithm must be HS256")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("bad payload")
	}
	var id Identity
	if err := json.Unmarshal(pb, &id); err != nil {
		return nil, errors.New("bad payload")
	}
	switch {
	case id.Issuer != Issuer:
		return nil, errors.New("wrong issuer")
	case id.Audience != aud:
		return nil, errors.New("token is for another instance")
	case now.Unix() > id.Expires+int64(clockSkew.Seconds()):
		return nil, errors.New("token expired")
	case id.IssuedAt > now.Add(clockSkew).Unix():
		return nil, errors.New("token from the future")
	case id.Subject == "" || !ValidRole(id.Role):
		return nil, errors.New("no user or role")
	case id.ProductRole != "" && !ValidProductRole(id.ProductRole):
		return nil, errors.New("bad product role")
	}
	return &id, nil
}

// SignIdentity makes an identity token as the console does; productRole may be
// empty. Products use it in tests only.
func SignIdentity(secret []byte, aud, user, role, productRole string, now time.Time) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	b, _ := json.Marshal(Identity{Issuer: Issuer, Audience: aud, Subject: user, Role: role, ProductRole: productRole,
		IssuedAt: now.Unix(), Expires: now.Add(60 * time.Second).Unix()})
	in := h + "." + base64.RawURLEncoding.EncodeToString(b)
	return in + "." + base64.RawURLEncoding.EncodeToString(mac(secret, in))
}

// IdentityFrom returns the console's user of a request, or nil when the
// request carries no valid identity. With an empty secret the header is
// ignored.
func IdentityFrom(r *http.Request, secret []byte, instance string) *Identity {
	t := r.Header.Get(IdentityHeader)
	if t == "" || len(secret) == 0 {
		return nil
	}
	id, err := VerifyIdentity(secret, instance, t, time.Now())
	if err != nil {
		return nil
	}
	return id
}

func mac(secret []byte, s string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(s))
	return m.Sum(nil)
}
