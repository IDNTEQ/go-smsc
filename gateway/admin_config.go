package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Configuration export and import. The export is the running configuration
// as one JSON file: settings, ESME accounts, next-hop pools, MT and MO routes
// and the filters. It holds no secret in clear: an account's password hash
// and a pool's password are sealed with this gateway's secret key
// (GW_SECRET_KEY_FILE), so they open only on a gateway with the same key.
// Users, API keys and device tokens are not part of it.
//
// An import makes each section the file has equal to the file (a section the
// file leaves out stays as it is): it creates, changes and deletes. It is
// checked and shown as a list of changes first (preview); apply then makes
// those changes, but only while the running configuration is still the one
// the preview was made for. Both are in the audit log.

// ConfigFormat and ConfigVersion mark an export file.
const (
	ConfigFormat  = "go-smsc-config"
	ConfigVersion = 1
)

// ConfigFile is an export, or a file to import. A section that is null or
// missing is not part of the file.
type ConfigFile struct {
	Format         string          `json:"format"`
	Version        int             `json:"version"`
	Exported       time.Time       `json:"exported,omitzero"`
	Instance       string          `json:"instance,omitempty"`
	GatewayVersion string          `json:"gateway_version,omitempty"`
	Settings       *Settings       `json:"settings"`
	Accounts       []ConfigAccount `json:"accounts"`
	Pools          []ConfigPool    `json:"pools"`
	MTRoutes       []*MTRoute      `json:"mt_routes"`
	MORoutes       []*MORoute      `json:"mo_routes"`
	Filters        *ConfigFilters  `json:"filters"`
}

// ConfigAccount is an ESME account. Password (import only) sets a new
// password; PasswordSealed is the password hash sealed with the secret key.
type ConfigAccount struct {
	ConnectionConfig
	Password       string `json:"password,omitempty"`
	PasswordSealed string `json:"password_sealed,omitempty"`
}

// ConfigPool is a next-hop pool. Password (import only) sets a new password;
// PasswordSealed is the password sealed with the secret key.
type ConfigPool struct {
	SouthboundPoolConfig
	Password       string `json:"password,omitempty"`
	PasswordSealed string `json:"password_sealed,omitempty"`
}

// ConfigFilters are the filters. A list that is null or missing is not part
// of the file.
type ConfigFilters struct {
	Numbers  []BlockedNumber `json:"numbers"`
	Senders  []FilterRule    `json:"senders"`
	Keywords []FilterRule    `json:"keywords"`
}

// accountSecretContext binds a sealed account password hash to its account.
func accountSecretContext(systemID string) string { return "account:" + systemID }

// ---- export ----

