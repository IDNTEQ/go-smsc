package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
)

// maxBodyBytes is the largest request body the admin and REST APIs read.
const maxBodyBytes = 1 << 20

// AdminAPI provides HTTP handlers for gateway management.
type AdminAPI struct {
	router          *Router
	poolManager     *PoolManager
	routeConfig     *RouteConfigStore
	keyStore        *APIKeyStore
	userStore       *AdminUserStore
	connConfigStore *ConnectionConfigStore
	metrics         *Metrics
	server          *Server
	logger          *zap.Logger
	deviceStore     *DeviceStore
	deviceGW        *DeviceGateway
	fiveG           *FiveG

	auth    *Authenticator
	audit   *AuditLog
	limiter *authLimiter
	events  *EventLog
	live    *liveFeed
	lab     bool
}

// NewAdminAPI creates a new AdminAPI.
func NewAdminAPI(
	router *Router,
	poolManager *PoolManager,
	routeConfig *RouteConfigStore,
	keyStore *APIKeyStore,
	userStore *AdminUserStore,
	connConfigStore *ConnectionConfigStore,
	metrics *Metrics,
	server *Server,
	logger *zap.Logger,
) *AdminAPI {
	a := &AdminAPI{
		router:          router,
		poolManager:     poolManager,
		routeConfig:     routeConfig,
		keyStore:        keyStore,
		userStore:       userStore,
		connConfigStore: connConfigStore,
		metrics:         metrics,
		server:          server,
		logger:          logger,
		auth:            &Authenticator{Users: userStore},
		audit:           NewAuditLog(router.store),
		limiter:         newAuthLimiter(10, 500, time.Minute),
		events:          NewEventLog(),
	}
	if server != nil {
		a.events = server.Events
	}
	a.live = newLiveFeed(a)
	return a
}

// SetIdentity names this instance and, with a key of 32 bytes or more,
// trusts the IDNTEQ console's identity header signed with it.
func (a *AdminAPI) SetIdentity(instance string, secret []byte) {
	a.auth.Instance = instance
	a.auth.IdentitySecret = secret
}

// SetMode sets the mode the pages show: "lab" or "production".
func (a *AdminAPI) SetMode(mode string) { a.lab = mode == "lab" }

func (a *AdminAPI) mode() string {
	if a.lab {
		return "lab"
	}
	return "production"
}

// Audit is the audit log of admin changes.
func (a *AdminAPI) Audit() *AuditLog { return a.audit }

// handle mounts h at pattern for the least role (or one of the product roles
// also), signed in, with the body limit.
func (a *AdminAPI) handle(mux *http.ServeMux, pattern, role string, h http.HandlerFunc, also ...string) {
	if store := a.router.store; store != nil && !strings.HasPrefix(pattern, "GET ") {
		change := h
		h = func(w http.ResponseWriter, r *http.Request) { // not while settings are read again
			store.settingsMu.RLock()
			defer store.settingsMu.RUnlock()
			change(w, r)
		}
	}
	mux.Handle(pattern, limitBody(a.auth.Middleware(Require(role, h, also...))))
}

// limitBody caps the request body at maxBodyBytes.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// decodeJSON reads the request body into v; it answers the error itself
// and returns false when the body is too large or not valid JSON.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(r.Body).Decode(v)
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
	} else {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
	}
	return false
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// record writes an audit entry for the principal of r.
func (a *AdminAPI) record(r *http.Request, action, target string, detail []string) {
	e := AuditEntry{Action: action, Target: target, Detail: detail, Remote: remoteIP(r).String()}
	if p := GetPrincipal(r); p != nil {
		e.User, e.Role, e.Via = p.User, p.Role, p.Via
	}
	if err := a.audit.Add(e); err != nil {
		a.logger.Error("cannot write the audit log", zap.String("action", action), zap.Error(err))
	}
}

