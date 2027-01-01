package gateway

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// envReader reads settings from environment variables. An unset or empty
// variable has its default. A value that cannot be used is an error, never
// the default: the errors are collected so that the operator sees all of them
// at once. They name the variable and what it takes, not the value, which can
// be a secret that ended up in the wrong place.
type envReader struct{ errs []error }

func (e *envReader) bad(format string, a ...any) { e.errs = append(e.errs, fmt.Errorf(format, a...)) }

func (e *envReader) err() error { return errors.Join(e.errs...) }

func (e *envReader) str(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// list reads a comma-separated list and drops empty items.
func (e *envReader) list(key, def string) []string { return splitTrim(e.str(key, def)) }

// integer reads a whole number of at least least.
func (e *envReader) integer(key string, def, least int) int {
	v := e.str(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || int(n) < least {
		e.bad("%s: must be a whole number, %d or more", key, least)
		return def
	}
	return int(n)
}

// units reads a whole number of units, at least least.
func (e *envReader) units(key string, def, least int, unit time.Duration) time.Duration {
	n := e.integer(key, def, least)
	if int64(n) > math.MaxInt64/int64(unit) {
		e.bad("%s: too large", key)
		n = def
	}
	return time.Duration(n) * unit
}

// duration reads a Go duration ("30s", "5m") or whole seconds, more than 0.
func (e *envReader) duration(key string, def time.Duration) time.Duration {
	v := e.str(key, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		var n int64
		if n, err = strconv.ParseInt(v, 10, 32); err == nil {
			d = time.Duration(n) * time.Second
		}
	}
	if err != nil || d <= 0 {
		e.bad("%s: must be a duration such as 30s or 5m, or whole seconds, more than 0", key)
		return def
	}
	return d
}

// boolean reads true/false, 1/0, yes/no or on/off.
func (e *envReader) boolean(key string, def bool) bool {
	switch strings.ToLower(e.str(key, "")) {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	e.bad("%s: must be true or false", key)
	return def
}

// splitTrim splits a comma-separated list and drops empty items.
func splitTrim(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// removedEnv are variables an earlier version read, with what replaced them.
// The gateway does not start while one is set, so a setting that no longer
// applies cannot go unnoticed.
var removedEnv = []struct {
	names   []string
	instead string
}{
	{[]string{"GW_DATA_DIR"}, "Messages and settings are in PostgreSQL now (GW_DATABASE_URL), and what is in the directory is not read: messages that still wait there would be lost. Start the earlier version again, let it send what waits, export its configuration, then follow docs/upgrade-postgresql.md and remove GW_DATA_DIR"},
	{[]string{"GW_BLACKLIST_FILE"}, "Blocked numbers are kept in the store: paste the list into Block numbers on the Filters page or import it as filters.numbers in a configuration file (Configuration page, or POST /admin/api/config/preview and config/apply), then remove GW_BLACKLIST_FILE"},
	{[]string{"GW_SMSC_HOST", "GW_SMSC_PORT", "GW_SMSC_SYSTEM_ID", "GW_SMSC_PASSWORD",
		"GW_SMSC_SOURCE_ADDR", "GW_SMSC_SOURCE_ADDR_TON", "GW_SMSC_SOURCE_ADDR_NPI",
		"GW_POOL_CONNECTIONS", "GW_POOL_WINDOW_SIZE", "GW_BIND_MODE", "GW_SMPP_VERSION"},
		"Next-hop pools and their MT routes come from the file GW_BOOTSTRAP_FILE names, or from the admin UI or API: each pool has its own host, port, system_id, password (or password_env), source_addr, connections, window_size, bind_mode and interface_version. Pools that are stored already are kept"},
	{[]string{"GW_SERVER_PASSWORD", "GW_ALLOWED_ENGINES"},
		"Every SMPP client has its own account: GW_BOOTSTRAP_CLIENTS, or the ESME accounts of the admin UI or API"},
	{[]string{"GW_CONGESTION_THRESHOLD", "GW_MAX_MESSAGES"}, "They had no effect"},
}

// removed records the removed variables that are set, also when empty.
func (e *envReader) removed() {
	for _, r := range removedEnv {
		var set []string
		for _, n := range r.names {
			if _, ok := os.LookupEnv(n); ok {
				set = append(set, n)
			}
		}
		if len(set) > 0 {
			e.bad("%s: removed, and the gateway does not start while set. %s", strings.Join(set, ", "), r.instead)
		}
	}
}