// currentConfig is the running configuration as an export, sorted. With seal
// false the secrets are left out (for the fingerprint).
func (a *AdminAPI) currentConfig(seal bool) (*ConfigFile, error) {
	cf := &ConfigFile{Format: ConfigFormat, Version: ConfigVersion, Instance: a.auth.Instance, GatewayVersion: Version}
	s := a.router.settings.Get()
	cf.Settings = &s

	cf.Accounts = []ConfigAccount{}
	list, err := a.connConfigStore.List()
	if err != nil {
		return nil, err
	}
	for _, l := range list {
		acc, err := a.connConfigStore.Get(l.SystemID)
		if err != nil || acc == nil {
			continue
		}
		ca := ConfigAccount{ConnectionConfig: *acc}
		if seal && acc.Password != "" && a.routeConfig.box != nil {
			ca.PasswordSealed = a.routeConfig.box.Seal(acc.Password, accountSecretContext(acc.SystemID))
		}
		ca.ConnectionConfig.Password = ""
		cf.Accounts = append(cf.Accounts, ca)
	}
	sort.Slice(cf.Accounts, func(i, j int) bool { return cf.Accounts[i].SystemID < cf.Accounts[j].SystemID })

	cf.Pools = []ConfigPool{}
	stored, err := a.routeConfig.storedPools()
	if err != nil {
		return nil, err
	}
	for _, sp := range stored {
		cp := ConfigPool{SouthboundPoolConfig: sp.SouthboundPoolConfig}
		cp.SouthboundPoolConfig.Password = ""
		if seal {
			cp.PasswordSealed = sp.PasswordSealed
		}
		cf.Pools = append(cf.Pools, cp)
	}
	sort.Slice(cf.Pools, func(i, j int) bool { return cf.Pools[i].Name < cf.Pools[j].Name })

	if cf.MTRoutes, err = a.routeConfig.LoadAllMTRoutes(); err != nil {
		return nil, err
	}
	if cf.MTRoutes == nil {
		cf.MTRoutes = []*MTRoute{}
	}
	sort.Slice(cf.MTRoutes, func(i, j int) bool { return cf.MTRoutes[i].Prefix < cf.MTRoutes[j].Prefix })
	if cf.MORoutes, err = a.routeConfig.LoadAllMORoutes(); err != nil {
		return nil, err
	}
	if cf.MORoutes == nil {
		cf.MORoutes = []*MORoute{}
	}
	sort.Slice(cf.MORoutes, func(i, j int) bool { return moKey(cf.MORoutes[i]) < moKey(cf.MORoutes[j]) })

	cf.Filters = &ConfigFilters{Numbers: []BlockedNumber{}, Senders: []FilterRule{}, Keywords: []FilterRule{}}
	if f := a.router.Filters(); f != nil {
		if cf.Filters.Numbers, err = f.AllNumbers(); err != nil {
			return nil, err
		}
		if cf.Filters.Numbers == nil {
			cf.Filters.Numbers = []BlockedNumber{}
		}
		cf.Filters.Senders, _ = f.Rules("senders")
		cf.Filters.Keywords, _ = f.Rules("keywords")
	}
	return cf, nil
}

func moKey(r *MORoute) string { return r.DestPattern + ":" + r.SourcePrefix }

// fingerprint identifies the running configuration. The passwords count as
// they are stored (an account's hash, a pool's sealed password), so that a
// change of only a password makes a preview out of date too; the fingerprint
// does not show them.
func (a *AdminAPI) fingerprint() (string, error) {
	cf, err := a.currentConfig(false)
	if err != nil {
		return "", err
	}
	secrets := map[string]string{}
	for _, acc := range cf.Accounts {
		stored, err := a.connConfigStore.Get(acc.SystemID)
		if err != nil {
			return "", err
		}
		if stored != nil {
			secrets[accountSecretContext(acc.SystemID)] = stored.Password
		}
	}
	pools, err := a.routeConfig.storedPools()
	if err != nil {
		return "", err
	}
	for _, p := range pools {
		secrets[poolSecretContext(p.Name)] = p.PasswordSealed
	}
	b, err := json.Marshal(struct {
		*ConfigFile
		Secrets map[string]string
	}{cf, secrets})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12]), nil
}

func (a *AdminAPI) handleConfigExport(w http.ResponseWriter, r *http.Request) {
	cf, err := a.currentConfig(true)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	cf.Exported = time.Now().UTC().Truncate(time.Second)
	name := "go-smsc-config"
	if a.auth.Instance != "" {
		name += "-" + fileSafe(a.auth.Instance)
	}
	name += "-" + cf.Exported.Format("20060102T150405Z") + ".json"
	b, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.record(r, "config.export", "configuration", []string{
		"accounts: " + strconv.Itoa(len(cf.Accounts)), "pools: " + strconv.Itoa(len(cf.Pools)),
		"MT routes: " + strconv.Itoa(len(cf.MTRoutes)), "MO routes: " + strconv.Itoa(len(cf.MORoutes)),
		"blocked numbers: " + strconv.Itoa(len(cf.Filters.Numbers)),
	})
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("Cache-Control", "no-store")
	_, _ = w.Write(append(b, '\n'))
}

// ---- plan ----