// RegisterRoutes mounts admin API endpoints on the given mux.
func (a *AdminAPI) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("POST /admin/api/login", limitBody(http.HandlerFunc(a.handleLogin)))
	mux.HandleFunc("POST /admin/api/logout", a.handleLogout)

	v, o, ad, bill := RoleViewer, RoleOperator, RoleAdmin, RoleBilling
	a.handle(mux, "GET /admin/api/me", v, a.handleMe, bill)
	a.handle(mux, "GET /admin/api/stats", v, a.handleStats)
	a.handle(mux, "GET /admin/api/live", v, a.live.serve)
	a.handle(mux, "GET /admin/api/5g", v, a.handleFiveG)
	a.handle(mux, "GET /admin/api/audit", v, a.handleAudit)

	// Sessions
	a.handle(mux, "GET /admin/api/connections", v, a.handleConnections)
	a.handle(mux, "GET /admin/api/connections/{id}", v, a.handleConnectionDetail)
	a.handle(mux, "DELETE /admin/api/connections/{id}", o, a.handleKick)

	// Queues
	a.handle(mux, "GET /admin/api/queues", v, a.handleQueues)
	a.handle(mux, "POST /admin/api/queues/{account}/pause", o, a.handlePause)
	a.handle(mux, "POST /admin/api/queues/{account}/resume", o, a.handleResume)
	a.handle(mux, "POST /admin/api/queues/{account}/purge", o, a.handlePurge)

	// MT routes
	a.handle(mux, "GET /admin/api/routes/mt", v, a.handleListMTRoutes)
	a.handle(mux, "GET /admin/api/routes/mt/resolve", v, a.handleResolveMT)
	a.handle(mux, "POST /admin/api/routes/mt", ad, a.handleCreateMTRoute)
	a.handle(mux, "PUT /admin/api/routes/mt/{prefix}", ad, a.handleUpdateMTRoute)
	a.handle(mux, "DELETE /admin/api/routes/mt/{prefix}", ad, a.handleDeleteMTRoute)

	// MO routes
	a.handle(mux, "GET /admin/api/routes/mo", v, a.handleListMORoutes)
	a.handle(mux, "POST /admin/api/routes/mo", ad, a.handleCreateMORoute)
	a.handle(mux, "PUT /admin/api/routes/mo/{id}", ad, a.handleUpdateMORoute)
	a.handle(mux, "DELETE /admin/api/routes/mo/{id}", ad, a.handleDeleteMORoute)

	// Pools
	a.handle(mux, "GET /admin/api/pools", v, a.handleListPools)
	a.handle(mux, "GET /admin/api/pools/{name}", v, a.handleGetPool)
	a.handle(mux, "POST /admin/api/pools", ad, a.handleCreatePool)
	a.handle(mux, "PUT /admin/api/pools/{name}", ad, a.handleUpdatePool)
	a.handle(mux, "DELETE /admin/api/pools/{name}", ad, a.handleDeletePool)

	// API keys
	a.handle(mux, "GET /admin/api/apikeys", ad, a.handleListAPIKeys)
	a.handle(mux, "POST /admin/api/apikeys", ad, a.handleCreateAPIKey)
	a.handle(mux, "DELETE /admin/api/apikeys/{id}", ad, a.handleDeleteAPIKey)

	// Users
	a.handle(mux, "GET /admin/api/users", ad, a.handleListUsers)
	a.handle(mux, "POST /admin/api/users", ad, a.handleCreateUser)
	a.handle(mux, "PUT /admin/api/users/{username}", ad, a.handleUpdateUser)
	a.handle(mux, "DELETE /admin/api/users/{username}", ad, a.handleDeleteUser)
	a.handle(mux, "PUT /admin/api/users/{username}/password", v, a.handleChangePassword, bill)

	// Client accounts
	a.handle(mux, "GET /admin/api/connconfigs", v, a.handleListConnConfigs)
	a.handle(mux, "GET /admin/api/connconfigs/{system_id}", v, a.handleGetConnConfig)
	a.handle(mux, "POST /admin/api/connconfigs", ad, a.handleCreateConnConfig)
	a.handle(mux, "PUT /admin/api/connconfigs/{system_id}", ad, a.handleUpdateConnConfig)
	a.handle(mux, "DELETE /admin/api/connconfigs/{system_id}", ad, a.handleDeleteConnConfig)

	// Message log
	a.handle(mux, "GET /admin/api/messages", v, a.handleListMessages)

	// Devices (handset apps of the device gateway)
	a.handle(mux, "GET /admin/api/devices", v, a.handleListDevices)
	a.handle(mux, "POST /admin/api/devices", ad, a.handleCreateDevice)
	a.handle(mux, "DELETE /admin/api/devices/{id}", ad, a.handleRevokeDevice)

	// Filters: blocked numbers, sender ID and keyword rules
	a.handle(mux, "GET /admin/api/filters", v, a.handleFilterSummary)
	a.handle(mux, "GET /admin/api/filters/numbers", v, a.handleListNumbers)
	a.handle(mux, "POST /admin/api/filters/numbers", o, a.handleAddNumbers)
	a.handle(mux, "DELETE /admin/api/filters/numbers/{number}", o, a.handleRemoveNumber)
	a.handle(mux, "POST /admin/api/filters/check", v, a.handleFilterCheck)
	for _, kind := range []string{"senders", "keywords"} {
		a.handle(mux, "GET /admin/api/filters/"+kind, v, a.handleListRules)
		a.handle(mux, "POST /admin/api/filters/"+kind, ad, a.handleCreateRule)
		a.handle(mux, "PUT /admin/api/filters/"+kind+"/{id}", ad, a.handleUpdateRule)
		a.handle(mux, "DELETE /admin/api/filters/"+kind+"/{id}", ad, a.handleDeleteRule)
	}

	// Configuration export and import
	a.handle(mux, "GET /admin/api/config/export", ad, a.handleConfigExport)
	a.handle(mux, "POST /admin/api/config/preview", ad, a.handleConfigPreview)
	a.handle(mux, "POST /admin/api/config/apply", ad, a.handleConfigApply)

	// CDRs for billing, and the settings
	a.handle(mux, "GET /admin/api/cdrs", v, a.handleListCDRs, bill)
	a.handle(mux, "GET /admin/api/cdrs/summary", v, a.handleCDRSummary, bill)
	a.handle(mux, "GET /admin/api/cdrs/export", v, a.handleCDRExport, bill)
	a.handle(mux, "GET /admin/api/settings", v, a.handleGetSettings, bill)
	a.handle(mux, "PUT /admin/api/settings", ad, a.handleUpdateSettings)
}

