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
	OAuth2   bool   // GW_5G_OAUTH2: access tokens from the NRF, sent to peers and required from them
	NRFKeys  string // GW_5G_NRF_TOKEN_KEY: PEM file with the NRF's public keys or certificates, which sign the tokens
	SBIOpen  bool   // GW_5G_SBI_OPEN: serve requests without a token or a client certificate (closed networks, labs)
	UDMURI   string // GW_5G_UDM_URI: UDM apiRoot, instead of discovery
	Peers    []StaticPeer
	PeerPort int // GW_5G_PEER_PORT: port of peers the UDM names by FQDN or address (0: the scheme's)

	PeerScheme   string        // GW_5G_PEER_SCHEME: http or https, for those peers
	DomainOrder  []string      // GW_5G_DOMAIN_ORDER
	AccessOrder  []string      // GW_5G_ACCESS_ORDER: 3gpp, non3gpp
	FallbackOn   []string      // GW_5G_FALLBACK_ON
	MTPayload    string        // GW_5G_MT_PAYLOAD: rp or cp
	Heartbeat    time.Duration // GW_5G_HEARTBEAT: heart-beat timer proposed to the NRF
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

// loadFiveGConfig reads GW_5G_*.
func loadFiveGConfig(e *envReader) FiveGConfig {
	c := FiveGConfig{
		SBIAddr:         e.str("GW_5G_SBI_ADDR", ""),
		SBIURI:          e.str("GW_5G_SBI_URI", ""),
		TLSCertFile:     e.str("GW_5G_TLS_CERT", ""),
		TLSKeyFile:      e.str("GW_5G_TLS_KEY", ""),
		TLSCAFile:       e.str("GW_5G_TLS_CA", ""),
		ClientCertFile:  e.str("GW_5G_TLS_CLIENT_CERT", ""),
		ClientKeyFile:   e.str("GW_5G_TLS_CLIENT_KEY", ""),
		ClientCAFile:    e.str("GW_5G_TLS_CLIENT_CA", ""),
		PlaintextCIDRs:  e.list("GW_5G_PLAINTEXT_CIDRS", ""),
		GMSCInstanceID:  e.str("GW_5G_GMSC_INSTANCE_ID", ""),
		IWMSCInstanceID: e.str("GW_5G_IWMSC_INSTANCE_ID", ""),
		PLMN:            e.str("GW_5G_PLMN", ""),
		SCAddress:       strings.TrimPrefix(e.str("GW_5G_SC_ADDRESS", ""), "+"),
		NRFURI:          e.str("GW_5G_NRF_URI", ""),
		OAuth2:          e.boolean("GW_5G_OAUTH2", false),
		NRFKeys:         e.str("GW_5G_NRF_TOKEN_KEY", ""),
		SBIOpen:         e.boolean("GW_5G_SBI_OPEN", false),
		UDMURI:          e.str("GW_5G_UDM_URI", ""),
		PeerPort:        e.integer("GW_5G_PEER_PORT", 0, 0),
		PeerScheme:      e.str("GW_5G_PEER_SCHEME", "https"),
		DomainOrder:     e.list("GW_5G_DOMAIN_ORDER", "ims,nas"),
		AccessOrder:     e.list("GW_5G_ACCESS_ORDER", "3gpp,non3gpp"),
		FallbackOn:      e.list("GW_5G_FALLBACK_ON", strings.Join(fallbackConditions, ",")),
		MTPayload:       e.str("GW_5G_MT_PAYLOAD", "rp"),
		Heartbeat:       e.duration("GW_5G_HEARTBEAT", 10*time.Second),
		Timeout:         e.duration("GW_5G_TIMEOUT", 10*time.Second),
		MTTimeout:       e.duration("GW_5G_MT_TIMEOUT", 60*time.Second),
		Window:          e.integer("GW_5G_WINDOW", 5000, 1),
		ReportStatus:    e.str("GW_5G_REPORT_DELIVERY_STATUS", "never"),
		AlertTTL:        e.duration("GW_5G_ALERT_TTL", 24*time.Hour),
		MOReport:        e.boolean("GW_5G_MO_STATUS_REPORT", true),

		RequestAlert:     e.boolean("GW_5G_REQUEST_ALERT", false),
		RetryMaxAgeMin:   e.integer("GW_5G_RETRY_MAX_AGE_MIN", 0, 0),
		AlertFallbackMin: e.integer("GW_5G_ALERT_FALLBACK_MIN", 0, 0),
	}
	for _, s := range e.list("GW_5G_RETRY_SCHEDULE_SEC", "") {
		n, err := strconv.Atoi(s)
		if err != nil {
			e.bad("GW_5G_RETRY_SCHEDULE_SEC: must be whole numbers, comma-separated")
			break
		}
		c.RetryScheduleSec = append(c.RetryScheduleSec, n)
	}
	for _, p := range e.list("GW_5G_PEERS", "") {
		sp, err := parseStaticPeer(p)
		if err != nil {
			e.bad("GW_5G_PEERS: %w", err)
			continue
		}
		c.Peers = append(c.Peers, sp)
	}
	return c
}