// ConfigChange is one change an import makes.
type ConfigChange struct {
	Section string   `json:"section"` // settings, accounts, pools, mt_routes, mo_routes, numbers, senders, keywords
	Op      string   `json:"op"`      // create, update, delete
	ID      string   `json:"id"`
	Detail  []string `json:"detail,omitempty"`
}

// ConfigPlan is what an import would do.
type ConfigPlan struct {
	Base     string         `json:"base"` // fingerprint of the configuration it was made for
	Sections []string       `json:"sections"`
	Changes  []ConfigChange `json:"changes"`
	Errors   []string       `json:"errors"`
	Warnings []string       `json:"warnings"`

	settings     *Settings
	accountsPut  []*ConnectionConfig // Password: the bcrypt hash
	accountsDel  []string
	poolsPut     []*SouthboundPoolConfig
	poolsDel     []string
	mtPut        []*MTRoute
	mtDel        []string
	moPut        []*MORoute
	moDel        []*MORoute
	numbersAdd   []BlockedNumber
	numbersDel   []string
	rulesPut     map[string][]FilterRule // by kind; Pattern of the replaced rule in old
	rulesPutOld  map[string][]string
	rulesDel     map[string][]string
	disabledAccs []string // accounts the import disables: their sessions are closed
}

func (p *ConfigPlan) errf(format string, args ...any) {
	p.Errors = append(p.Errors, fmt.Sprintf(format, args...))
}
func (p *ConfigPlan) warnf(format string, args ...any) {
	p.Warnings = append(p.Warnings, fmt.Sprintf(format, args...))
}
func (p *ConfigPlan) change(section, op, id string, detail []string) {
	p.Changes = append(p.Changes, ConfigChange{Section: section, Op: op, ID: id, Detail: detail})
}

// plan checks a file against the running configuration and lists the changes.
func (a *AdminAPI) plan(ctx context.Context, cf *ConfigFile) (*ConfigPlan, error) {
	p := &ConfigPlan{Changes: []ConfigChange{}, Errors: []string{}, Warnings: []string{}, Sections: []string{},
		rulesPut: map[string][]FilterRule{}, rulesPutOld: map[string][]string{}, rulesDel: map[string][]string{}}
	base, err := a.fingerprint()
	if err != nil {
		return nil, err
	}
	p.Base = base
	if cf.Format != ConfigFormat || cf.Version != ConfigVersion {
		p.errf("not a go-smsc configuration file (format %q version %d)", cf.Format, cf.Version)
		return p, nil
	}
	cur, err := a.currentConfig(false)
	if err != nil {
		return nil, err
	}
	if cf.Settings != nil {
		p.Sections = append(p.Sections, "settings")
		a.planSettings(p, cur, cf.Settings)
	}
	if cf.Accounts != nil {
		p.Sections = append(p.Sections, "accounts")
		a.planAccounts(p, cf.Accounts)
	}
	if cf.Pools != nil {
		p.Sections = append(p.Sections, "pools")
		a.planPools(p, cf.Pools)
	}
	if cf.MTRoutes != nil {
		p.Sections = append(p.Sections, "mt_routes")
		a.planMTRoutes(p, cur, cf)
	}
	if cf.MORoutes != nil {
		p.Sections = append(p.Sections, "mo_routes")
		a.planMORoutes(ctx, p, cur, cf.MORoutes)
	}
	if cf.Filters != nil {
		if cf.Filters.Numbers != nil {
			p.Sections = append(p.Sections, "numbers")
			planNumbers(p, cur.Filters.Numbers, cf.Filters.Numbers)
		}
		for kind, rules := range map[string][]FilterRule{"senders": cf.Filters.Senders, "keywords": cf.Filters.Keywords} {
			if rules != nil {
				p.Sections = append(p.Sections, kind)
				old := cur.Filters.Senders
				if kind == "keywords" {
					old = cur.Filters.Keywords
				}
				planRules(p, kind, old, rules)
			}
		}
	}
	if len(p.Sections) == 0 {
		p.errf("the file has no section to import")
	}
	sort.SliceStable(p.Changes, func(i, j int) bool { return sectionOrder(p.Changes[i].Section) < sectionOrder(p.Changes[j].Section) })
	sort.SliceStable(p.Sections, func(i, j int) bool { return sectionOrder(p.Sections[i]) < sectionOrder(p.Sections[j]) })
	return p, nil
}

