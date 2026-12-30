package sbi

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// NF types (TS 29.510 6.1.6.3.3).
const (
	NFTypeNRF      = "NRF"
	NFTypeUDM      = "UDM"
	NFTypeSMSF     = "SMSF"
	NFTypeSMSGMSC  = "SMS_GMSC"
	NFTypeSMSIWMSC = "SMS_IWMSC"
	NFTypeIPSMGW   = "IP_SM_GW"
	NFTypeSMSRtr   = "SMS_ROUTER"
)

// Service names (TS 29.510 6.1.6.3.11 and the API names of the services).
const (
	ServiceNudmUECM    = "nudm-uecm"
	ServiceNudmSDM     = "nudm-sdm"
	ServiceNudmEE      = "nudm-ee"
	ServiceNudmRSDS    = "nudm-rsds"
	ServiceNsmsfSMS    = "nsmsf-sms"
	ServiceNipsmgwSMS  = "nipsmgw-smservice"
	ServiceNrouterSMS  = "nrouter-smservice"
	ServiceNiwmscSMS   = "niwmsc-smservice"
	ServiceNnrfNFM     = "nnrf-nfm"
	ServiceNnrfDisc    = "nnrf-disc"
	apiVersionNsmsf    = "v2"
	apiVersionNipsmgw  = "v1"
	apiVersionNiwmsc   = "v1"
	apiVersionNudmUECM = "v1"
)

// PlmnID is a PLMN identity (TS 29.571 5.4.4.3).
type PlmnID struct {
	MCC string `json:"mcc"`
	MNC string `json:"mnc"`
}

// ParsePlmnID reads "mcc-mnc", e.g. "001-01".
func ParsePlmnID(s string) (PlmnID, error) {
	mcc, mnc, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok || len(mcc) != 3 || len(mnc) < 2 || len(mnc) > 3 || !isDigits(mcc) || !isDigits(mnc) {
		return PlmnID{}, fmt.Errorf("PLMN %q: want mcc-mnc, e.g. 001-01", s)
	}
	return PlmnID{MCC: mcc, MNC: mnc}, nil
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// NFProfile is the part of an NF profile (TS 29.510 6.1.6.2.2) go-smsc writes
// and reads.
type NFProfile struct {
	NFInstanceID   string               `json:"nfInstanceId"`
	NFInstanceName string               `json:"nfInstanceName,omitempty"`
	NFType         string               `json:"nfType"`
	NFStatus       string               `json:"nfStatus"`
	HeartBeatTimer int                  `json:"heartBeatTimer,omitempty"`
	PlmnList       []PlmnID             `json:"plmnList,omitempty"`
	FQDN           string               `json:"fqdn,omitempty"`
	IPv4Addresses  []string             `json:"ipv4Addresses,omitempty"`
	IPv6Addresses  []string             `json:"ipv6Addresses,omitempty"`
	Priority       *int                 `json:"priority,omitempty"`
	Capacity       *int                 `json:"capacity,omitempty"`
	NFServices     []NFService          `json:"nfServices,omitempty"`
	NFServiceList  map[string]NFService `json:"nfServiceList,omitempty"`
	IwmscInfo      *IwmscInfo           `json:"iwmscInfo,omitempty"`
}

// NFService is one service instance of an NF (TS 29.510 6.1.6.2.3).
type NFService struct {
	ServiceInstanceID string       `json:"serviceInstanceId"`
	ServiceName       string       `json:"serviceName"`
	Versions          []NFServiceV `json:"versions"`
	Scheme            string       `json:"scheme"`
	NFServiceStatus   string       `json:"nfServiceStatus"`
	FQDN              string       `json:"fqdn,omitempty"`
	IPEndPoints       []IPEndPoint `json:"ipEndPoints,omitempty"`
	APIPrefix         string       `json:"apiPrefix,omitempty"`
	AllowedNFTypes    []string     `json:"allowedNfTypes,omitempty"`
	Priority          *int         `json:"priority,omitempty"`
	Capacity          *int         `json:"capacity,omitempty"`
	SupportedFeatures string       `json:"supportedFeatures,omitempty"`
	// Oauth2Required says whether the service wants access tokens; nil: no
	// indication.
	Oauth2Required *bool `json:"oauth2Required,omitempty"`
}

// NFServiceV is an API version of a service (TS 29.510 6.1.6.2.4).
type NFServiceV struct {
	APIVersionInURI string `json:"apiVersionInUri"`
	APIFullVersion  string `json:"apiFullVersion"`
}

// IPEndPoint is an address of a service (TS 29.510 6.1.6.2.5).
type IPEndPoint struct {
	IPv4Address string `json:"ipv4Address,omitempty"`
	IPv6Address string `json:"ipv6Address,omitempty"`
	Transport   string `json:"transport,omitempty"`
	Port        int    `json:"port,omitempty"`
}

// IwmscInfo describes an SMS-IWMSC (TS 29.510 6.1.6.2.x).
type IwmscInfo struct {
	ScNumber string `json:"scNumber,omitempty"`
}

// Services returns the profile's services, from nfServiceList or nfServices.
func (p *NFProfile) Services() []NFService {
	if len(p.NFServiceList) > 0 {
		keys := make([]string, 0, len(p.NFServiceList))
		for k := range p.NFServiceList {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]NFService, 0, len(keys))
		for _, k := range keys {
			out = append(out, p.NFServiceList[k])
		}
		return out
	}
	return p.NFServices
}

