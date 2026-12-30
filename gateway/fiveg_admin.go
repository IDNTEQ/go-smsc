package gateway

import (
	"net/http"
	"sort"
	"strings"
)

// SetFiveG gives the admin API the 5G module (nil when it is off).
func (a *AdminAPI) SetFiveG(g *FiveG) { a.fiveG = g }

// FiveGStatus is GET /admin/api/5g: the module's configuration (no secrets),
// its NRF registrations, the peers it talked to and its counters.
type FiveGStatus struct {
	Enabled      bool              `json:"enabled"`
	APIRoot      string            `json:"api_root,omitempty"`
	TLS          bool              `json:"tls"`
	SCAddress    string            `json:"sc_address,omitempty"`
	PLMN         string            `json:"plmn,omitempty"`
	NRF          string            `json:"nrf,omitempty"`
	OAuth2       bool              `json:"oauth2"`
	Auth         []string          `json:"auth"` // how the SBI server knows its peers: oauth2, mtls, or open
	UDM          string            `json:"udm,omitempty"`
	DomainOrder  []string          `json:"domain_order,omitempty"`
	AccessOrder  []string          `json:"access_order,omitempty"`
	FallbackOn   []string          `json:"fallback_on,omitempty"`
	MTPayload    string            `json:"mt_payload,omitempty"`
	Window       int               `json:"window"`
	InFlight     map[string]int    `json:"in_flight,omitempty"`
	NFs          []nfState         `json:"nfs"`
	StaticPeers  []StaticPeer      `json:"static_peers"`
	Peers        []peerStat        `json:"peers"`
	Subscription int               `json:"subscriptions"`
	Counters     map[string]uint64 `json:"counters"`
}

func (a *AdminAPI) handleFiveG(w http.ResponseWriter, r *http.Request) {
	g := a.fiveG
	if g == nil {
		writeJSON(w, http.StatusOK, FiveGStatus{Auth: []string{}, NFs: []nfState{}, StaticPeers: []StaticPeer{}, Peers: []peerStat{}, Counters: map[string]uint64{}})
		return
	}
	writeJSON(w, http.StatusOK, g.status())
}

func (g *FiveG) status() FiveGStatus {
	c := g.cfg
	st := FiveGStatus{
		Enabled: true, APIRoot: c.sbiRoot(), TLS: c.TLSCertFile != "", SCAddress: c.SCAddress, PLMN: c.PLMN,
		NRF: c.NRFURI, OAuth2: c.OAuth2, Auth: c.auth(), UDM: c.UDMURI, DomainOrder: c.DomainOrder, AccessOrder: c.AccessOrder,
		FallbackOn: c.FallbackOn, MTPayload: c.MTPayload, Window: c.Window, InFlight: g.inFlight(),
		NFs: g.nfStates(), StaticPeers: c.Peers, Peers: g.peers.list(), Subscription: g.subs.count(),
		Counters: g.m.snapshot(),
	}
	if st.StaticPeers == nil {
		st.StaticPeers = []StaticPeer{}
	}
	return st
}

func (g *FiveG) nfStates() []nfState {
	out := []nfState{}
	if len(g.nfs) == 0 {
		// Without an NRF the instances are only known by their ids.
		for _, p := range [][2]string{{"SMS_GMSC", g.cfg.GMSCInstanceID}, {"SMS_IWMSC", g.cfg.IWMSCInstanceID}} {
			out = append(out, nfState{NFType: p[0], InstanceID: p[1]})
		}
		return out
	}
	for _, r := range g.nfs {
		out = append(out, r.get())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NFType < out[j].NFType })
	return out
}

func (g *FiveG) inFlight() map[string]int {
	return map[string]int{
		PathSMSF:      int(g.inflight[0].Load()),
		PathIPSMGW:    int(g.inflight[1].Load()),
		PathSMSRouter: int(g.inflight[2].Load()),
	}
}

// liveCore is the module's part of the live snapshot.
func (g *FiveG) liveCore() *LiveCore {
	peers := g.peers.list()
	return &LiveCore{
		NFs: g.nfStates(), PeersUp: g.peers.up(), Peers: len(peers), InFlight: g.inFlight(),
		Window: g.cfg.Window, Subscriptions: g.subs.count(), DomainOrder: g.cfg.DomainOrder,
	}
}

// String shows a static peer in logs.
func (p StaticPeer) String() string {
	k := p.NFType
	if p.InstanceID != "" {
		k += "/" + p.InstanceID
	}
	return k + "=" + strings.TrimSuffix(p.Root, "/")
}