func sectionOrder(s string) int {
	return slices.Index([]string{"settings", "accounts", "pools", "mt_routes", "mo_routes", "numbers", "senders", "keywords"}, s)
}

func (a *AdminAPI) planSettings(p *ConfigPlan, cur *ConfigFile, s *Settings) {
	if err := s.Validate(); err != nil {
		p.errf("settings: %v", err)
		return
	}
	if d := auditDiff(cur.Settings, s); len(d) > 0 {
		p.settings = s
		p.change("settings", "update", "settings", d)
	}
}

// planAccounts compares the file's accounts with the stored ones.
func (a *AdminAPI) planAccounts(p *ConfigPlan, accounts []ConfigAccount) {
	seen := map[string]bool{}
	for i := range accounts {
		ca := accounts[i]
		id := strings.TrimSpace(ca.SystemID)
		if id == "" || strings.ContainsAny(id, "/: ") {
			p.errf("accounts: entry %d needs a system_id without spaces, slashes or colons", i+1)
			continue
		}
		if seen[id] {
			p.errf("accounts: %s is listed twice", id)
			continue
		}
		seen[id] = true
		old, err := a.connConfigStore.Get(id)
		if err != nil {
			p.errf("accounts: %s: %v", id, err)
			continue
		}
		next := ca.ConnectionConfig
		next.SystemID = id
		pwDetail := ""
		switch {
		case ca.Password != "":
			hash, err := bcrypt.GenerateFromPassword([]byte(ca.Password), 10)
			if err != nil {
				p.errf("accounts: %s: %v", id, err)
				continue
			}
			next.Password, pwDetail = string(hash), "password changed"
		case ca.PasswordSealed != "":
			hash, err := a.open(ca.PasswordSealed, accountSecretContext(id))
			switch {
			case err == nil && strings.HasPrefix(hash, "$2"):
				next.Password = hash
				if old == nil || old.Password != hash {
					pwDetail = "password changed"
				}
			case old != nil:
				next.Password = old.Password
				p.warnf("accounts: %s: its password is sealed with another key; the current password stays", id)
			default:
				p.errf("accounts: %s: its password is sealed with another key; give a password, or create the account first", id)
				continue
			}
		case old != nil:
			next.Password = old.Password
		default:
			p.errf("accounts: %s is new and needs a password", id)
			continue
		}
		if old == nil {
			next.CreatedAt = time.Time{}
			d := auditDiff(nil, scrubAccount(next))
			p.accountsPut = append(p.accountsPut, &next)
			p.change("accounts", "create", id, d)
			continue
		}
		d := auditDiff(scrubAccount(*old), scrubAccount(next))
		if pwDetail != "" {
			d = append(d, pwDetail)
		}
		if len(d) == 0 {
			continue
		}
		next.CreatedAt = old.CreatedAt
		p.accountsPut = append(p.accountsPut, &next)
		p.change("accounts", "update", id, d)
		if old.Enabled && !next.Enabled {
			p.disabledAccs = append(p.disabledAccs, id)
		}
	}
	list, _ := a.connConfigStore.List()
	for _, l := range list {
		if !seen[l.SystemID] {
			p.accountsDel = append(p.accountsDel, l.SystemID)
			p.change("accounts", "delete", l.SystemID, nil)
		}
	}
}

// scrubAccount is an account without its password and times, for a diff.
func scrubAccount(c ConnectionConfig) *ConnectionConfig {
	c.Password = ""
	c.CreatedAt, c.UpdatedAt = time.Time{}, time.Time{}
	return &c
}

