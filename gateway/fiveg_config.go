package gateway

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/idnteq/go-smsc/sbi"
)

// FiveGPoolName is the reserved pool name of the 5G module in MT routes.
const FiveGPoolName = "5g"

// Domains of MT delivery in the 5G module.
const (
	DomainIMS = "ims" // IP-SM-GW (SMS over IP), or the SMS Router in front of it
	DomainNAS = "nas" // SMSF (SMS over NAS)
)

// Conditions on which the 5G module hands a message to the route's next pool
// (GW_5G_FALLBACK_ON).
const (
	FallbackNoUDM       = "no_udm"       // no UDM found, or it cannot be reached (TS 23.540 5.1.2 step 2b)
	FallbackNotSBI      = "not_sbi"      // the serving node does not support SMS over SBI: MAP or Diameter needed
	FallbackUnknownUser = "unknown_user" // the UDM does not know the subscriber
	FallbackAbsent      = "absent"       // the UDM has no node for the subscriber (ABSENT_SUBSCRIBER_SM)
)

var fallbackConditions = []string{FallbackNoUDM, FallbackNotSBI, FallbackUnknownUser, FallbackAbsent}

// FiveGConfig configures the 5G service based SMS module (GW_5G_*). The
// module is off while SBIAddr is empty.
type FiveGConfig struct {
	SBIAddr        string   // GW_5G_SBI_ADDR: listen address of the SBI server (MO, notifications)
	SBIURI         string   // GW_5G_SBI_URI: apiRoot under which peers reach that server
	TLSCertFile    string   // GW_5G_TLS_CERT
	TLSKeyFile     string   // GW_5G_TLS_KEY
	TLSCAFile      string   // GW_5G_TLS_CA: roots for https peers (system roots when empty)
	ClientCertFile string   // GW_5G_TLS_CLIENT_CERT: client certificate towards https peers
	ClientKeyFile  string   // GW_5G_TLS_CLIENT_KEY
	ClientCAFile   string   // GW_5G_TLS_CLIENT_CA: with it the server requires peer certificates signed by these CAs (mutual TLS)
	PlaintextCIDRs []string // GW_5G_PLAINTEXT_CIDRS: where h2c may listen besides loopback

	GMSCInstanceID  string // GW_5G_GMSC_INSTANCE_ID (UUID; generated and stored when empty)
	IWMSCInstanceID string // GW_5G_IWMSC_INSTANCE_ID
	PLMN            string // GW_5G_PLMN: mcc-mnc of the NF profiles
	SCAddress       string // GW_5G_SC_ADDRESS: E.164 digits of the service centre

	NRFURI   string // GW_5G_NRF_URI: NRF apiRoot; empty = no NRF
	OAuth2   bool   // GW_5G_OAUTH2: access tokens from the NRF
	UDMURI   string // GW_5G_UDM_URI: UDM apiRoot, instead of discovery
	Peers    []StaticPeer
	PeerPort int // GW_5G_PEER_PORT: port of peers the UDM names by FQDN or address (0: the scheme's)

	PeerScheme   string   // GW_5G_PEER_SCHEME: http or https, for those peers
	DomainOrder  []string // GW_5G_DOMAIN_ORDER
	AccessOrder  []string // GW_5G_ACCESS_ORDER: 3gpp, non3gpp
	FallbackOn   []string // GW_5G_FALLBACK_ON
	MTPayload    string   // GW_5G_MT_PAYLOAD: rp or cp
	Timeout      time.Duration
	MTTimeout    time.Duration
	Window       int
	ReportStatus string // GW_5G_REPORT_DELIVERY_STATUS: never or failure
	AlertTTL     time.Duration
	MOReport     bool // GW_5G_MO_STATUS_REPORT

	// Delivery policy of the "5g" pool (docs/delivery-retry.md).
	RequestAlert     bool
	RetryScheduleSec []int
	RetryMaxAgeMin   int
	AlertFallbackMin int
}

// StaticPeer is a peer NF configured with its apiRoot (GW_5G_PEERS):
// "TYPE=uri" for any instance of the type, "TYPE/instanceId=uri" for one.
type StaticPeer struct {
	NFType     string `json:"nf_type"`
	InstanceID string `json:"instance_id,omitempty"`
	Root       string `json:"api_root"`
}

// Enabled reports whether the 5G module is on.
func (c FiveGConfig) Enabled() bool { return c.SBIAddr != "" }