// --- Sign-in ---

func (a *AdminAPI) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := remoteIP(r)
	if a.limiter.blocked(ip, time.Now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed sign-ins; try again in a minute"})
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	token, err := a.userStore.Authenticate(req.Username, req.Password)
	if err != nil {
		a.limiter.failed(ip, time.Now())
		a.metrics.AdminLoginTotal.WithLabelValues("failed").Inc()
		_ = a.audit.Add(AuditEntry{User: req.Username, Action: "login.failed", Remote: ip.String()})
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}
	user, err := a.userStore.Get(req.Username)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.metrics.AdminLoginTotal.WithLabelValues("success").Inc()
	_ = a.audit.Add(AuditEntry{User: user.Username, Role: user.Role, Via: ViaLocal, Action: "login", Remote: ip.String()})
	http.SetCookie(w, sessionCookie(r, token))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token, "user": user.Username, "role": user.Role, "must_change": user.MustChange,
	})
}

func (a *AdminAPI) handleLogout(w http.ResponseWriter, r *http.Request) {
	if p, err := a.auth.Principal(r); err == nil && p.Via != ViaConsole {
		_ = a.audit.Add(AuditEntry{User: p.User, Role: p.Role, Via: p.Via, Action: "logout", Remote: remoteIP(r).String()})
	}
	http.SetCookie(w, sessionCookie(r, ""))
	w.WriteHeader(http.StatusNoContent)
}

func (a *AdminAPI) handleMe(w http.ResponseWriter, r *http.Request) {
	p := GetPrincipal(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":        p.User,
		"role":        p.Role,
		"via":         p.Via,
		"must_change": p.Scope == scopePassword,
		"instance":    a.auth.Instance,
		"version":     Version,
		"mode":        a.mode(),
		"fiveg":       a.fiveG != nil,
	})
}

// --- Stats ---