// open opens a sealed secret with this gateway's key.
func (a *AdminAPI) open(sealed, context string) (string, error) {
	if a.routeConfig.box == nil {
		return "", errors.New("no secret key")
	}
	return a.routeConfig.box.Open(sealed, context)
}

// planPools compares the file's pools with the stored ones.
func (a *AdminAPI) planPools(p *ConfigPlan, pools []ConfigPool) {
	current := map[string]*SouthboundPoolConfig{}
	stored, err := a.routeConfig.LoadAllPoolConfigs()
	if err != nil {
		p.warnf("pools: %v", err)
	}
	for _, c := range stored {
		current[c.Name] = c
	}
	seen := map[string]bool{}
	for i := range pools {
		cp := pools[i]
		name := strings.TrimSpace(cp.Name)
		switch {
		case name == "" || strings.ContainsAny(name, "/: "):
			p.errf("pools: entry %d needs a name without spaces, slashes or colons", i+1)
			continue
		case reservedPool(name):
			p.errf("pools: the name %q is a built-in next hop's", name)
			continue
		case seen[name]:
			p.errf("pools: %s is listed twice", name)
			continue
		case cp.Host == "" || cp.Port <= 0 || cp.Port > 65535:
			p.errf("pools: %s needs a host and a port", name)
			continue
		}
		seen[name] = true
		next := cp.SouthboundPoolConfig
		next.Name = name
		old := current[name]
		switch {
		case cp.Password != "":
			next.Password = cp.Password
		case cp.PasswordSealed != "":
			pw, err := a.open(cp.PasswordSealed, poolSecretContext(name))
			switch {
			case err == nil:
				next.Password = pw
			case old != nil:
				next.Password = old.Password
				p.warnf("pools: %s: its password is sealed with another key; the current password stays", name)
			default:
				p.errf("pools: %s: its password is sealed with another key; give a password or password_env, or create the pool first", name)
				continue
			}
		case old != nil && next.PasswordEnv == "":
			next.Password = old.Password
		}
		if next.Password != "" && a.routeConfig.box == nil {
			p.errf("pools: %s: a pool password can only be stored with a secret key", name)
			continue
		}
		if err := next.validateDelivery(); err != nil {
			p.errf("pools: %v", err)
			continue
		}
		if err := next.validatePath(); err != nil {
			p.errf("pools: %v", err)
			continue
		}
		if err := next.checkAgreed(); err != nil {
			p.errf("pools: %v", err)
			continue
		}
		if old == nil {
			p.poolsPut = append(p.poolsPut, &next)
			p.change("pools", "create", name, auditDiff(nil, &next))
			continue
		}
		if d := auditDiff(withPoolDefaults(*old), withPoolDefaults(next)); len(d) > 0 {
			p.poolsPut = append(p.poolsPut, &next)
			p.change("pools", "update", name, d)
		}
	}
	for name := range current {
		if !seen[name] {
			p.poolsDel = append(p.poolsDel, name)
			p.change("pools", "delete", name, nil)
		}
	}
	sort.Strings(p.poolsDel)
}

// withPoolDefaults fills the values a pool gets when it connects, so that a
// file without them does not show as a change.
func withPoolDefaults(c SouthboundPoolConfig) *SouthboundPoolConfig {
	if c.Connections <= 0 {
		c.Connections = defaultConnections
	}
	if c.WindowSize <= 0 {
		c.WindowSize = defaultWindow
	}
	return &c
}