// loadFiveGConfig reads GW_5G_*. Malformed values are kept as errors for
// Validate, so the gateway refuses to start with them.
func loadFiveGConfig() (FiveGConfig, error) {
	var errs []error
	intv := func(key string, def int) int {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a number", key, v))
		}
		return n
	}
	boolv := func(key string, def bool) bool {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			return def
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not true or false", key, v))
		}
		return b
	}
	durv := func(key string, def time.Duration) time.Duration {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a duration", key, v))
		}
		return d
	}
	listv := func(key, def string) []string {
		v := os.Getenv(key)
		if strings.TrimSpace(v) == "" {
			v = def
		}
		return splitTrim(v)
	}
	c := FiveGConfig{
		SBIAddr:         strings.TrimSpace(os.Getenv("GW_5G_SBI_ADDR")),
		SBIURI:          strings.TrimSpace(os.Getenv("GW_5G_SBI_URI")),
		TLSCertFile:     os.Getenv("GW_5G_TLS_CERT"),
		TLSKeyFile:      os.Getenv("GW_5G_TLS_KEY"),
		TLSCAFile:       os.Getenv("GW_5G_TLS_CA"),
		ClientCertFile:  os.Getenv("GW_5G_TLS_CLIENT_CERT"),
		ClientKeyFile:   os.Getenv("GW_5G_TLS_CLIENT_KEY"),
		ClientCAFile:    os.Getenv("GW_5G_TLS_CLIENT_CA"),
		PlaintextCIDRs:  splitTrim(os.Getenv("GW_5G_PLAINTEXT_CIDRS")),
		GMSCInstanceID:  strings.TrimSpace(os.Getenv("GW_5G_GMSC_INSTANCE_ID")),
		IWMSCInstanceID: strings.TrimSpace(os.Getenv("GW_5G_IWMSC_INSTANCE_ID")),
		PLMN:            strings.TrimSpace(os.Getenv("GW_5G_PLMN")),
		SCAddress:       strings.TrimPrefix(strings.TrimSpace(os.Getenv("GW_5G_SC_ADDRESS")), "+"),
		NRFURI:          strings.TrimSpace(os.Getenv("GW_5G_NRF_URI")),
		OAuth2:          boolv("GW_5G_OAUTH2", false),
		UDMURI:          strings.TrimSpace(os.Getenv("GW_5G_UDM_URI")),
		PeerPort:        intv("GW_5G_PEER_PORT", 0),
		PeerScheme:      strings.TrimSpace(getEnv("GW_5G_PEER_SCHEME", "https")),
		DomainOrder:     listv("GW_5G_DOMAIN_ORDER", "ims,nas"),
		AccessOrder:     listv("GW_5G_ACCESS_ORDER", "3gpp,non3gpp"),
		FallbackOn:      listv("GW_5G_FALLBACK_ON", strings.Join(fallbackConditions, ",")),
		MTPayload:       strings.TrimSpace(getEnv("GW_5G_MT_PAYLOAD", "rp")),
		Timeout:         durv("GW_5G_TIMEOUT", 10*time.Second),
		MTTimeout:       durv("GW_5G_MT_TIMEOUT", 60*time.Second),
		Window:          intv("GW_5G_WINDOW", 1000),
		ReportStatus:    strings.TrimSpace(getEnv("GW_5G_REPORT_DELIVERY_STATUS", "never")),
		AlertTTL:        durv("GW_5G_ALERT_TTL", 24*time.Hour),
		MOReport:        boolv("GW_5G_MO_STATUS_REPORT", true),

		RequestAlert:     boolv("GW_5G_REQUEST_ALERT", false),
		RetryMaxAgeMin:   intv("GW_5G_RETRY_MAX_AGE_MIN", 0),
		AlertFallbackMin: intv("GW_5G_ALERT_FALLBACK_MIN", 0),
	}
	for _, s := range splitTrim(os.Getenv("GW_5G_RETRY_SCHEDULE_SEC")) {
		n, err := strconv.Atoi(s)
		if err != nil {
			errs = append(errs, fmt.Errorf("GW_5G_RETRY_SCHEDULE_SEC: %q is not a number", s))
			continue
		}
		c.RetryScheduleSec = append(c.RetryScheduleSec, n)
	}
	for _, p := range splitTrim(os.Getenv("GW_5G_PEERS")) {
		sp, err := parseStaticPeer(p)
		if err != nil {
			errs = append(errs, fmt.Errorf("GW_5G_PEERS: %w", err))
			continue
		}
		c.Peers = append(c.Peers, sp)
	}
	return c, errors.Join(errs...)
}

// peerTypes may be static peers; the UDM is GW_5G_UDM_URI.
var peerTypes = []string{sbi.NFTypeSMSF, sbi.NFTypeIPSMGW, sbi.NFTypeSMSRtr}