// APIRoot returns the apiRoot (scheme://authority[/apiPrefix]) of the
// profile's service name, "" if the profile does not offer a usable one. A
// service without its own address uses the profile's FQDN or addresses.
func (p *NFProfile) APIRoot(service, defaultScheme string) string {
	for _, s := range p.Services() {
		if s.ServiceName != service || (s.NFServiceStatus != "" && s.NFServiceStatus != "REGISTERED") {
			continue
		}
		scheme := s.Scheme
		if scheme == "" {
			scheme = defaultScheme
		}
		host, port := "", 0
		fqdn := s.FQDN
		if fqdn == "" {
			fqdn = p.FQDN
		}
		switch {
		case scheme == "https" && fqdn != "":
			// TLS needs the FQDN in the URI for the certificate check (TS
			// 29.510 6.1.6.2.5); the endpoint only gives the port.
			host = fqdn
			if len(s.IPEndPoints) > 0 {
				port = s.IPEndPoints[0].Port
			}
		case len(s.IPEndPoints) > 0 && s.IPEndPoints[0].IPv4Address != "":
			host, port = s.IPEndPoints[0].IPv4Address, s.IPEndPoints[0].Port
		case len(s.IPEndPoints) > 0 && s.IPEndPoints[0].IPv6Address != "":
			host, port = s.IPEndPoints[0].IPv6Address, s.IPEndPoints[0].Port
		case s.FQDN != "":
			host = s.FQDN
			if len(s.IPEndPoints) > 0 {
				port = s.IPEndPoints[0].Port
			}
		default:
			host = p.host()
			if len(s.IPEndPoints) > 0 {
				port = s.IPEndPoints[0].Port
			}
		}
		if host == "" {
			continue
		}
		return joinRoot(scheme, host, port, s.APIPrefix)
	}
	return ""
}

// host is the profile's FQDN or first address.
func (p *NFProfile) host() string {
	switch {
	case p.FQDN != "":
		return p.FQDN
	case len(p.IPv4Addresses) > 0:
		return p.IPv4Addresses[0]
	case len(p.IPv6Addresses) > 0:
		return p.IPv6Addresses[0]
	}
	return ""
}

// joinRoot builds scheme://host[:port][/prefix]; port 0 is the scheme's
// default.
func joinRoot(scheme, host string, port int, prefix string) string {
	h := host
	if port > 0 {
		h = net.JoinHostPort(host, strconv.Itoa(port))
	} else if strings.Contains(host, ":") {
		h = "[" + host + "]"
	}
	root := scheme + "://" + h
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		root += "/" + prefix
	}
	return root
}

// HostRoot builds an apiRoot from an FQDN or IP address and a port (0: the
// scheme's default port).
func HostRoot(scheme, host string, port int) string { return joinRoot(scheme, host, port, "") }

// NRF is a client of one NRF's NFManagement and NFDiscovery services.
type NRF struct {
	Root   string // apiRoot, e.g. http://127.0.10.10:7777
	Client *Client
}

// Register creates or replaces the NF instance (TS 29.510 5.2.2.2, PUT
// .../nf-instances/{nfInstanceId}) and returns the profile the NRF stored,
// with the heart-beat timer it wants.
func (n *NRF) Register(ctx context.Context, p *NFProfile) (*NFProfile, error) {
	var out NFProfile
	_, err := n.Client.JSON(ctx, &Request{
		Op:       "Nnrf_NFManagement_NFRegister",
		Method:   http.MethodPut,
		URL:      n.instanceURL(p.NFInstanceID),
		Consumer: Consumer{NFType: p.NFType, NFInstanceID: p.NFInstanceID},
	}, p, &out)
	if err != nil {
		return nil, err
	}
	if out.HeartBeatTimer == 0 {
		out.HeartBeatTimer = p.HeartBeatTimer
	}
	return &out, nil
}