func (a *AdminAPI) handleStats(w http.ResponseWriter, r *http.Request) {
	totals := instanceTotals{a.router.TotalSubmits(), a.router.TotalDLRs(), a.router.TotalMO(), a.router.TotalForwarded(), a.router.TotalThrottled()}
	connections := a.connectionCount()
	for _, st := range a.live.others() {
		totals.add(st.Totals)
		connections += len(st.Sessions)
	}
	stats := map[string]any{
		"version":          Version,
		"pools":            a.healthOfAll(),
		"connections":      connections,
		"total_submits":    totals.Submits,
		"total_dlrs":       totals.DLRs,
		"total_mo":         totals.MO,
		"total_forwarded":  totals.Forwarded,
		"total_throttled":  totals.Throttled,
		"affinity_size":    a.router.AffinitySize(),
		"correlation_size": a.router.CorrelationSize(),
		"submit_retries":   a.router.SubmitRetryCount(),
		"pool_names":       a.poolManager.Names(),
		"setup":            a.router.MissingSetup(),
	}
	if a.router.store != nil {
		stats["store_size"] = a.router.store.MessageCount()
		stats["retry_queue"] = a.router.store.PendingRetryCount()
		stats["message_log_size"] = a.router.store.MessageLogCount()
	}
	writeJSON(w, http.StatusOK, stats)
}

func (a *AdminAPI) connectionCount() int {
	if a.server == nil {
		return 0
	}
	return a.server.ConnectionCount()
}

// --- Audit ---

func (a *AdminAPI) handleAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	entries, next, err := a.audit.List(AuditQuery{Before: q.Get("before"), User: q.Get("user"), Text: q.Get("q"), Limit: limit})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "next": next})
}

// --- Sessions ---

func (a *AdminAPI) handleConnections(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.sessionsOfAll())
}

func (a *AdminAPI) handleConnectionDetail(w http.ResponseWriter, r *http.Request) {
	if a.server == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	detail := a.server.GetConnectionDetail(r.PathValue("id"))
	for _, c := range a.sessionsOfAll() {
		if c.ID != r.PathValue("id") || c.Instance == "" || c.Instance == a.router.store.instance {
			continue
		}
		if detail == nil {
			detail = &ConnectionDetail{ConnectionInfo: c}
			continue
		}
		detail.InFlight += c.InFlight
		detail.TotalSubmits += c.TotalSubmits
		detail.CurrentTPS += c.CurrentTPS
	}
	if detail == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (a *AdminAPI) handleKick(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if a.server == nil || a.server.Kick(id) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no session of " + id + " is bound"})
		return
	}
	a.events.Add(EventWarn, id+" session closed by "+GetPrincipal(r).User)
	a.record(r, "session.kick", id, nil)
	writeJSON(w, http.StatusOK, map[string]int{"closed": 1})
}

// --- Queues ---

func (a *AdminAPI) handleQueues(w http.ResponseWriter, r *http.Request) {
	accounts := []AccountQueue{}
	if a.router.store != nil {
		accounts = a.router.store.AccountQueues()
	}
	t := AccountQueue{Account: "total"}
	for _, q := range accounts {
		t.Ready += q.Ready
		t.Retry += q.Retry
		t.Coverage += q.Coverage
		t.Receipts += q.Receipts
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts, "totals": t})
}

func (a *AdminAPI) setPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	acct := r.PathValue("account")
	if a.router.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no store"})
		return
	}
	if err := a.router.store.SetPaused(acct, paused); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	action, word := "queue.resume", "resumed"
	if paused {
		action, word = "queue.pause", "paused"
	}
	a.events.Add(EventInfo, "queue of "+acct+" "+word+" by "+GetPrincipal(r).User)
	a.record(r, action, acct, nil)
	writeJSON(w, http.StatusOK, map[string]any{"account": acct, "paused": paused})
}

func (a *AdminAPI) handlePause(w http.ResponseWriter, r *http.Request)  { a.setPaused(w, r, true) }
func (a *AdminAPI) handleResume(w http.ResponseWriter, r *http.Request) { a.setPaused(w, r, false) }