func (a *AdminAPI) planMTRoutes(p *ConfigPlan, cur *ConfigFile, cf *ConfigFile) {
	// The pools there will be: the file's when it has them, else the stored
	// ones; and the device gateway when it runs.
	pools := map[string]bool{}
	if cf.Pools != nil {
		for _, cp := range cf.Pools {
			pools[strings.TrimSpace(cp.Name)] = true
		}
	} else {
		for _, cp := range cur.Pools {
			pools[cp.Name] = true
		}
	}
	for _, name := range []string{DevicePoolName, FiveGPoolName} {
		if slices.Contains(a.poolManager.Names(), name) {
			pools[name] = true
		}
	}
	old := map[string]*MTRoute{}
	for _, r := range cur.MTRoutes {
		old[r.Prefix] = r
	}
	seen := map[string]bool{}
	for _, r := range cf.MTRoutes {
		if r == nil {
			continue
		}
		if err := validRoute(r, pools); err != nil {
			p.errf("mt_routes: %s: %v", r.Prefix, err)
			continue
		}
		if seen[r.Prefix] {
			p.errf("mt_routes: %s is listed twice", r.Prefix)
			continue
		}
		seen[r.Prefix] = true
		if o := old[r.Prefix]; o == nil {
			p.mtPut = append(p.mtPut, r)
			p.change("mt_routes", "create", r.Prefix, auditDiff(nil, r))
		} else if d := auditDiff(o, r); len(d) > 0 {
			p.mtPut = append(p.mtPut, r)
			p.change("mt_routes", "update", r.Prefix, d)
		}
	}
	for prefix := range old {
		if !seen[prefix] {
			p.mtDel = append(p.mtDel, prefix)
			p.change("mt_routes", "delete", prefix, nil)
		}
	}
	sort.Strings(p.mtDel)
}

// validRoute checks and tidies an MT route against the pools there are (or
// will be).
func validRoute(route *MTRoute, pools map[string]bool) error {
	route.Prefix = strings.TrimPrefix(strings.TrimSpace(route.Prefix), "+")
	if route.Prefix == "" {
		return errors.New("prefix required (digits, or * for every number)")
	}
	switch route.Strategy {
	case "":
		route.Strategy = "failover"
	case "failover", "round_robin", "least_cost":
	default:
		return errors.New("strategy must be failover, round_robin or least_cost")
	}
	if len(route.Pools) == 0 {
		return errors.New("a route needs at least one pool")
	}
	for _, rp := range route.Pools {
		if !pools[rp.Name] {
			return errors.New("no pool named " + rp.Name)
		}
	}
	return nil
}

func (a *AdminAPI) planMORoutes(ctx context.Context, p *ConfigPlan, cur *ConfigFile, routes []*MORoute) {
	old := map[string]*MORoute{}
	for _, r := range cur.MORoutes {
		old[moKey(r)] = r
	}
	seen := map[string]bool{}
	for _, r := range routes {
		if r == nil {
			continue
		}
		if err := a.validMORoute(ctx, r); err != nil {
			p.errf("mo_routes: %s: %v", r.DestPattern, err)
			continue
		}
		k := moKey(r)
		if seen[k] {
			p.errf("mo_routes: %s is listed twice", k)
			continue
		}
		seen[k] = true
		if o := old[k]; o == nil {
			p.moPut = append(p.moPut, r)
			p.change("mo_routes", "create", k, auditDiff(nil, r))
		} else if d := auditDiff(o, r); len(d) > 0 {
			p.moPut = append(p.moPut, r)
			p.change("mo_routes", "update", k, d)
		}
	}
	for k, r := range old {
		if !seen[k] {
			p.moDel = append(p.moDel, r)
			p.change("mo_routes", "delete", k, nil)
		}
	}
	sort.Slice(p.moDel, func(i, j int) bool { return moKey(p.moDel[i]) < moKey(p.moDel[j]) })
}

func planNumbers(p *ConfigPlan, cur, next []BlockedNumber) {
	have := map[string]bool{}
	for _, n := range cur {
		have[n.Number] = true
	}
	want := map[string]bool{}
	var added []string
	for _, n := range next {
		num := NormalizeNumber(n.Number)
		if num == "" {
			p.errf("numbers: %q is not a number", n.Number)
			continue
		}
		if want[num] {
			continue
		}
		want[num] = true
		if !have[num] {
			n.Number = num
			p.numbersAdd = append(p.numbersAdd, n)
			added = append(added, num)
		}
	}
	for _, n := range cur {
		if !want[n.Number] {
			p.numbersDel = append(p.numbersDel, n.Number)
		}
	}
	if len(added) > 0 {
		p.change("numbers", "create", plural(len(added), "number"), auditList(added))
	}
	if len(p.numbersDel) > 0 {
		p.change("numbers", "delete", plural(len(p.numbersDel), "number"), auditList(p.numbersDel))
	}
}

