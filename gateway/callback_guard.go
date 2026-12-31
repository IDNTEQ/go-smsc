package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// CallbackPolicy decides where HTTP callbacks may go: MO routes with an http
// target and the REST API's callback_url. Public addresses are allowed.
// Loopback, private, link-local (169.254.169.254 included), unspecified,
// multicast and other internal or reserved addresses are refused unless
// GW_CALLBACK_ALLOW lists them, as an address, a network or a host name.
//
// A URL is checked when it is configured (MO route, REST submit) and again
// at every connection, against the address actually dialled, so a name that
// later resolves elsewhere (DNS rebinding) is still refused. Redirects are
// not followed.
type CallbackPolicy struct {
	nets  []netip.Prefix
	hosts map[string]bool

	lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)
	limit  time.Duration // for the lookups of one CheckURLs
}

// internalNets are the reserved networks refused besides those the netip
// predicates cover (loopback, private, link-local, multicast, unspecified).
var internalNets = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, broadcast
	netip.MustParsePrefix("::/96"),          // IPv4-compatible
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64
	netip.MustParsePrefix("64:ff9b:1::/48"), // local NAT64
	netip.MustParsePrefix("2002::/16"),      // 6to4 (embeds an IPv4 address)
}

// internalAddr reports whether ip is not a public unicast address.
func internalAddr(ip netip.Addr) bool {
	ip = ip.WithZone("").Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return true
	}
	for _, n := range internalNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// NewCallbackPolicy reads the GW_CALLBACK_ALLOW entries: addresses
// (127.0.0.1), networks (10.1.0.0/16) or host names (hooks.internal).
func NewCallbackPolicy(allow []string) (*CallbackPolicy, error) {
	p := &CallbackPolicy{hosts: map[string]bool{}, lookup: net.DefaultResolver.LookupNetIP, limit: 10 * time.Second}
	for _, e := range allow {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if pfx, err := netip.ParsePrefix(e); err == nil {
			p.nets = append(p.nets, pfx.Masked())
			continue
		}
		if ip, err := netip.ParseAddr(e); err == nil {
			ip = ip.WithZone("").Unmap()
			p.nets = append(p.nets, netip.PrefixFrom(ip, ip.BitLen()))
			continue
		}
		if !validHostName(e) {
			return nil, fmt.Errorf("GW_CALLBACK_ALLOW %q: an address, a network (CIDR) or a host name", e)
		}
		p.hosts[normHost(e)] = true
	}
	return p, nil
}

func normHost(h string) string { return strings.TrimSuffix(strings.ToLower(h), ".") }

// validHostName accepts letters, digits, hyphens and dots, as in DNS names.
func validHostName(h string) bool {
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !hostRune(r) {
				return false
			}
		}
	}
	return true
}

// hostRune: a letter, a digit or a hyphen.
func hostRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'
}

// allowedIP reports whether a callback may connect to ip.
func (p *CallbackPolicy) allowedIP(ip netip.Addr) bool {
	ip = ip.WithZone("").Unmap()
	for _, n := range p.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return !internalAddr(ip)
}

// refused is the error for an address a callback may not reach.
func refused(target string, ip netip.Addr) error {
	return fmt.Errorf("callback to %s refused: %s is an internal address (allow it with GW_CALLBACK_ALLOW)", target, ip)
}

// CheckURL checks a callback URL when it is configured: http or https, with a
// host that is listed in GW_CALLBACK_ALLOW or whose addresses are all
// allowed now. A name that does not resolve now is accepted; the connection
// is checked again when the callback is sent.
func (p *CallbackPolicy) CheckURL(ctx context.Context, raw string) error {
	host, err := p.checkForm(raw)
	if err != nil || host == "" {
		return err
	}
	return p.checkHost(ctx, host)
}

// errCallbackLookup: the hosts of a request's callback URLs took too long.
var errCallbackLookup = errors.New("the callback hosts could not be looked up in time")

// lookupsAtOnce is how many hosts CheckURLs looks up at the same time.
const lookupsAtOnce = 16

// CheckURLs is CheckURL for all callback URLs of one request. Each host is
// looked up once, and all lookups together are limited, so that the client
// gets its answer before the HTTP server gives up: errCallbackLookup when the
// time was not enough.
func (p *CallbackPolicy) CheckURLs(ctx context.Context, urls []string) error {
	hosts := map[string]bool{}
	for _, raw := range urls {
		host, err := p.checkForm(raw)
		if err != nil {
			return err
		}
		if host != "" {
			hosts[strings.ToLower(host)] = true // a final dot stays: it skips the DNS search list
		}
	}
	ctx, cancel := context.WithTimeout(ctx, p.limit)
	defer cancel()
	slots, errs := make(chan struct{}, lookupsAtOnce), make(chan error, len(hosts))
	for host := range hosts {
		go func() {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				errs <- nil
				return
			}
			defer func() { <-slots }()
			errs <- p.checkHost(ctx, host)
		}()
	}
	for range len(hosts) {
		if err := <-errs; err != nil {
			return err // the others end with ctx
		}
	}
	if ctx.Err() != nil {
		return errCallbackLookup
	}
	return nil
}

// checkForm checks what needs no lookup. It returns the host to look up, ""
// when there is nothing left to check.
func (p *CallbackPolicy) checkForm(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("a callback URL must be http or https with a host")
	}
	host := u.Hostname()
	if p.hosts[normHost(host)] {
		return "", nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !p.allowedIP(ip) {
			return "", refused(host, ip)
		}
		return "", nil
	}
	return host, nil
}

// checkHost looks a host up. One without an answer is accepted.
func (p *CallbackPolicy) checkHost(ctx context.Context, host string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := p.lookup(ctx, "ip", host)
	if err != nil {
		return nil
	}
	for _, ip := range addrs {
		if !p.allowedIP(ip) {
			return refused(host, ip)
		}
	}
	return nil
}

// control runs on every connection a callback opens, with the address that is
// actually dialled.
func (p *CallbackPolicy) control(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("callback to %s refused: not an IP address", host)
	}
	if !p.allowedIP(ip) {
		return refused(address, ip)
	}
	return nil
}

// Client returns the HTTP client for callbacks: every connection is checked
// against the policy (hosts listed by name excepted), no proxy from the
// environment is used, and redirects are not followed (a 3xx answer counts
// as a failed callback).
func (p *CallbackPolicy) Client(timeout time.Duration) *http.Client {
	checked := &net.Dialer{Timeout: 5 * time.Second, Control: p.control}
	listed := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, _, err := net.SplitHostPort(addr); err == nil && p.hosts[normHost(host)] {
				return listed.DialContext(ctx, network, addr)
			}
			return checked.DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   webhookMax,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