func (a *AdminAPI) handlePurge(w http.ResponseWriter, r *http.Request) {
	acct := r.PathValue("account")
	n, err := a.router.PurgeQueue(acct)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.events.Add(EventWarn, "queue of "+acct+" purged by "+GetPrincipal(r).User+" · "+strconv.Itoa(n)+" messages")
	a.record(r, "queue.purge", acct, []string{"messages: " + strconv.Itoa(n)})
	writeJSON(w, http.StatusOK, map[string]int{"purged": n})
}

// --- MT routes ---

func (a *AdminAPI) handleListMTRoutes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.router.mtRoutes.ListRoutes())
}

// validMTRoute checks a route against the strategies and the pools there are.
func (a *AdminAPI) validMTRoute(route *MTRoute) error {
	known := map[string]bool{}
	for _, n := range a.poolManager.Names() {
		known[n] = true
	}
	return validRoute(route, known)
}

func (a *AdminAPI) handleCreateMTRoute(w http.ResponseWriter, r *http.Request) {
	var route MTRoute
	if !decodeJSON(w, r, &route) {
		return
	}
	if err := a.validMTRoute(&route); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := a.routeConfig.SaveMTRoute(&route); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.router.mtRoutes.AddRoute(&route)
	a.record(r, "route.mt.create", route.Prefix, auditDiff(nil, &route))
	writeJSON(w, http.StatusCreated, &route)
}

func (a *AdminAPI) findMTRoute(prefix string) *MTRoute {
	for _, rt := range a.router.mtRoutes.ListRoutes() {
		if rt.Prefix == prefix {
			return rt
		}
	}
	return nil
}

func (a *AdminAPI) handleUpdateMTRoute(w http.ResponseWriter, r *http.Request) {
	prefix := r.PathValue("prefix")
	old := a.findMTRoute(prefix)
	if old == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no MT route for " + prefix})
		return
	}
	var route MTRoute
	if !decodeJSON(w, r, &route) {
		return
	}
	if route.Prefix == "" {
		route.Prefix = prefix
	}
	if err := a.validMTRoute(&route); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if route.Prefix != prefix && a.findMTRoute(route.Prefix) != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a route for " + route.Prefix + " exists"})
		return
	}
	if err := a.routeConfig.SaveMTRoute(&route); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if route.Prefix != prefix {
		_ = a.routeConfig.DeleteMTRoute(prefix)
		a.router.mtRoutes.RemoveRoute(prefix)
	}
	a.router.mtRoutes.AddRoute(&route)
	a.record(r, "route.mt.update", prefix, auditDiff(old, &route))
	writeJSON(w, http.StatusOK, &route)
}

func (a *AdminAPI) handleDeleteMTRoute(w http.ResponseWriter, r *http.Request) {
	prefix := r.PathValue("prefix")
	if !a.router.mtRoutes.RemoveRoute(prefix) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no MT route for " + prefix})
		return
	}
	_ = a.routeConfig.DeleteMTRoute(prefix)
	a.record(r, "route.mt.delete", prefix, nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleResolveMT answers which route and pool a number would take now.
func (a *AdminAPI) handleResolveMT(w http.ResponseWriter, r *http.Request) {
	msisdn := strings.TrimSpace(r.URL.Query().Get("msisdn"))
	if msisdn == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "msisdn required"})
		return
	}
	out := map[string]any{"msisdn": msisdn, "route": nil, "strategy": "", "pools": []string{}, "pool": ""}
	if route := a.router.mtRoutes.Match(msisdn); route != nil {
		out["route"] = route.Prefix
		out["strategy"] = route.Strategy
		pools := make([]string, 0, len(route.Pools))
		for _, p := range route.Pools {
			pools = append(pools, p.Name)
		}
		out["pools"] = pools
		if _, name, err := a.router.mtRoutes.Resolve(msisdn, a.poolManager); err == nil {
			out["pool"] = name
		} else {
			out["error"] = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// --- MO routes ---

func (a *AdminAPI) handleListMORoutes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.router.moRoutes.ListRoutes())
}