func planRules(p *ConfigPlan, kind string, cur, next []FilterRule) {
	old := map[string]FilterRule{}
	for _, r := range cur {
		old[r.ID()] = r
	}
	seen := map[string]bool{}
	for _, r := range next {
		if err := validRule(kind, &r); err != nil {
			p.errf("%s: %q: %v", kind, r.Pattern, err)
			continue
		}
		id := r.ID()
		if seen[id] {
			p.errf("%s: %q is listed twice", kind, r.Pattern)
			continue
		}
		seen[id] = true
		o, exists := old[id]
		switch {
		case !exists:
			p.rulesPut[kind] = append(p.rulesPut[kind], r)
			p.rulesPutOld[kind] = append(p.rulesPutOld[kind], "")
			p.change(kind, "create", r.Pattern, auditDiff(nil, &r))
		default:
			if d := auditDiff(&o, &r); len(d) > 0 {
				p.rulesPut[kind] = append(p.rulesPut[kind], r)
				p.rulesPutOld[kind] = append(p.rulesPutOld[kind], id)
				p.change(kind, "update", r.Pattern, d)
			}
		}
	}
	for id, r := range old {
		if !seen[id] {
			p.rulesDel[kind] = append(p.rulesDel[kind], id)
			p.change(kind, "delete", r.Pattern, nil)
		}
	}
	sort.Strings(p.rulesDel[kind])
}

// ---- handlers ----

