package gateway

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all SMSC Gateway configuration.
type Config struct {
	// Instance names this gateway in the stage metrics (GW_INSTANCE). Empty:
	// the SMPP listen address, with the host name if it has no host.
	Instance string

	// Northbound (server) — accepts engine connections
	ListenAddr     string
	AllowedEngines []string // system_id whitelist (empty = allow all)
	ServerSystemID string   // system_id to present in bind_resp
	ServerPassword string   // password engines must present

	// BootstrapClients are "system_id:password" northbound accounts created at
	// startup if missing (GW_BOOTSTRAP_CLIENTS, comma-separated).
	BootstrapClients []string
	// BootstrapFile (GW_BOOTSTRAP_FILE) is a JSON file with southbound pools
	// and MT routes, applied at start: pools that do not exist yet are
	// created, routes are created or replaced by prefix. When set, the
	// single-pool GW_SMSC_* bootstrap is not used.
	BootstrapFile string

	// Southbound (client) — connects to real/mock SMSC
	SMSCHost       string
	SMSCPort       int
	SMSCSystemID   string
	SMSCPassword   string
	SMSCSourceAddr string
	// SMSCSourceAddrTON / NPI (decimal, 0 to 255) replace the TON and NPI
	// derived from SMSCSourceAddr; empty keeps the derived values.
	SMSCSourceAddrTON string
	SMSCSourceAddrNPI string

	// Pool settings
	PoolConnections int
	PoolWindowSize  int

	// Store
	DataDir         string
	MaxMessages     int
	MessageTTL      time.Duration
	CleanupInterval time.Duration

	// Retry
	RetryInterval     time.Duration
	MaxRetryAge       time.Duration
	ReconnectGraceSec int // seconds to wait for engine reconnect before fallback
	// RejectReceiptWaitMs: after a permanent submit refusal, how long to wait
	// for the SMSC failure receipt (with its details) before a synthetic one.
	RejectReceiptWaitMs int
	// EarlyReceiptWaitMs: how long a receipt whose SMSC message id is not
	// stored yet (it overtook its submit_sm_resp) waits for it.
	EarlyReceiptWaitMs int

	// Southbound submit retries
	MaxSubmitRetries    int           // max retries before synthetic failure DLR (0 = no retries)
	SubmitRetryInterval time.Duration // wait before a failed submit is sent again

	// Forwarding worker pool
	ForwardWorkers   int // goroutines for southbound forwarding, besides those that each pool adds (default 64)
	ForwardQueueSize int // bounded channel size (default 10000)

	RetryDrainLimit int // max entries per retry drain tick (default 200)

	// Rate limiting
	RateLimitTPS int // max submits/sec per connection (0 = unlimited)

	// CallbackAllow (GW_CALLBACK_ALLOW) lists the internal addresses,
	// networks and host names HTTP callbacks may reach; public addresses
	// need no entry (see CallbackPolicy).
	CallbackAllow []string

	// Failed northbound binds: an address with BindFailLimit failed binds
	// (wrong password, unknown account) within BindFailWindow is refused
	// until the window ends (GW_BIND_FAIL_LIMIT, 0 = no limit;
	// GW_BIND_FAIL_WINDOW).
	BindFailLimit  int
	BindFailWindow time.Duration

	// Keepalive / stale detection
	EnquireLinkSec int // seconds between enquire_link to engines (0 = disabled)
	IdleTimeoutSec int // close connections idle longer than this (0 = disabled)

	// TLS
	TLSCertFile string
	TLSKeyFile  string

	// REST API + Admin UI
	HTTPAddr        string // address for REST API + Admin UI server (default ":8080")
	HTTPTLSCertFile string // TLS cert for HTTP server (defaults to TLSCertFile)
	HTTPTLSKeyFile  string // TLS key for HTTP server (defaults to TLSKeyFile)

	// Admin
	JWTSecret string // secret for signing JWT tokens
	// IdentitySecretFile (GW_IDENTITY_SECRET_FILE) holds the key shared with
	// the IDNTEQ console; with it the console's signed identity header is
	// trusted. Empty: the header is ignored.
	IdentitySecretFile string
	// SecretKeyFile (GW_SECRET_KEY_FILE) holds the key that seals the
	// passwords of next-hop pools in the store. Empty: secret.key in the data
	// directory, made on the first start.
	SecretKeyFile string
	// AuditRetentionDays (GW_AUDIT_RETENTION_DAYS) is how long the audit log
	// keeps an entry (default 400).
	AuditRetentionDays int
	// Mode (GW_MODE) is "production" (default) or "lab"; the admin pages show it.
	Mode string

	// Shutdown
	DrainTimeoutSec int // max seconds to wait for in-flight during shutdown

	// Metrics
	MetricsAddr string

	// SMPP version negotiation
	SMPPVersion         string // "3.4" or "5.0", from GW_SMPP_VERSION (default "3.4")
	BindMode            string // "transceiver", "transmitter", "receiver", from GW_BIND_MODE (default "transceiver")
	CongestionThreshold int    // 0-99, from GW_CONGESTION_THRESHOLD (default 80)

	// Device gateway (GW_DEVICE_*): handset apps on a WebSocket as the
	// "device" route; off while Device.Addrs is empty.
	Device DeviceConfig

	// 5G service based SMS (GW_5G_*): the "5g" route; off while
	// FiveG.SBIAddr is empty. fiveGErr holds values that did not parse.
	FiveG    FiveGConfig
	fiveGErr error
}