// validMORoute checks a route; an http target's callback URL must be allowed
// by the callback policy (GW_CALLBACK_ALLOW).
func (a *AdminAPI) validMORoute(ctx context.Context, route *MORoute) error {
	if route.DestPattern == "" {
		return errors.New("dest_pattern required")
	}
	if strings.Contains(route.DestPattern, ":") || strings.Contains(route.SourcePrefix, ":") {
		return errors.New("patterns cannot contain a colon")
	}
	switch route.Target.Type {
	case "smpp":
		if route.Target.ConnID == "" {
			return errors.New("an smpp target needs conn_id (the client account)")
		}
	case "http":
		if err := a.router.callbacks.CheckURL(ctx, route.Target.CallbackURL); err != nil {
			return errors.New("callback_url: " + err.Error())
		}
	default:
		return errors.New("target type must be smpp or http")
	}
	return nil
}

// moRouteID splits "dest:source" (source may be empty).
func moRouteID(id string) (dest, source string) {
	dest, source, _ = strings.Cut(id, ":")
	return dest, source
}

func (a *AdminAPI) findMORoute(dest, source string) *MORoute {
	for _, rt := range a.router.moRoutes.ListRoutes() {
		if rt.DestPattern == dest && rt.SourcePrefix == source {
			return rt
		}
	}
	return nil
}

func (a *AdminAPI) handleCreateMORoute(w http.ResponseWriter, r *http.Request) {
	var route MORoute
	if !decodeJSON(w, r, &route) {
		return
	}
	if err := a.validMORoute(r.Context(), &route); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := a.routeConfig.SaveMORoute(&route); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.router.moRoutes.AddRoute(&route)
	a.record(r, "route.mo.create", route.DestPattern+":"+route.SourcePrefix, auditDiff(nil, &route))
	writeJSON(w, http.StatusCreated, &route)
}

func (a *AdminAPI) handleUpdateMORoute(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dest, source := moRouteID(id)
	old := a.findMORoute(dest, source)
	if old == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no MO route " + id})
		return
	}
	var route MORoute
	if !decodeJSON(w, r, &route) {
		return
	}
	if err := a.validMORoute(r.Context(), &route); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	moved := route.DestPattern != dest || route.SourcePrefix != source
	if moved && a.findMORoute(route.DestPattern, route.SourcePrefix) != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "that MO route exists"})
		return
	}
	if err := a.routeConfig.SaveMORoute(&route); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if moved {
		_ = a.routeConfig.DeleteMORoute(dest, source)
	}
	a.router.moRoutes.RemoveRoute(dest, source)
	a.router.moRoutes.AddRoute(&route)
	a.record(r, "route.mo.update", id, auditDiff(old, &route))
	writeJSON(w, http.StatusOK, &route)
}

func (a *AdminAPI) handleDeleteMORoute(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dest, source := moRouteID(id)
	if !a.router.moRoutes.RemoveRoute(dest, source) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no MO route " + id})
		return
	}
	_ = a.routeConfig.DeleteMORoute(dest, source)
	a.record(r, "route.mo.delete", id, nil)
	w.WriteHeader(http.StatusNoContent)
}

// --- Pools ---

func (a *AdminAPI) handleListPools(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.poolsOfAll())
}

func (a *AdminAPI) handleGetPool(w http.ResponseWriter, r *http.Request) {
	cfg := a.poolManager.GetConfig(r.PathValue("name"))
	if cfg == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "pool not found"})
		return
	}
	writeJSON(w, http.StatusOK, cfg.View())
}

// connectCtx bounds how long connecting a pool from the admin API may take;
// the pool outlives the request.
func connectCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
}

