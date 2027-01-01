package gateway

import (
	"os"
	"strings"
	"testing"
	"time"
)

// cleanEnv unsets every GW_ variable for the test and sets the required one.
func cleanEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GW_") {
			t.Setenv(k, "") // restores it after the test
			_ = os.Unsetenv(k)
		}
	}
	t.Setenv("GW_DATABASE_URL", "postgres://db/smsc")
}

func wantAll(t *testing.T, err error, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("the gateway would start")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error does not name %q:\n%v", w, err)
		}
	}
}

func TestLoadConfig_Defaults(t *testing.T) {
	cleanEnv(t)
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != ":2776" || c.ForwardWorkers != 64 || c.MessageTTL != 24*time.Hour || c.BindFailWindow != time.Minute || c.FiveG.Enabled() {
		t.Errorf("defaults: %+v", c)
	}
}

func TestLoadConfig_RefusesBlacklistFile(t *testing.T) {
	cleanEnv(t)
	for _, v := range []string{"/etc/smscgw/blacklist.txt", ""} {
		t.Setenv("GW_BLACKLIST_FILE", v)
		_, err := LoadConfig()
		wantAll(t, err, "GW_BLACKLIST_FILE", "Filters page", "filters.numbers")
	}
}

// Every removed variable stops the start, also when it is empty, and says
// what replaced it. All that are set are named at once, without their values.
func TestLoadConfig_RemovedVariables(t *testing.T) {
	removed := []string{"GW_SMSC_HOST", "GW_SMSC_PORT", "GW_SMSC_SYSTEM_ID", "GW_SMSC_PASSWORD", "GW_SMSC_SOURCE_ADDR",
		"GW_SMSC_SOURCE_ADDR_TON", "GW_SMSC_SOURCE_ADDR_NPI", "GW_POOL_CONNECTIONS", "GW_POOL_WINDOW_SIZE", "GW_BIND_MODE",
		"GW_SMPP_VERSION", "GW_SERVER_PASSWORD", "GW_ALLOWED_ENGINES", "GW_CONGESTION_THRESHOLD", "GW_MAX_MESSAGES", "GW_DATA_DIR"}
	for _, name := range removed {
		t.Run(name, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(name, "")
			_, err := LoadConfig()
			wantAll(t, err, name+": removed")
		})
	}
	cleanEnv(t)
	for _, name := range removed {
		t.Setenv(name, "hunter2")
	}
	_, err := LoadConfig()
	wantAll(t, err, append(removed, "GW_BOOTSTRAP_FILE", "GW_BOOTSTRAP_CLIENTS")...)
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a value is in the error:\n%v", err)
	}
}

// Values that cannot be used stop the start: all of them are named at once,
// and none is repeated.
func TestLoadConfig_UnusableValues(t *testing.T) {
	cleanEnv(t)
	t.Setenv("GW_DATABASE_URL", "")
	bad := []string{"GW_FORWARD_WORKERS", "GW_RATE_LIMIT_TPS", "GW_MESSAGE_TTL_HOURS", "GW_BIND_FAIL_WINDOW",
		"GW_DEVICE_TUNNEL_REDIRECT", "GW_HTTP_PLAINTEXT", "GW_5G_WINDOW", "GW_5G_OAUTH2", "GW_5G_TIMEOUT",
		"GW_5G_RETRY_SCHEDULE_SEC", "GW_5G_PEERS", "GW_MODE"}
	for _, k := range bad {
		t.Setenv(k, "s3cret")
	}
	_, err := LoadConfig()
	wantAll(t, err, append(bad, "GW_DATABASE_URL is required")...)
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("a value is in the error:\n%v", err)
	}
}

func TestLoadConfig_Ranges(t *testing.T) {
	for _, c := range []struct {
		name, value string
		ok          bool
	}{
		{"GW_FORWARD_WORKERS", "0", false},
		{"GW_FORWARD_WORKERS", " 8 ", true},
		{"GW_FORWARD_WORKERS", "8.5", false},
		{"GW_MAX_SUBMIT_RETRIES", "0", true},
		{"GW_MAX_SUBMIT_RETRIES", "-1", false},
		{"GW_CLEANUP_INTERVAL_MIN", "0", false}, // a ticker needs a period
		{"GW_MESSAGE_TTL_HOURS", "2147483647", false},
		{"GW_BIND_FAIL_WINDOW", "90", true},
		{"GW_BIND_FAIL_WINDOW", "2m", true},
		{"GW_BIND_FAIL_WINDOW", "0s", false},
		{"GW_BIND_FAIL_WINDOW", "-5", false},
		{"GW_DEVICE_TUNNEL_REDIRECT", "ON", true},
		{"GW_DEVICE_TUNNEL_REDIRECT", "2", false},
		{"GW_RATE_LIMIT_TPS", "", true}, // empty is unset
	} {
		t.Run(c.name+"="+c.value, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv(c.name, c.value)
			_, err := LoadConfig()
			if c.ok && err != nil {
				t.Fatal(err)
			}
			if !c.ok {
				wantAll(t, err, c.name)
			}
		})
	}
}

// The SMPP certificate is not used for the HTTP server, and a gateway that had
// HTTPS that way does not start serving plain HTTP instead.
func TestLoadConfig_HTTPTLS(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		want string // "" = starts
	}{
		{"none", nil, ""},
		{"SMPP only", map[string]string{"GW_TLS_CERT": "a", "GW_TLS_KEY": "b"}, "GW_HTTP_TLS_CERT is not"},
		{"SMPP only, meant", map[string]string{"GW_TLS_CERT": "a", "GW_TLS_KEY": "b", "GW_HTTP_PLAINTEXT": "true"}, ""},
		{"both", map[string]string{"GW_TLS_CERT": "a", "GW_TLS_KEY": "b", "GW_HTTP_TLS_CERT": "c", "GW_HTTP_TLS_KEY": "d"}, ""},
		{"HTTP cert without key", map[string]string{"GW_HTTP_TLS_CERT": "c"}, "go together"},
		{"SMPP key without cert", map[string]string{"GW_TLS_KEY": "b"}, "GW_TLS_CERT and GW_TLS_KEY go together"},
		{"contradiction", map[string]string{"GW_HTTP_TLS_CERT": "c", "GW_HTTP_TLS_KEY": "d", "GW_HTTP_PLAINTEXT": "1"}, "exclude each other"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cleanEnv(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			_, err := LoadConfig()
			if c.want == "" && err != nil {
				t.Fatal(err)
			}
			if c.want != "" {
				wantAll(t, err, c.want)
			}
		})
	}
}

// An entry without a colon can be a part of a password: it is not repeated.
func TestBootstrapClients_ErrorWithoutTheEntry(t *testing.T) {
	_, err := BootstrapClients(NewConnectionConfigStore(openTestStore(t)), []string{"a:b", "s3cr3t"})
	wantAll(t, err, "GW_BOOTSTRAP_CLIENTS", "entry 2")
	if strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("the entry is in the error: %v", err)
	}
}
