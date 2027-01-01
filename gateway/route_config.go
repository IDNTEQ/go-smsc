package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// RouteConfigStore provides CRUD for MT routes, MO routes, and pool configs in the store.
type RouteConfigStore struct {
	store *MessageStore
	box   *SecretBox
}

// NewRouteConfigStore creates a RouteConfigStore backed by the given
// MessageStore. box seals the passwords of pool configurations; without it a
// pool with a password cannot be stored.
func NewRouteConfigStore(store *MessageStore, box *SecretBox) *RouteConfigStore {
	return &RouteConfigStore{store: store, box: box}
}

// --- MT Routes ---

// SaveMTRoute persists an MT route keyed by its prefix.
func (rc *RouteConfigStore) SaveMTRoute(route *MTRoute) error {
	key := fmt.Sprintf("route:mt:%s", route.Prefix)
	return rc.store.SetJSON(key, route)
}

// DeleteMTRoute removes the MT route for the given prefix.
func (rc *RouteConfigStore) DeleteMTRoute(prefix string) error {
	key := fmt.Sprintf("route:mt:%s", prefix)
	return rc.store.DeleteKey(key)
}

// LoadAllMTRoutes returns all persisted MT routes.
func (rc *RouteConfigStore) LoadAllMTRoutes() ([]*MTRoute, error) {
	var routes []*MTRoute
	err := rc.store.ScanPrefix("route:mt:", func(key string, data []byte) error {
		var r MTRoute
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		routes = append(routes, &r)
		return nil
	})
	return routes, err
}

// --- MO Routes ---

// SaveMORoute persists an MO route keyed by dest pattern and source prefix.
func (rc *RouteConfigStore) SaveMORoute(route *MORoute) error {
	key := fmt.Sprintf("route:mo:%s:%s", route.DestPattern, route.SourcePrefix)
	return rc.store.SetJSON(key, route)
}

// DeleteMORoute removes the MO route for the given dest pattern and source prefix.
func (rc *RouteConfigStore) DeleteMORoute(destPattern, sourcePrefix string) error {
	key := fmt.Sprintf("route:mo:%s:%s", destPattern, sourcePrefix)
	return rc.store.DeleteKey(key)
}

// LoadAllMORoutes returns all persisted MO routes.
func (rc *RouteConfigStore) LoadAllMORoutes() ([]*MORoute, error) {
	var routes []*MORoute
	err := rc.store.ScanPrefix("route:mo:", func(key string, data []byte) error {
		var r MORoute
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		routes = append(routes, &r)
		return nil
	})
	return routes, err
}

// --- Pool Configs ---

// storedPool is a pool configuration as it is stored: the password is never
// kept in plain text, only sealed with the secret key and bound to the pool
// name.
type storedPool struct {
	SouthboundPoolConfig
	PasswordSealed string `json:"password_sealed,omitempty"`
}

// poolSecretContext binds a sealed pool password to its pool.
func poolSecretContext(name string) string { return "pool:" + name }

// SavePoolConfig persists a southbound pool configuration, its password
// sealed.
func (rc *RouteConfigStore) SavePoolConfig(cfg *SouthboundPoolConfig) error {
	rec := storedPool{SouthboundPoolConfig: *cfg}
	rec.Password = ""
	if cfg.Password != "" {
		if rc.box == nil {
			return errors.New("a pool password can only be stored with a secret key (GW_SECRET_KEY_FILE)")
		}
		rec.PasswordSealed = rc.box.Seal(cfg.Password, poolSecretContext(cfg.Name))
	}
	return rc.store.SetJSON(fmt.Sprintf("pool:%s", cfg.Name), &rec)
}

// DeletePoolConfig removes the pool configuration with the given name.
func (rc *RouteConfigStore) DeletePoolConfig(name string) error {
	key := fmt.Sprintf("pool:%s", name)
	return rc.store.DeleteKey(key)
}

// storedPools returns the pool records as they are stored, passwords sealed.
func (rc *RouteConfigStore) storedPools() ([]storedPool, error) {
	var out []storedPool
	err := rc.store.ScanPrefix("pool:", func(key string, data []byte) error {
		var rec storedPool
		if err := json.Unmarshal(data, &rec); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		out = append(out, rec)
		return nil
	})
	return out, err
}

// unreadablePools are stored pools that cannot be read, and why.
type unreadablePools struct {
	names []string
	errs  []error
}

func (u *unreadablePools) Error() string { return errors.Join(u.errs...).Error() }

func (u *unreadablePools) Unwrap() []error { return u.errs }

// LoadAllPoolConfigs returns the persisted pool configurations. A record that
// cannot be read is left out: a password that does not open with the secret
// key (another key), or a password in plain text (stored before passwords
// were sealed). The error, unreadablePools, names every record left out; the
// records returned with it are fine. A pool left out comes back when it is created again under
// the same name (admin API, bootstrap file or GW_SMSC_*), which overwrites the
// record.
func (rc *RouteConfigStore) LoadAllPoolConfigs() ([]*SouthboundPoolConfig, error) {
	var configs []*SouthboundPoolConfig
	var unread unreadablePools
	err := rc.store.ScanPrefix("pool:", func(key string, data []byte) error {
		bad := func(err error) error {
			unread.names, unread.errs = append(unread.names, strings.TrimPrefix(key, "pool:")), append(unread.errs, err)
			return nil
		}
		var rec storedPool
		if err := json.Unmarshal(data, &rec); err != nil {
			return bad(fmt.Errorf("%s: %w", key, err))
		}
		cfg := rec.SouthboundPoolConfig
		switch {
		case cfg.Password != "":
			return bad(fmt.Errorf("pool %s: its password is stored in plain text; create the pool again", cfg.Name))
		case rec.PasswordSealed != "":
			if rc.box == nil {
				return bad(fmt.Errorf("pool %s: its password is sealed and there is no secret key", cfg.Name))
			}
			pw, err := rc.box.Open(rec.PasswordSealed, poolSecretContext(cfg.Name))
			if err != nil {
				return bad(fmt.Errorf("pool %s: its password %w; set the key it was stored with or create the pool again", cfg.Name, err))
			}
			cfg.Password = pw
		}
		configs = append(configs, &cfg)
		return nil
	})
	if err != nil {
		return configs, err
	}
	if len(unread.errs) > 0 {
		return configs, &unread
	}
	return configs, nil
}