func (a *AdminAPI) handleCreatePool(w http.ResponseWriter, r *http.Request) {
	var cfg SouthboundPoolConfig
	if !decodeJSON(w, r, &cfg) {
		return
	}
	if err := cfg.checkAgreed(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := connectCtx(r)
	defer cancel()
	if err := a.poolManager.Add(ctx, &cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := a.routeConfig.SavePoolConfig(&cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.record(r, "pool.create", cfg.Name, auditDiff(nil, &cfg))
	writeJSON(w, http.StatusCreated, cfg.View())
}

func (a *AdminAPI) handleUpdatePool(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	old := a.poolManager.GetConfig(name)
	if old == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "pool not found"})
		return
	}
	var cfg SouthboundPoolConfig
	if !decodeJSON(w, r, &cfg) {
		return
	}
	if cfg.Name != "" && cfg.Name != name {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a pool cannot be renamed; create a new one"})
		return
	}
	cfg.Name = name
	if err := cfg.checkAgreed(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if cfg.Password == "" && cfg.PasswordEnv == "" {
		cfg.Password = old.Password
	}
	before := *old
	ctx, cancel := connectCtx(r)
	defer cancel()
	if err := a.poolManager.Replace(ctx, &cfg); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error() + "; the pool keeps its old settings"})
		return
	}
	if err := a.routeConfig.SavePoolConfig(&cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.record(r, "pool.update", name, auditDiff(&before, &cfg))
	writeJSON(w, http.StatusOK, cfg.View())
}

func (a *AdminAPI) handleDeletePool(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := a.poolManager.Remove(name); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	_ = a.routeConfig.DeletePoolConfig(name)
	a.record(r, "pool.delete", name, nil)
	w.WriteHeader(http.StatusNoContent)
}

// --- API keys ---

func (a *AdminAPI) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	keys, _ := a.keyStore.List()
	if keys == nil {
		keys = []*APIKey{}
	}
	writeJSON(w, http.StatusOK, keys)
}

func (a *AdminAPI) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label     string `json:"label"`
		RateLimit int    `json:"rate_limit"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.RateLimit < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rate_limit cannot be negative"})
		return
	}
	key, id, err := a.keyStore.CreateKey(req.Label, req.RateLimit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.record(r, "apikey.create", id, []string{"label: " + req.Label, "rate_limit: " + strconv.Itoa(req.RateLimit)})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]string{"key": key, "id": id, "label": req.Label})
}

func (a *AdminAPI) handleDeleteAPIKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.keyStore.Revoke(id); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	a.record(r, "apikey.revoke", id, nil)
	w.WriteHeader(http.StatusNoContent)
}

// --- Users ---

func (a *AdminAPI) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := a.userStore.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, users)
}

func (a *AdminAPI) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		Role       string `json:"role"`
		MustChange *bool  `json:"must_change"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Password) < MinPasswordLength {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the password needs at least 10 characters"})
		return
	}
	must := req.MustChange == nil || *req.MustChange
	if err := a.userStore.CreateUser(req.Username, req.Password, req.Role, must); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	a.record(r, "user.create", req.Username, []string{"role: " + req.Role, "must_change: " + strconv.FormatBool(must)})
	writeJSON(w, http.StatusCreated, map[string]any{"username": req.Username, "role": req.Role, "must_change": must})
}