func parseStaticPeer(s string) (StaticPeer, error) {
	k, root, ok := strings.Cut(s, "=")
	if !ok {
		return StaticPeer{}, fmt.Errorf("%q: want TYPE=uri or TYPE/instanceId=uri", s)
	}
	t, id, _ := strings.Cut(strings.TrimSpace(k), "/")
	if !slices.Contains(peerTypes, t) {
		return StaticPeer{}, fmt.Errorf("%q: type must be one of %s", s, strings.Join(peerTypes, ", "))
	}
	if err := checkRoot(strings.TrimSpace(root)); err != nil {
		return StaticPeer{}, fmt.Errorf("%q: %w", s, err)
	}
	return StaticPeer{NFType: t, InstanceID: strings.TrimSpace(id), Root: strings.TrimSuffix(strings.TrimSpace(root), "/")}, nil
}

// checkRoot checks an apiRoot: http or https, a host, no query.
func checkRoot(root string) error {
	u, err := url.Parse(root)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q is not an apiRoot (http:// or https://, a host, an optional path)", root)
	}
	return nil
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Validate refuses a configuration the module cannot run with.
func (c *FiveGConfig) Validate() error {
	if !c.Enabled() {
		return nil
	}
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if _, _, err := net.SplitHostPort(c.SBIAddr); err != nil {
		bad("GW_5G_SBI_ADDR %q: %v", c.SBIAddr, err)
	}
	if c.SBIURI == "" {
		host, _, _ := net.SplitHostPort(c.SBIAddr)
		if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
			bad("GW_5G_SBI_URI is required when GW_5G_SBI_ADDR has no specific host: peers need an address to call back")
		}
	} else if err := checkRoot(c.SBIURI); err != nil {
		bad("GW_5G_SBI_URI: %v", err)
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		bad("GW_5G_TLS_CERT and GW_5G_TLS_KEY go together")
	}
	if c.ClientCAFile != "" && c.TLSCertFile == "" {
		bad("GW_5G_TLS_CLIENT_CA needs GW_5G_TLS_CERT: client certificates are checked in TLS")
	}
	if (c.ClientCertFile == "") != (c.ClientKeyFile == "") {
		bad("GW_5G_TLS_CLIENT_CERT and GW_5G_TLS_CLIENT_KEY go together")
	}
	for _, cidr := range c.PlaintextCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			bad("GW_5G_PLAINTEXT_CIDRS: %v", err)
		}
	}
	for k, v := range map[string]string{"GW_5G_GMSC_INSTANCE_ID": c.GMSCInstanceID, "GW_5G_IWMSC_INSTANCE_ID": c.IWMSCInstanceID} {
		if v != "" && !uuidRe.MatchString(v) {
			bad("%s %q: an NF instance id is a UUID", k, v)
		}
	}
	if c.GMSCInstanceID != "" && c.GMSCInstanceID == c.IWMSCInstanceID {
		bad("GW_5G_GMSC_INSTANCE_ID and GW_5G_IWMSC_INSTANCE_ID must differ: they are two NF instances")
	}
	if c.PLMN != "" {
		if _, err := sbi.ParsePlmnID(c.PLMN); err != nil {
			bad("GW_5G_PLMN: %v", err)
		}
	}
	if len(c.SCAddress) < 5 || len(c.SCAddress) > 15 || !allDigits(c.SCAddress) {
		bad("GW_5G_SC_ADDRESS is required: the service centre's E.164 number, 5 to 15 digits (RP-OA of MT, SC address of MO, iwmscInfo.scNumber)")
	}
	if c.NRFURI != "" {
		if err := checkRoot(c.NRFURI); err != nil {
			bad("GW_5G_NRF_URI: %v", err)
		}
	} else if c.OAuth2 {
		bad("GW_5G_OAUTH2 needs GW_5G_NRF_URI: the NRF issues the tokens")
	}
	if c.UDMURI != "" {
		if err := checkRoot(c.UDMURI); err != nil {
			bad("GW_5G_UDM_URI: %v", err)
		}
	}
	if c.NRFURI == "" && c.UDMURI == "" {
		bad("GW_5G_NRF_URI or GW_5G_UDM_URI is required: the module needs a UDM")
	}
	if c.PeerScheme != "http" && c.PeerScheme != "https" {
		bad("GW_5G_PEER_SCHEME must be http or https")
	}
	if c.PeerPort < 0 || c.PeerPort > 65535 {
		bad("GW_5G_PEER_PORT must be 0 to 65535")
	}
	if err := checkOrder("GW_5G_DOMAIN_ORDER", c.DomainOrder, []string{DomainIMS, DomainNAS}); err != nil {
		errs = append(errs, err)
	}
	if err := checkOrder("GW_5G_ACCESS_ORDER", c.AccessOrder, []string{"3gpp", "non3gpp"}); err != nil {
		errs = append(errs, err)
	}
	for _, f := range c.FallbackOn {
		if f != "none" && !slices.Contains(fallbackConditions, f) {
			bad("GW_5G_FALLBACK_ON: %q is not one of %s, or none", f, strings.Join(fallbackConditions, ", "))
		}
	}
	if slices.Contains(c.FallbackOn, "none") {
		if len(c.FallbackOn) > 1 {
			bad("GW_5G_FALLBACK_ON: none cannot be combined with conditions")
		}
	}
	if c.MTPayload != "rp" && c.MTPayload != "cp" {
		bad("GW_5G_MT_PAYLOAD must be rp (RP-DATA) or cp (CP-DATA around it)")
	}
	if c.Timeout <= 0 || c.MTTimeout <= 0 || c.AlertTTL <= 0 {
		bad("GW_5G_TIMEOUT, GW_5G_MT_TIMEOUT and GW_5G_ALERT_TTL must be positive")
	}
	if c.Window < 1 {
		bad("GW_5G_WINDOW must be 1 or more")
	}
	if c.ReportStatus != "never" && c.ReportStatus != "failure" {
		bad("GW_5G_REPORT_DELIVERY_STATUS must be never or failure")
	}
	if err := c.poolConfig().validateDelivery(); err != nil {
		bad("GW_5G_RETRY_*: %v", err)
	}
	return errors.Join(errs...)
}

