package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/idnteq/go-smsc/internal/idnteq"
)

// Roles of the admin users, the same as in the IDNTEQ console: a viewer
// sees, an operator acts (kicks sessions, pauses queues, blocks numbers), an
// admin changes the configuration and the users.
const (
	RoleViewer   = idnteq.RoleViewer
	RoleOperator = idnteq.RoleOperator
	RoleAdmin    = idnteq.RoleAdmin
)

// RoleBilling is go-smsc's own role (a product role, integration contract
// version 2): it reads the CDRs and nothing else. A local user can have it,
// and the IDNTEQ console can give it as the user's product role.
const RoleBilling = "billing"

// validRole reports whether a local user may have role.
func validRole(role string) bool { return idnteq.ValidRole(role) || role == RoleBilling }

// roleRank orders the three shared roles; billing and anything else rank 0,
// below viewer.
func roleRank(role string) int { return idnteq.RoleRank(role) }

// MinPasswordLength is the least length of an admin password set through the API.
const MinPasswordLength = 10

// AdminUser represents an admin UI user.
type AdminUser struct {
	Username          string    `json:"username"`
	PasswordHash      string    `json:"password_hash,omitempty"` // bcrypt
	Role              string    `json:"role"`                    // viewer, operator or admin
	CreatedAt         time.Time `json:"created_at"`
	MustChange        bool      `json:"must_change"` // must set a new password before anything else
	PasswordChangedAt time.Time `json:"password_changed_at,omitzero"`
}

// AdminUserStore manages admin users and JWT authentication in the store.
type AdminUserStore struct {
	store     *MessageStore
	jwtSecret []byte
}

// NewAdminUserStore creates a new AdminUserStore backed by the given MessageStore.
// If no JWT secret is provided, a random one is generated.
func NewAdminUserStore(store *MessageStore, jwtSecret []byte) *AdminUserStore {
	if len(jwtSecret) == 0 {
		jwtSecret = make([]byte, 32)
		_, _ = rand.Read(jwtSecret)
	}
	return &AdminUserStore{store: store, jwtSecret: jwtSecret}
}

// Create stores a new admin user with a bcrypt-hashed password.
func (us *AdminUserStore) Create(username, password, role string) error {
	return us.CreateUser(username, password, role, false)
}

// CreateUser stores a new admin user. mustChange: the user has to set a new
// password at the first sign-in.
func (us *AdminUserStore) CreateUser(username, password, role string, mustChange bool) error {
	if username == "" || strings.ContainsAny(username, "/:\x00 ") {
		return fmt.Errorf("username required, without spaces, slashes or colons")
	}
	if !validRole(role) {
		return fmt.Errorf("role must be viewer, operator, admin or billing")
	}
	if u, _ := us.Get(username); u != nil {
		return fmt.Errorf("user %q exists", username)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 10)
	if err != nil {
		return fmt.Errorf("bcrypt hash: %w", err)
	}
	now := time.Now()
	return us.store.SetJSON("user:"+username, &AdminUser{
		Username:          username,
		PasswordHash:      string(hash),
		Role:              role,
		CreatedAt:         now,
		MustChange:        mustChange,
		PasswordChangedAt: now.Truncate(time.Second),
	})
}

// Get returns the user, or nil when there is none.
func (us *AdminUserStore) Get(username string) (*AdminUser, error) {
	var u AdminUser
	if err := us.store.GetJSON("user:"+username, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

func (us *AdminUserStore) put(u *AdminUser) error { return us.store.SetJSON("user:"+u.Username, u) }

// Authenticate checks the username/password and returns a JWT token on
// success. A user who must change the password gets a token that allows only
// that (scope "password").
func (us *AdminUserStore) Authenticate(username, password string) (string, error) {
	user, err := us.Get(username)
	if err != nil {
		// Spend the same time as for a wrong password.
		_ = bcrypt.CompareHashAndPassword(dummyHash(), []byte(password))
		return "", fmt.Errorf("invalid credentials")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		return "", fmt.Errorf("invalid credentials")
	}
	return us.issue(user)
}

// dummyHash is compared against when there is no such user, so that a wrong
// name takes as long as a wrong password.
var dummyHash = sync.OnceValue(func() []byte {
	h, _ := bcrypt.GenerateFromPassword([]byte("no such user"), 10)
	return h
})

// issue makes the token of a user who has just proved who they are.
func (us *AdminUserStore) issue(u *AdminUser) (string, error) {
	scope := ""
	if u.MustChange {
		scope = scopePassword
	}
	return us.sign(jwtClaims{Sub: u.Username, Role: u.Role, Scope: scope}, time.Now())
}

// scopePassword: the token only allows setting a new password.
const scopePassword = "password"

// tokenTTL is how long a sign-in lasts.
const tokenTTL = 24 * time.Hour

// jwtClaims are the payload claims for the JWT.
type jwtClaims struct {
	Sub   string `json:"sub"`
	Role  string `json:"role"`
	Exp   int64  `json:"exp"`
	Iat   int64  `json:"iat"`
	Scope string `json:"scope,omitempty"`
}

// generateJWT creates a full HS256 token for username.
func (us *AdminUserStore) generateJWT(username, role string) (string, error) {
	return us.generateJWTWithTime(username, role, time.Now())
}

// generateJWTWithTime creates a full HS256 token issued at now (for tests).
func (us *AdminUserStore) generateJWTWithTime(username, role string, now time.Time) (string, error) {
	return us.sign(jwtClaims{Sub: username, Role: role}, now)
}

func (us *AdminUserStore) sign(c jwtClaims, now time.Time) (string, error) {
	c.Iat = now.Unix()
	c.Exp = now.Add(tokenTTL).Unix()
	claimsJSON, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	in := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	m := hmac.New(sha256.New, us.jwtSecret)
	m.Write([]byte(in))
	return in + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)), nil
}