func (a *AdminAPI) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("username")
	var req struct {
		Role       *string `json:"role"`
		MustChange *bool   `json:"must_change"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Role != nil && *req.Role != RoleAdmin {
		if u, err := a.userStore.Get(name); err == nil && u.Role == RoleAdmin && a.userStore.admins() <= 1 {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "the last admin keeps the admin role"})
			return
		}
	}
	before, after, err := a.userStore.Update(name, req.Role, req.MustChange)
	if err != nil {
		status := http.StatusBadRequest
		if err.Error() == "user not found" {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	a.record(r, "user.update", name, auditDiff(&before, &after))
	after.PasswordHash = ""
	writeJSON(w, http.StatusOK, after)
}

func (a *AdminAPI) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("username")
	if p := GetPrincipal(r); p.Via != ViaConsole && p.User == name {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "you cannot delete yourself"})
		return
	}
	if u, err := a.userStore.Get(name); err == nil && u.Role == RoleAdmin && a.userStore.admins() <= 1 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the last admin cannot be deleted"})
		return
	}
	if err := a.userStore.Delete(name); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	a.record(r, "user.delete", name, nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleChangePassword: a local user changes their own password with the old
// one, or an admin sets another user's password (that user must change it at
// the next sign-in).
func (a *AdminAPI) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("username")
	p := GetPrincipal(r)
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.NewPassword) < MinPasswordLength {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the password needs at least 10 characters"})
		return
	}
	self := p.Via != ViaConsole && p.User == name
	switch {
	case self:
		// Wrong current passwords count like failed sign-ins, so a session
		// cannot be used to guess the password.
		ip := remoteIP(r)
		if a.limiter.blocked(ip, time.Now()) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many wrong passwords; try again in a minute"})
			return
		}
		if err := a.userStore.ChangePassword(name, req.OldPassword, req.NewPassword); err != nil {
			if errors.Is(err, ErrWrongPassword) {
				a.limiter.failed(ip, time.Now())
				a.record(r, "user.password.failed", name, []string{"wrong current password"})
			}
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		a.record(r, "user.password", name, []string{"password changed"})
		u, err := a.userStore.Get(name)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		token, err := a.userStore.issue(u)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if p.Via == ViaLocal {
			http.SetCookie(w, sessionCookie(r, token))
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": u.Username, "role": u.Role, "must_change": false})
	case roleRank(p.Role) >= roleRank(RoleAdmin) && p.Scope == "":
		if err := a.userStore.ResetPassword(name, req.NewPassword); err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		a.record(r, "user.password.reset", name, []string{"password changed", "must_change: true"})
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only an admin can set another user's password"})
	}
}

// --- Client accounts ---

func (a *AdminAPI) handleListConnConfigs(w http.ResponseWriter, r *http.Request) {
	configs, _ := a.connConfigStore.List()
	if configs == nil {
		configs = []*ConnectionConfig{}
	}
	writeJSON(w, http.StatusOK, configs)
}

func (a *AdminAPI) handleGetConnConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.connConfigStore.Get(r.PathValue("system_id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if cfg == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	cfg.Password = ""
	writeJSON(w, http.StatusOK, cfg)
}

func (a *AdminAPI) handleCreateConnConfig(w http.ResponseWriter, r *http.Request) {
	var cfg ConnectionConfig
	if !decodeJSON(w, r, &cfg) {
		return
	}
	if err := a.connConfigStore.Create(&cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	a.record(r, "account.create", cfg.SystemID, auditDiff(nil, &cfg))
	cfg.Password = ""
	writeJSON(w, http.StatusCreated, &cfg)
}

func (a *AdminAPI) handleUpdateConnConfig(w http.ResponseWriter, r *http.Request) {
	systemID := r.PathValue("system_id")
	before, _ := a.connConfigStore.Get(systemID)
	if before == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no account " + systemID})
		return
	}
	var cfg ConnectionConfig
	if !decodeJSON(w, r, &cfg) {
		return
	}
	cfg.SystemID = systemID
	if err := a.connConfigStore.Update(&cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	updated, err := a.connConfigStore.Get(systemID)
	if err != nil || updated == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to retrieve updated config"})
		return
	}
	a.record(r, "account.update", systemID, auditDiff(before, updated))
	// A disabled account loses its session at once.
	if before.Enabled && !updated.Enabled && a.server != nil && a.server.Kick(systemID) > 0 {
		a.events.Add(EventWarn, systemID+" disabled · session closed")
	}
	updated.Password = ""
	writeJSON(w, http.StatusOK, updated)
}

func (a *AdminAPI) handleDeleteConnConfig(w http.ResponseWriter, r *http.Request) {
	systemID := r.PathValue("system_id")
	if err := a.connConfigStore.Delete(systemID); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	a.record(r, "account.delete", systemID, nil)
	if a.server != nil {
		a.server.Kick(systemID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Message log ---

func (a *AdminAPI) handleListMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := MessageFilter{
		ConnID: q.Get("conn_id"),
		Status: q.Get("status"),
		From:   q.Get("from"),
		To:     q.Get("to"),
		Limit:  50,
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			filter.Limit = n
		}
	}
	if v := q.Get("after"); v != "" {
		filter.After, _ = time.Parse(time.RFC3339, v)
	}
	if v := q.Get("before"); v != "" {
		filter.Before, _ = time.Parse(time.RFC3339, v)
	}
	entries, err := a.router.store.QueryMessages(filter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if entries == nil {
		entries = []*MessageLogEntry{}
	}
	writeJSON(w, http.StatusOK, entries)
}