// handleConfigPreview checks a file and lists what an import would change.
func (a *AdminAPI) handleConfigPreview(w http.ResponseWriter, r *http.Request) {
	var cf ConfigFile
	if !decodeJSON(w, r, &cf) {
		return
	}
	p, err := a.plan(r.Context(), &cf)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleConfigApply imports a file: {"config": file, "base": the preview's
// base}.
func (a *AdminAPI) handleConfigApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Config *ConfigFile `json:"config"`
		Base   string      `json:"base"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Config == nil || req.Base == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "send config and the base of its preview"})
		return
	}
	p, err := a.plan(r.Context(), req.Config)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if p.Base != req.Base {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the configuration has changed since the preview; preview the file again"})
		return
	}
	if len(p.Errors) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "the file has errors", "errors": p.Errors})
		return
	}
	if len(p.Changes) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"applied": 0, "warnings": p.Warnings})
		return
	}
	applied, applyErr := a.apply(r, p)
	detail := make([]string, 0, len(applied)+1)
	for _, c := range applied {
		detail = append(detail, c.Section+" "+c.ID+" "+c.Op+"d")
	}
	if applyErr != nil {
		detail = append(detail, "stopped: "+applyErr.Error())
	}
	if len(detail) > 100 {
		detail = append(detail[:100:100], "and "+strconv.Itoa(len(detail)-100)+" more")
	}
	a.record(r, "config.import", "configuration", detail)
	a.events.Add(EventInfo, "configuration imported by "+GetPrincipal(r).User+" · "+plural(len(applied), "change"))
	if applyErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": applyErr.Error(), "applied": len(applied), "changes": len(p.Changes)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": len(applied), "warnings": p.Warnings})
}

// apply makes the changes of a plan, the pools first: only they can fail for
// a reason outside the file (the next hop must accept the bind), and a pool
// that fails stops the import before anything else changed. It returns the
// changes it made.
func (a *AdminAPI) apply(r *http.Request, p *ConfigPlan) ([]ConfigChange, error) {
	var applied []ConfigChange
	mark := func(section, id string, ops ...string) {
		for _, c := range p.Changes {
			if c.Section == section && (id == "" || c.ID == id) && (len(ops) == 0 || slices.Contains(ops, c.Op)) {
				applied = append(applied, c)
			}
		}
	}
	for _, cfg := range p.poolsPut {
		ctx, cancel := connectCtx(r)
		var err error
		if a.poolManager.GetConfig(cfg.Name) != nil {
			err = a.poolManager.Replace(ctx, cfg)
		} else {
			err = a.poolManager.Add(ctx, cfg)
		}
		cancel()
		if err == nil {
			err = a.routeConfig.SavePoolConfig(cfg)
		}
		if err != nil {
			return applied, fmt.Errorf("pool %s: %w", cfg.Name, err)
		}
		mark("pools", cfg.Name, "create", "update")
	}
	if p.settings != nil {
		if err := a.router.settings.Put(*p.settings); err != nil {
			return applied, err
		}
		mark("settings", "")
	}
	if f := a.router.Filters(); f != nil {
		by := GetPrincipal(r).User
		for _, n := range p.numbersAdd {
			if n.AddedBy == "" {
				n.AddedBy = by
			}
			if _, err := f.AddNumbers([]string{n.Number}, n.Note, n.AddedBy); err != nil {
				return applied, err
			}
		}
		if _, err := f.RemoveNumbers(p.numbersDel); err != nil {
			return applied, err
		}
		mark("numbers", "")
		for _, kind := range []string{"senders", "keywords"} {
			for _, id := range p.rulesDel[kind] {
				if err := f.DeleteRule(kind, id); err != nil {
					return applied, err
				}
			}
			for i, rule := range p.rulesPut[kind] {
				if err := f.PutRule(kind, p.rulesPutOld[kind][i], rule); err != nil {
					return applied, err
				}
			}
			mark(kind, "")
		}
	}
	for _, acc := range p.accountsPut {
		if err := a.connConfigStore.Put(acc); err != nil {
			return applied, fmt.Errorf("account %s: %w", acc.SystemID, err)
		}
		mark("accounts", acc.SystemID, "create", "update")
	}
	for _, route := range p.mtPut {
		if err := a.routeConfig.SaveMTRoute(route); err != nil {
			return applied, err
		}
		a.router.mtRoutes.AddRoute(route)
	}
	for _, prefix := range p.mtDel {
		a.router.mtRoutes.RemoveRoute(prefix)
		_ = a.routeConfig.DeleteMTRoute(prefix)
	}
	mark("mt_routes", "")
	for _, route := range p.moDel {
		a.router.moRoutes.RemoveRoute(route.DestPattern, route.SourcePrefix)
		_ = a.routeConfig.DeleteMORoute(route.DestPattern, route.SourcePrefix)
	}
	for _, route := range p.moPut {
		if err := a.routeConfig.SaveMORoute(route); err != nil {
			return applied, err
		}
		a.router.moRoutes.RemoveRoute(route.DestPattern, route.SourcePrefix)
		a.router.moRoutes.AddRoute(route)
	}
	mark("mo_routes", "")
	for _, name := range p.poolsDel {
		if a.poolManager.GetConfig(name) != nil {
			if err := a.poolManager.Remove(name); err != nil {
				return applied, fmt.Errorf("pool %s: %w", name, err)
			}
		}
		_ = a.routeConfig.DeletePoolConfig(name)
		mark("pools", name, "delete")
	}
	for _, id := range p.accountsDel {
		if err := a.connConfigStore.Delete(id); err != nil {
			return applied, err
		}
		mark("accounts", id, "delete")
	}
	if a.server != nil {
		for _, id := range append(slices.Clone(p.disabledAccs), p.accountsDel...) {
			if a.server.Kick(id) > 0 {
				a.events.Add(EventWarn, id+" session closed by the configuration import")
			}
		}
	}
	return applied, nil
}