// ValidateJWT verifies a token and returns its user.
func (us *AdminUserStore) ValidateJWT(token string) (*AdminUser, error) {
	u, _, err := us.validate(token)
	return u, err
}

// validate verifies a token: signature, algorithm, expiry, that the user
// still exists and that the token is newer than the user's last password
// change.
func (us *AdminUserStore) validate(token string) (*AdminUser, *jwtClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, nil, fmt.Errorf("invalid token format")
	}
	m := hmac.New(sha256.New, us.jwtSecret)
	m.Write([]byte(parts[0] + "." + parts[1]))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(m.Sum(nil), sig) {
		return nil, nil, fmt.Errorf("invalid signature")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, nil, fmt.Errorf("decode header: %w", err)
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(hb, &h) != nil || h.Alg != "HS256" {
		return nil, nil, fmt.Errorf("algorithm must be HS256")
	}
	cb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, nil, fmt.Errorf("decode claims: %w", err)
	}
	var c jwtClaims
	if err := json.Unmarshal(cb, &c); err != nil {
		return nil, nil, fmt.Errorf("unmarshal claims: %w", err)
	}
	if time.Now().Unix() > c.Exp {
		return nil, nil, fmt.Errorf("token expired")
	}
	user, err := us.Get(c.Sub)
	if err != nil {
		return nil, nil, fmt.Errorf("user no longer exists")
	}
	if c.Iat < user.PasswordChangedAt.Unix() {
		return nil, nil, fmt.Errorf("the password was changed after this sign-in")
	}
	return user, &c, nil
}

// ChangePassword sets a new password after checking the old one, clears
// MustChange and returns a full token.
// ErrWrongPassword: the current password given to ChangePassword is wrong.
var ErrWrongPassword = errors.New("the current password is wrong")

func (us *AdminUserStore) ChangePassword(username, oldPass, newPass string) error {
	user, err := us.Get(username)
	if err != nil {
		return fmt.Errorf("user not found")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(oldPass)); err != nil {
		return ErrWrongPassword
	}
	return us.setPassword(user, newPass, false)
}

// ResetPassword sets a password without the old one (an admin for another
// user); the user must change it at the next sign-in.
func (us *AdminUserStore) ResetPassword(username, newPass string) error {
	user, err := us.Get(username)
	if err != nil {
		return fmt.Errorf("user not found")
	}
	return us.setPassword(user, newPass, true)
}

func (us *AdminUserStore) setPassword(u *AdminUser, pass string, mustChange bool) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), 10)
	if err != nil {
		return fmt.Errorf("bcrypt hash: %w", err)
	}
	u.PasswordHash = string(hash)
	u.MustChange = mustChange
	// Tokens issued before this second stop working.
	u.PasswordChangedAt = time.Now().Truncate(time.Second)
	return us.put(u)
}

// Update changes the role and the must-change flag of a user (nil: unchanged).
func (us *AdminUserStore) Update(username string, role *string, mustChange *bool) (before, after AdminUser, err error) {
	u, err := us.Get(username)
	if err != nil {
		return before, after, fmt.Errorf("user not found")
	}
	before = *u
	if role != nil {
		if !validRole(*role) {
			return before, after, fmt.Errorf("role must be viewer, operator, admin or billing")
		}
		u.Role = *role
	}
	if mustChange != nil {
		u.MustChange = *mustChange
	}
	if err := us.put(u); err != nil {
		return before, after, err
	}
	return before, *u, nil
}

// Delete removes an admin user.
func (us *AdminUserStore) Delete(username string) error {
	if _, err := us.Get(username); err != nil {
		return fmt.Errorf("user not found")
	}
	return us.store.DeleteKey("user:" + username)
}

// List returns all admin users with password hashes cleared.
func (us *AdminUserStore) List() ([]*AdminUser, error) {
	users := []*AdminUser{}
	err := us.store.ScanPrefix("user:", func(key string, data []byte) error {
		var u AdminUser
		if err := json.Unmarshal(data, &u); err != nil {
			return nil // skip malformed
		}
		u.PasswordHash = ""
		users = append(users, &u)
		return nil
	})
	return users, err
}

// admins counts the users with the admin role.
func (us *AdminUserStore) admins() int {
	list, _ := us.List()
	n := 0
	for _, u := range list {
		if u.Role == RoleAdmin {
			n++
		}
	}
	return n
}