func checkOrder(key string, list, allowed []string) error {
	if len(list) == 0 {
		return fmt.Errorf("%s: at least one of %s", key, strings.Join(allowed, ", "))
	}
	seen := map[string]bool{}
	for _, v := range list {
		if !slices.Contains(allowed, v) {
			return fmt.Errorf("%s: %q is not one of %s", key, v, strings.Join(allowed, ", "))
		}
		if seen[v] {
			return fmt.Errorf("%s: %q is listed twice", key, v)
		}
		seen[v] = true
	}
	return nil
}

func allDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// poolConfig is the "5g" pool's delivery settings as a pool configuration, so
// that its policy is made like every other one.
func (c *FiveGConfig) poolConfig() *SouthboundPoolConfig {
	return &SouthboundPoolConfig{
		Name:                  FiveGPoolName,
		ResponseAfterDelivery: true,
		InterfaceVersion:      "5.0",
		ResponseTimeoutSec:    int((c.MTTimeout + c.Timeout*3 + 5*time.Second) / time.Second),
		WindowSize:            c.Window,
		RequestAlert:          c.RequestAlert,
		RetryScheduleSec:      c.RetryScheduleSec,
		RetryMaxAgeMin:        c.RetryMaxAgeMin,
		AlertFallbackMin:      c.AlertFallbackMin,
	}
}

// fallbackOn reports whether the module hands a message on for condition.
func (c *FiveGConfig) fallbackOn(cond string) bool { return slices.Contains(c.FallbackOn, cond) }

// serverTLS loads the SBI server's certificate, nil for h2c.
func (c *FiveGConfig) serverTLS() (*tls.Config, error) {
	t, err := LoadTLSConfig(c.TLSCertFile, c.TLSKeyFile)
	if err != nil || t == nil {
		return t, err
	}
	t.NextProtos = []string{"h2"}
	if c.ClientCAFile != "" {
		pem, err := os.ReadFile(c.ClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("GW_5G_TLS_CLIENT_CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("GW_5G_TLS_CLIENT_CA: no certificate in the file")
		}
		t.ClientCAs = pool
		t.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return t, nil
}

// clientTLS is the TLS configuration towards https peers.
func (c *FiveGConfig) clientTLS() (*tls.Config, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.TLSCAFile != "" {
		pem, err := os.ReadFile(c.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("GW_5G_TLS_CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("GW_5G_TLS_CA: no certificate in the file")
		}
		t.RootCAs = pool
	}
	if c.ClientCertFile != "" {
		cert, err := tls.LoadX509KeyPair(c.ClientCertFile, c.ClientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("GW_5G_TLS_CLIENT_CERT: %w", err)
		}
		t.Certificates = []tls.Certificate{cert}
	}
	return t, nil
}

// sbiRoot is the apiRoot peers reach the SBI server under.
func (c *FiveGConfig) sbiRoot() string {
	if c.SBIURI != "" {
		return strings.TrimSuffix(c.SBIURI, "/")
	}
	scheme := "http"
	if c.TLSCertFile != "" {
		scheme = "https"
	}
	return scheme + "://" + c.SBIAddr
}