// InstanceName is the instance label of the stage metrics: GW_INSTANCE, else
// the SMPP listen address with the host name where it has no host.
func (c Config) InstanceName() string {
	if c.Instance != "" {
		return c.Instance
	}
	host, port, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		return c.ListenAddr
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		if h, err := os.Hostname(); err == nil {
			host = h
		}
	}
	return net.JoinHostPort(host, port)
}

// Validate refuses settings the gateway cannot start with.
func (c Config) Validate() error {
	if err := checkRemovedEnv(); err != nil {
		return err
	}
	if c.Mode != "production" && c.Mode != "lab" {
		return fmt.Errorf("GW_MODE %q: production or lab", c.Mode)
	}
	if c.AuditRetentionDays < 1 {
		return fmt.Errorf("GW_AUDIT_RETENTION_DAYS must be 1 or more")
	}
	if _, err := NewCallbackPolicy(c.CallbackAllow); err != nil {
		return err
	}
	if c.fiveGErr != nil {
		return c.fiveGErr
	}
	return c.FiveG.Validate()
}

// removedEnv are variables an earlier version read, with what replaced them.
// The gateway does not start while one is set, so a setting that no longer
// applies cannot go unnoticed.
var removedEnv = []struct{ name, instead string }{
	{"GW_BLACKLIST_FILE", "Blocked numbers are kept in the store: paste the list into Block numbers on the Filters page or import it as filters.numbers in a configuration file (Configuration page, or POST /admin/api/config/preview and config/apply), then remove GW_BLACKLIST_FILE"},
}

func checkRemovedEnv() error {
	for _, r := range removedEnv {
		if _, set := os.LookupEnv(r.name); set {
			return fmt.Errorf("%s was removed and the gateway does not start while it is set. %s", r.name, r.instead)
		}
	}
	return nil
}

// IdentitySecret reads the key of GW_IDENTITY_SECRET_FILE: nil when not set,
// an error when the file cannot be read or the key is shorter than 32 bytes.
func (c Config) IdentitySecret() ([]byte, error) {
	if c.IdentitySecretFile == "" {
		return nil, nil
	}
	b, err := os.ReadFile(c.IdentitySecretFile)
	if err != nil {
		return nil, fmt.Errorf("GW_IDENTITY_SECRET_FILE: %w", err)
	}
	key := []byte(strings.TrimSpace(string(b)))
	if len(key) < 32 {
		return nil, fmt.Errorf("GW_IDENTITY_SECRET_FILE: the key must be 32 bytes or more")
	}
	return key, nil
}