// peerTypes may be static peers; the UDM is GW_5G_UDM_URI.
var peerTypes = []string{sbi.NFTypeSMSF, sbi.NFTypeIPSMGW, sbi.NFTypeSMSRtr}

func parseStaticPeer(s string) (StaticPeer, error) {
	k, root, ok := strings.Cut(s, "=")
	if !ok {
		return StaticPeer{}, errors.New("an entry without =: want TYPE=uri or TYPE/instanceId=uri")
	}
	t, id, _ := strings.Cut(strings.TrimSpace(k), "/")
	if !slices.Contains(peerTypes, t) {
		return StaticPeer{}, fmt.Errorf("%q: type must be one of %s", k, strings.Join(peerTypes, ", "))
	}
	if err := checkRoot(strings.TrimSpace(root)); err != nil {
		return StaticPeer{}, fmt.Errorf("%q: %w", k, err)
	}
	return StaticPeer{NFType: t, InstanceID: strings.TrimSpace(id), Root: strings.TrimSuffix(strings.TrimSpace(root), "/")}, nil
}

// checkRoot checks an apiRoot: http or https, a host, no credentials, no
// query. The error does not repeat the value, which could hold credentials.
func checkRoot(root string) error {
	u, err := url.Parse(root)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("not an apiRoot (http:// or https://, a host, an optional path)")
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
		if c.Heartbeat < time.Second || c.Heartbeat > 10*time.Minute || c.Heartbeat%time.Second != 0 {
			bad("GW_5G_HEARTBEAT must be 1s to 10m, in whole seconds")
		}
	} else if c.OAuth2 {
		bad("GW_5G_OAUTH2 needs GW_5G_NRF_URI: the NRF issues the tokens")
	}
	switch protected := c.OAuth2 || c.ClientCAFile != ""; {
	case !protected && !c.SBIOpen:
		bad("the 5G SBI server would accept MO messages from anyone who reaches it: set GW_5G_OAUTH2=true with GW_5G_NRF_TOKEN_KEY (access tokens), GW_5G_TLS_CLIENT_CA (mutual TLS), or GW_5G_SBI_OPEN=true if only the 5G core can reach it (a closed network, a lab)")
	case protected && c.SBIOpen:
		bad("GW_5G_SBI_OPEN excludes GW_5G_OAUTH2 and GW_5G_TLS_CLIENT_CA: the server is either open or protected")
	}
	if c.OAuth2 && c.NRFKeys == "" {
		bad("GW_5G_OAUTH2 needs GW_5G_NRF_TOKEN_KEY: the NRF's public key or certificate, to check the tokens of requests to go-smsc")
	}
	if !c.OAuth2 && c.NRFKeys != "" {
		bad("GW_5G_NRF_TOKEN_KEY has no effect without GW_5G_OAUTH2=true")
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

// tokenVerifier checks the access tokens of requests to the SMS-IWMSC, nil
// without OAuth2.
func (c *FiveGConfig) tokenVerifier() (*sbi.TokenVerifier, error) {
	if !c.OAuth2 {
		return nil, nil
	}
	pem, err := os.ReadFile(c.NRFKeys)
	if err != nil {
		return nil, fmt.Errorf("GW_5G_NRF_TOKEN_KEY: %w", err)
	}
	keys, err := sbi.ParsePublicKeys(pem)
	if err != nil {
		return nil, fmt.Errorf("GW_5G_NRF_TOKEN_KEY: %w", err)
	}
	var plmn *sbi.PlmnID
	if c.PLMN != "" {
		p, err := sbi.ParsePlmnID(c.PLMN)
		if err != nil {
			return nil, fmt.Errorf("GW_5G_PLMN: %w", err)
		}
		plmn = &p
	}
	v, err := sbi.NewTokenVerifier(keys, sbi.NFTypeSMSIWMSC, c.IWMSCInstanceID, plmn)
	if err != nil {
		return nil, fmt.Errorf("GW_5G_NRF_TOKEN_KEY: %w", err)
	}
	return v, nil
}

// auth names how the SBI server knows its peers, for the log and the admin
// page.
func (c *FiveGConfig) auth() []string {
	out := []string{}
	if c.OAuth2 {
		out = append(out, "oauth2")
	}
	if c.ClientCAFile != "" {
		out = append(out, "mtls")
	}
	if c.SBIOpen {
		out = append(out, "open")
	}
	return out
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