// Bootstrap creates a default admin user if no users exist.
func (us *AdminUserStore) Bootstrap() error {
	var exists bool
	err := us.store.ScanPrefix("user:", func(key string, data []byte) error {
		exists = true
		return nil
	})
	if err != nil || exists {
		return err
	}
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	defaultPassword := hex.EncodeToString(b)
	if err := us.CreateUser("admin", defaultPassword, RoleAdmin, true); err != nil {
		return err
	}
	log.Printf("WARNING: Default admin user created — password: %s (change it at the first sign-in)", defaultPassword)
	return nil
}

// ---- who is calling ----

// Ways a request is signed in.
const (
	ViaLocal   = "local"   // the browser session cookie
	ViaToken   = "token"   // Authorization: Bearer
	ViaConsole = "console" // the IDNTEQ console's identity header
)

// SessionCookie is the name of the browser session cookie.
const SessionCookie = "smscgw_session"

// Principal is who a request is made by.
type Principal struct {
	User  string
	Role  string
	Via   string
	Scope string     // scopePassword: may only set a new password
	Local *AdminUser // the local user, nil for a console user
}

const principalKey contextKey = "adminPrincipal"

// GetPrincipal returns who made the request, nil when nobody is signed in.
func GetPrincipal(r *http.Request) *Principal {
	p, _ := r.Context().Value(principalKey).(*Principal)
	return p
}

// GetAdminUser returns the local admin user of the request, nil for none or a
// console user.
func GetAdminUser(r *http.Request) *AdminUser {
	if p := GetPrincipal(r); p != nil {
		return p.Local
	}
	return nil
}

// Authenticator finds the principal of a request: the console's identity
// header when it is configured and valid, else a bearer token, else the
// session cookie.
type Authenticator struct {
	Users *AdminUserStore
	// Instance and IdentitySecret: trust X-Idnteq-Identity tokens for this
	// instance signed with this key. No key: the header is ignored.
	Instance       string
	IdentitySecret []byte
}

// errNoAuth: the request carries no credentials at all.
var errNoAuth = errors.New("unauthorized")

// Principal returns who made the request. A console identity with a product
// role go-smsc does not know is ignored (contract section 5).
func (a *Authenticator) Principal(r *http.Request) (*Principal, error) {
	if id := idnteq.IdentityFrom(r, a.IdentitySecret, a.Instance); id != nil {
		switch id.ProductRole {
		case "":
			return &Principal{User: id.Subject, Role: id.Role, Via: ViaConsole}, nil
		case RoleBilling:
			return &Principal{User: id.Subject, Role: RoleBilling, Via: ViaConsole}, nil
		}
	}
	via, token := ViaToken, ""
	if h := r.Header.Get("Authorization"); h != "" {
		if !strings.HasPrefix(h, "Bearer ") {
			return nil, errNoAuth
		}
		token = strings.TrimPrefix(h, "Bearer ")
	} else if c, err := r.Cookie(SessionCookie); err == nil && c.Value != "" {
		via, token = ViaLocal, c.Value
	} else {
		return nil, errNoAuth
	}
	user, claims, err := a.Users.validate(token)
	if err != nil {
		return nil, fmt.Errorf("invalid or expired token")
	}
	scope := claims.Scope
	if user.MustChange {
		scope = scopePassword // also when an admin asked for it after the sign-in
	}
	return &Principal{User: user.Username, Role: user.Role, Via: via, Scope: scope, Local: user}, nil
}

// Middleware puts the principal in the request context, or answers 401.
// A token with the password scope reaches only the calls that set a new
// password, GET /admin/api/me and logout.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := a.Principal(r)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		if p.Scope == scopePassword && !passwordScopeAllows(r, p.User) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "password change required"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	})
}

func passwordScopeAllows(r *http.Request, user string) bool {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/admin/api/me":
		return true
	case r.Method == http.MethodPost && r.URL.Path == "/admin/api/logout":
		return true
	case r.Method == http.MethodPut && r.URL.Path == "/admin/api/users/"+user+"/password":
		return true
	}
	return false
}

// Require answers 403 unless the principal has at least role, or one of the
// product roles also.
func Require(role string, next http.Handler, also ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed(GetPrincipal(r), role, also) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "needs the " + role + " role"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allowed reports whether p has at least role, or one of the product roles also.
func allowed(p *Principal, role string, also []string) bool {
	if p == nil {
		return false
	}
	return roleRank(p.Role) >= idnteq.RoleRank(role) || slices.Contains(also, p.Role)
}

// AdminAuthMiddleware signs requests in with a bearer token or the session
// cookie (no console identity).
func AdminAuthMiddleware(us *AdminUserStore) func(http.Handler) http.Handler {
	return (&Authenticator{Users: us}).Middleware
}

// sessionCookie is the cookie that carries token (empty token: clears it).
func sessionCookie(r *http.Request, token string) *http.Cookie {
	c := &http.Cookie{
		Name:     SessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		MaxAge:   int(tokenTTL.Seconds()),
	}
	if token == "" {
		c.MaxAge = -1
	}
	return c
}

// remoteIP is the address of the client (the proxy's, behind one).
func remoteIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip
	}
	return net.IPv4zero
}
