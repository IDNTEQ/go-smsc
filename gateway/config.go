package gateway

import (
	"fmt"
	"net"
	"os"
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
	ServerSystemID string // system_id to present in bind_resp

	// BootstrapClients are "system_id:password" northbound accounts created at
	// startup if missing (GW_BOOTSTRAP_CLIENTS, comma-separated).
	BootstrapClients []string
	// BootstrapFile (GW_BOOTSTRAP_FILE) is a JSON file with southbound pools
	// and MT routes, applied at start: pools that do not exist yet are
	// created, routes are created or replaced by prefix.
	BootstrapFile string

	// Store
	DataDir         string // GW_DATA_DIR, required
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

	RetryDrainLimit int // stored receipts and MO per client and try (default 200)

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
	HTTPTLSCertFile string // GW_HTTP_TLS_CERT: TLS certificate of that server
	HTTPTLSKeyFile  string // GW_HTTP_TLS_KEY
	// HTTPPlaintext (GW_HTTP_PLAINTEXT) says that the HTTP server is meant to
	// run without TLS although the SMPP listener has it.
	HTTPPlaintext bool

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
	// DrainTimeoutSec is how long a stop waits for messages that are with a
	// pool. One delivery through a protocol gateway takes up to 50 s.
	DrainTimeoutSec int

	// Metrics
	MetricsAddr string

	// Device gateway (GW_DEVICE_*): handset apps on a WebSocket as the
	// "device" route; off while Device.Addrs is empty.
	Device DeviceConfig

	// 5G service based SMS (GW_5G_*): the "5g" route; off while
	// FiveG.SBIAddr is empty.
	FiveG FiveGConfig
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

// Validate refuses settings the gateway cannot start with, all at once.
func (c Config) Validate() error {
	var e envReader
	if c.DataDir == "" {
		e.bad("GW_DATA_DIR is required: the directory of the message store. It must survive a restart, or accepted messages are lost")
	}
	if c.Mode != "production" && c.Mode != "lab" {
		e.bad("GW_MODE: production or lab")
	}
	if c.AuditRetentionDays < 1 {
		e.bad("GW_AUDIT_RETENTION_DAYS must be 1 or more")
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		e.bad("GW_TLS_CERT and GW_TLS_KEY go together")
	}
	switch {
	case (c.HTTPTLSCertFile == "") != (c.HTTPTLSKeyFile == ""):
		e.bad("GW_HTTP_TLS_CERT and GW_HTTP_TLS_KEY go together")
	case c.HTTPTLSCertFile != "" && c.HTTPPlaintext:
		e.bad("GW_HTTP_PLAINTEXT and GW_HTTP_TLS_CERT exclude each other")
	case c.HTTPTLSCertFile == "" && !c.HTTPPlaintext && c.TLSCertFile != "":
		e.bad("GW_TLS_CERT is set but GW_HTTP_TLS_CERT is not: the SMPP certificate is not used for the HTTP server (REST API, admin UI). Set GW_HTTP_TLS_CERT and GW_HTTP_TLS_KEY, or GW_HTTP_PLAINTEXT=true to serve it without TLS")
	}
	if _, err := NewCallbackPolicy(c.CallbackAllow); err != nil {
		e.errs = append(e.errs, err)
	}
	if err := c.FiveG.Validate(); err != nil {
		e.errs = append(e.errs, err)
	}
	return e.err()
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

// LoadConfig reads the configuration from the environment and validates it.
// The error names every setting that is removed, malformed or missing; the
// gateway must not start with it.
func LoadConfig() (Config, error) {
	e := &envReader{}
	e.removed()
	c := Config{
		Instance:       e.str("GW_INSTANCE", ""),
		ListenAddr:     e.str("GW_LISTEN_ADDR", ":2776"),
		ServerSystemID: e.str("GW_SERVER_SYSTEM_ID", "smscgw"),

		BootstrapClients: e.list("GW_BOOTSTRAP_CLIENTS", ""),
		BootstrapFile:    e.str("GW_BOOTSTRAP_FILE", ""),

		DataDir:         e.str("GW_DATA_DIR", ""),
		MessageTTL:      e.units("GW_MESSAGE_TTL_HOURS", 24, 1, time.Hour),
		CleanupInterval: e.units("GW_CLEANUP_INTERVAL_MIN", 5, 1, time.Minute),

		RetryInterval:       e.units("GW_RETRY_INTERVAL_SEC", 5, 1, time.Second),
		MaxRetryAge:         e.units("GW_MAX_RETRY_AGE_MIN", 60, 1, time.Minute),
		ReconnectGraceSec:   e.integer("GW_RECONNECT_GRACE_SEC", 60, 0),
		RejectReceiptWaitMs: e.integer("GW_REJECT_RECEIPT_WAIT_MS", 3000, 0),
		EarlyReceiptWaitMs:  e.integer("GW_EARLY_RECEIPT_WAIT_MS", 5000, 1),

		MaxSubmitRetries:    e.integer("GW_MAX_SUBMIT_RETRIES", 3, 0),
		SubmitRetryInterval: e.units("GW_SUBMIT_RETRY_INTERVAL_SEC", 10, 0, time.Second),

		ForwardWorkers:   e.integer("GW_FORWARD_WORKERS", 64, 1),
		ForwardQueueSize: e.integer("GW_FORWARD_QUEUE_SIZE", 10000, 1),
		RetryDrainLimit:  e.integer("GW_RETRY_DRAIN_LIMIT", 200, 1),

		RateLimitTPS: e.integer("GW_RATE_LIMIT_TPS", 0, 0),

		CallbackAllow: e.list("GW_CALLBACK_ALLOW", ""),

		BindFailLimit:  e.integer("GW_BIND_FAIL_LIMIT", 10, 0),
		BindFailWindow: e.duration("GW_BIND_FAIL_WINDOW", time.Minute),

		EnquireLinkSec: e.integer("GW_ENQUIRE_LINK_SEC", 30, 0),
		IdleTimeoutSec: e.integer("GW_IDLE_TIMEOUT_SEC", 120, 0),

		TLSCertFile: e.str("GW_TLS_CERT", ""),
		TLSKeyFile:  e.str("GW_TLS_KEY", ""),

		HTTPAddr:        e.str("GW_HTTP_ADDR", ":8080"),
		HTTPTLSCertFile: e.str("GW_HTTP_TLS_CERT", ""),
		HTTPTLSKeyFile:  e.str("GW_HTTP_TLS_KEY", ""),
		HTTPPlaintext:   e.boolean("GW_HTTP_PLAINTEXT", false),

		JWTSecret:          e.str("GW_JWT_SECRET", ""),
		IdentitySecretFile: e.str("GW_IDENTITY_SECRET_FILE", ""),
		SecretKeyFile:      e.str("GW_SECRET_KEY_FILE", ""),
		AuditRetentionDays: e.integer("GW_AUDIT_RETENTION_DAYS", 400, 1),
		Mode:               e.str("GW_MODE", "production"),

		DrainTimeoutSec: e.integer("GW_DRAIN_TIMEOUT_SEC", 60, 0),

		MetricsAddr: e.str("GW_METRICS_ADDR", ":9090"),

		Device: DeviceConfig{
			Addrs:          e.list("GW_DEVICE_ADDR", ""),
			TLSCertFile:    e.str("GW_DEVICE_TLS_CERT", ""),
			TLSKeyFile:     e.str("GW_DEVICE_TLS_KEY", ""),
			PlaintextCIDRs: e.list("GW_DEVICE_PLAINTEXT_CIDRS", ""),
			SCAddress:      e.str("GW_DEVICE_SC_ADDRESS", ""),
			MTTimeout:      e.duration("GW_DEVICE_MT_TIMEOUT", 30*time.Second),
			Hold:           e.duration("GW_DEVICE_HOLD", 60*time.Second),
			TunnelTargets:  e.list("GW_DEVICE_TUNNEL_TARGETS", ""),
			TunnelDefault:  e.str("GW_DEVICE_TUNNEL_DEFAULT", ""),
			TunnelRedirect: e.boolean("GW_DEVICE_TUNNEL_REDIRECT", false),
			BIPIdle:        e.duration("GW_DEVICE_BIP_IDLE", 5*time.Minute),
		},
		FiveG: loadFiveGConfig(e),
	}
	if err := c.Validate(); err != nil {
		e.errs = append(e.errs, err)
	}
	return c, e.err()
}