// Heartbeat tells the NRF the instance is alive (TS 29.510 5.2.2.3.2: PATCH
// with nfStatus REGISTERED). It returns the heart-beat timer when the NRF
// answers with a profile that has one, else 0: the timer stays.
func (n *NRF) Heartbeat(ctx context.Context, c Consumer) (int, error) {
	var out NFProfile
	resp, err := n.Client.Do(ctx, &Request{
		Op:          "Nnrf_NFManagement_NFUpdate",
		Method:      http.MethodPatch,
		URL:         n.instanceURL(c.NFInstanceID),
		Consumer:    c,
		ContentType: ContentTypePatch,
		Body:        []byte(`[{"op":"replace","path":"/nfStatus","value":"REGISTERED"}]`),
	})
	if err != nil {
		return 0, err
	}
	if resp.Status == http.StatusOK && json.Unmarshal(resp.Body, &out) != nil {
		return 0, nil // the NRF knows the instance; its body is optional
	}
	return out.HeartBeatTimer, nil
}

// Deregister removes the NF instance (TS 29.510 5.2.2.4).
func (n *NRF) Deregister(ctx context.Context, c Consumer) error {
	_, err := n.Client.Do(ctx, &Request{
		Op:       "Nnrf_NFManagement_NFDeregister",
		Method:   http.MethodDelete,
		URL:      n.instanceURL(c.NFInstanceID),
		Consumer: c,
	})
	return err
}

func (n *NRF) instanceURL(id string) string {
	return strings.TrimSuffix(n.Root, "/") + "/nnrf-nfm/v1/nf-instances/" + url.PathEscape(id)
}

// SearchResult is the answer of a discovery (TS 29.510 6.2.6.2.2).
type SearchResult struct {
	ValidityPeriod int         `json:"validityPeriod,omitempty"`
	NFInstances    []NFProfile `json:"nfInstances"`
}

// DiscoveryQuery holds the query parameters of a discovery request (TS
// 29.510 6.2.3.2.3.1) that go-smsc uses.
type DiscoveryQuery struct {
	TargetNFType     string
	RequesterNFType  string
	ServiceNames     []string
	TargetInstanceID string
	GPSI             string
	SUPI             string
}

// Discover searches NF instances (TS 29.510 5.3.2.2, GET .../nf-instances).
func (n *NRF) Discover(ctx context.Context, c Consumer, q DiscoveryQuery) (*SearchResult, error) {
	v := url.Values{}
	v.Set("target-nf-type", q.TargetNFType)
	v.Set("requester-nf-type", q.RequesterNFType)
	if c.NFInstanceID != "" {
		v.Set("requester-nf-instance-id", c.NFInstanceID)
	}
	if len(q.ServiceNames) > 0 {
		v.Set("service-names", strings.Join(q.ServiceNames, ","))
	}
	if q.TargetInstanceID != "" {
		v.Set("target-nf-instance-id", q.TargetInstanceID)
	}
	if q.GPSI != "" {
		v.Set("gpsi", q.GPSI)
	}
	if q.SUPI != "" {
		v.Set("supi", q.SUPI)
	}
	var out SearchResult
	_, err := n.Client.JSON(ctx, &Request{
		Op:           "Nnrf_NFDiscovery_Request",
		Method:       http.MethodGet,
		URL:          strings.TrimSuffix(n.Root, "/") + "/nnrf-disc/v1/nf-instances?" + v.Encode(),
		Consumer:     c,
		TargetNFType: NFTypeNRF,
		Scope:        ServiceNnrfDisc,
	}, nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// BestRoot picks the apiRoot of service from the profiles: registered
// instances first, then the lowest priority value (TS 29.510: lower is
// preferred). "" if none offers it.
func (r *SearchResult) BestRoot(service, defaultScheme string) (root, instanceID string) {
	type cand struct {
		root, id string
		prio     int
	}
	var cs []cand
	for i := range r.NFInstances {
		p := &r.NFInstances[i]
		if p.NFStatus != "" && p.NFStatus != "REGISTERED" {
			continue
		}
		if rt := p.APIRoot(service, defaultScheme); rt != "" {
			prio := 65535
			if p.Priority != nil {
				prio = *p.Priority
			}
			cs = append(cs, cand{rt, p.NFInstanceID, prio})
		}
	}
	if len(cs) == 0 {
		return "", ""
	}
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].prio < cs[j].prio })
	return cs[0].root, cs[0].id
}