// LoadConfig reads configuration from environment variables.
func LoadConfig() Config {
	allowed := splitList(getEnv("GW_ALLOWED_ENGINES", ""))
	fiveG, fiveGErr := loadFiveGConfig()

	return Config{
		FiveG:    fiveG,
		fiveGErr: fiveGErr,

		Instance:       getEnv("GW_INSTANCE", ""),
		ListenAddr:     getEnv("GW_LISTEN_ADDR", ":2776"),
		AllowedEngines: allowed,
		ServerSystemID: getEnv("GW_SERVER_SYSTEM_ID", "smscgw"),
		ServerPassword: getEnv("GW_SERVER_PASSWORD", "password"),

		BootstrapClients: splitList(getEnv("GW_BOOTSTRAP_CLIENTS", "")),
		BootstrapFile:    getEnv("GW_BOOTSTRAP_FILE", ""),

		SMSCHost:          getEnv("GW_SMSC_HOST", "localhost"),
		SMSCPort:          getEnvInt("GW_SMSC_PORT", 2775),
		SMSCSystemID:      getEnv("GW_SMSC_SYSTEM_ID", "smppclient"),
		SMSCPassword:      getEnv("GW_SMSC_PASSWORD", "password"),
		SMSCSourceAddr:    getEnv("GW_SMSC_SOURCE_ADDR", ""),
		SMSCSourceAddrTON: getEnv("GW_SMSC_SOURCE_ADDR_TON", ""),
		SMSCSourceAddrNPI: getEnv("GW_SMSC_SOURCE_ADDR_NPI", ""),

		PoolConnections: getEnvInt("GW_POOL_CONNECTIONS", 5),
		PoolWindowSize:  getEnvInt("GW_POOL_WINDOW_SIZE", defaultWindow),

		DataDir:         getEnv("GW_DATA_DIR", "/tmp/smscgw-data"),
		MaxMessages:     getEnvInt("GW_MAX_MESSAGES", 1000000),
		MessageTTL:      time.Duration(getEnvInt("GW_MESSAGE_TTL_HOURS", 24)) * time.Hour,
		CleanupInterval: time.Duration(getEnvInt("GW_CLEANUP_INTERVAL_MIN", 5)) * time.Minute,

		RetryInterval:       time.Duration(getEnvInt("GW_RETRY_INTERVAL_SEC", 5)) * time.Second,
		MaxRetryAge:         time.Duration(getEnvInt("GW_MAX_RETRY_AGE_MIN", 60)) * time.Minute,
		ReconnectGraceSec:   getEnvInt("GW_RECONNECT_GRACE_SEC", 60),
		RejectReceiptWaitMs: getEnvInt("GW_REJECT_RECEIPT_WAIT_MS", 3000),
		EarlyReceiptWaitMs:  getEnvInt("GW_EARLY_RECEIPT_WAIT_MS", 5000),

		MaxSubmitRetries:    getEnvInt("GW_MAX_SUBMIT_RETRIES", 3),
		SubmitRetryInterval: time.Duration(getEnvInt("GW_SUBMIT_RETRY_INTERVAL_SEC", 10)) * time.Second,

		ForwardWorkers:   getEnvInt("GW_FORWARD_WORKERS", 64),
		ForwardQueueSize: getEnvInt("GW_FORWARD_QUEUE_SIZE", 10000),
		RetryDrainLimit:  getEnvInt("GW_RETRY_DRAIN_LIMIT", 200),

		RateLimitTPS: getEnvInt("GW_RATE_LIMIT_TPS", 0),

		CallbackAllow: splitTrim(getEnv("GW_CALLBACK_ALLOW", "")),

		BindFailLimit:  getEnvInt("GW_BIND_FAIL_LIMIT", 10),
		BindFailWindow: getEnvDuration("GW_BIND_FAIL_WINDOW", time.Minute),

		EnquireLinkSec: getEnvInt("GW_ENQUIRE_LINK_SEC", 30),
		IdleTimeoutSec: getEnvInt("GW_IDLE_TIMEOUT_SEC", 120),

		TLSCertFile: getEnv("GW_TLS_CERT", ""),
		TLSKeyFile:  getEnv("GW_TLS_KEY", ""),

		HTTPAddr:        getEnv("GW_HTTP_ADDR", ":8080"),
		HTTPTLSCertFile: getEnv("GW_HTTP_TLS_CERT", ""),
		HTTPTLSKeyFile:  getEnv("GW_HTTP_TLS_KEY", ""),

		JWTSecret:          getEnv("GW_JWT_SECRET", ""),
		IdentitySecretFile: getEnv("GW_IDENTITY_SECRET_FILE", ""),
		SecretKeyFile:      getEnv("GW_SECRET_KEY_FILE", ""),
		AuditRetentionDays: getEnvInt("GW_AUDIT_RETENTION_DAYS", 400),
		Mode:               getEnv("GW_MODE", "production"),

		DrainTimeoutSec: getEnvInt("GW_DRAIN_TIMEOUT_SEC", 10),

		MetricsAddr: getEnv("GW_METRICS_ADDR", ":9090"),

		SMPPVersion:         getEnv("GW_SMPP_VERSION", "3.4"),
		BindMode:            getEnv("GW_BIND_MODE", "transceiver"),
		CongestionThreshold: getEnvInt("GW_CONGESTION_THRESHOLD", 80),

		Device: DeviceConfig{
			Addrs:          splitTrim(getEnv("GW_DEVICE_ADDR", "")),
			TLSCertFile:    getEnv("GW_DEVICE_TLS_CERT", ""),
			TLSKeyFile:     getEnv("GW_DEVICE_TLS_KEY", ""),
			PlaintextCIDRs: splitTrim(getEnv("GW_DEVICE_PLAINTEXT_CIDRS", "")),
			SCAddress:      getEnv("GW_DEVICE_SC_ADDRESS", ""),
			MTTimeout:      getEnvDuration("GW_DEVICE_MT_TIMEOUT", 30*time.Second),
			Hold:           getEnvDuration("GW_DEVICE_HOLD", 60*time.Second),
			TunnelTargets:  splitTrim(getEnv("GW_DEVICE_TUNNEL_TARGETS", "")),
			TunnelDefault:  getEnv("GW_DEVICE_TUNNEL_DEFAULT", ""),
			TunnelRedirect: getEnvBool("GW_DEVICE_TUNNEL_REDIRECT", false),
			BIPIdle:        getEnvDuration("GW_DEVICE_BIP_IDLE", 5*time.Minute),
		},
	}
}

// ParseAddrByte reads an optional TON or NPI: empty gives nil, otherwise a
// decimal number from 0 to 255.
func ParseAddrByte(name, v string) (*uint8, error) {
	if v == "" {
		return nil, nil
	}
	n, err := strconv.ParseUint(v, 10, 8)
	if err != nil {
		return nil, fmt.Errorf("%s %q: a number from 0 to 255", name, v)
	}
	b := uint8(n)
	return &b, nil
}

// getEnvDuration reads a Go duration ("30s", "5m") or whole seconds.
func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return fallback
}

// getEnvBool reads true/false, 1/0, yes/no.
func getEnvBool(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return fallback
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

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

// splitList splits a comma-separated list; an empty string gives nil.
func splitList(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}
