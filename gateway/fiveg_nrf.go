package gateway

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/sbi"
)

// NRF registration of the 5G module (TS 29.510 5.2.2.2, 5.2.2.3): two NF
// instances, the SMS-GMSC (consumer only) and the SMS-IWMSC (offers
// niwmsc-smservice), each with its heartbeat.

// nfRegistration is one NF instance at the NRF.
type nfRegistration struct {
	profile *sbi.NFProfile

	mu        sync.Mutex
	state     nfState
	heartbeat time.Duration
	check     <-chan struct{}
}

// nfState is the registration as the admin page shows it.
type nfState struct {
	NFType        string    `json:"nf_type"`
	InstanceID    string    `json:"instance_id"`
	Registered    bool      `json:"registered"`
	Since         time.Time `json:"since,omitzero"`
	LastHeartbeat time.Time `json:"last_heartbeat,omitzero"`
	HeartbeatSec  int       `json:"heartbeat_sec"`
	LastError     string    `json:"last_error,omitempty"`
	LastErrorAt   time.Time `json:"last_error_at,omitzero"`
}

// minNRFGap is the least time between two requests of one instance to the NRF
// that checkNRF asked for.
const minNRFGap = time.Second

// checkNRF has both instances send a heartbeat now, because an answer of the
// NRF suggests that it lost its data in a restart: a 404 to the heartbeat then
// registers again.
func (g *FiveG) checkNRF() {
	for _, c := range g.nrfCheck {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// profiles builds the NF profiles of the two instances.
func (g *FiveG) profiles() []*sbi.NFProfile {
	u, _ := url.Parse(g.cfg.sbiRoot())
	host := u.Hostname()
	port := 0
	if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p)
	} else if u.Scheme == "https" {
		port = 443
	} else {
		port = 80
	}
	base := func(t, id string) *sbi.NFProfile {
		p := &sbi.NFProfile{NFInstanceID: id, NFType: t, NFStatus: "REGISTERED", HeartBeatTimer: int(g.cfg.Heartbeat / time.Second)}
		if ip := net.ParseIP(host); ip != nil {
			if ip.To4() != nil {
				p.IPv4Addresses = []string{host}
			} else {
				p.IPv6Addresses = []string{host}
			}
		} else {
			p.FQDN = host
		}
		if g.cfg.PLMN != "" {
			plmn, _ := sbi.ParsePlmnID(g.cfg.PLMN)
			p.PlmnList = []sbi.PlmnID{plmn}
		}
		return p
	}
	gmsc := base(sbi.NFTypeSMSGMSC, g.cfg.GMSCInstanceID)
	iwmsc := base(sbi.NFTypeSMSIWMSC, g.cfg.IWMSCInstanceID)
	svc := sbi.NFService{
		ServiceInstanceID: "niwmsc-smservice-1",
		ServiceName:       sbi.ServiceNiwmscSMS,
		Versions:          []sbi.NFServiceV{{APIVersionInURI: "v1", APIFullVersion: "1.1.0"}},
		Scheme:            u.Scheme,
		NFServiceStatus:   "REGISTERED",
		APIPrefix:         trimSlash(u.Path),
		AllowedNFTypes:    []string{sbi.NFTypeSMSF, sbi.NFTypeIPSMGW},
		Oauth2Required:    &g.cfg.OAuth2,
	}
	ep := sbi.IPEndPoint{Transport: "TCP", Port: port}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() != nil {
			ep.IPv4Address = host
		} else {
			ep.IPv6Address = host
		}
	} else {
		svc.FQDN = host
	}
	svc.IPEndPoints = []sbi.IPEndPoint{ep}
	iwmsc.NFServiceList = map[string]sbi.NFService{svc.ServiceInstanceID: svc}
	iwmsc.IwmscInfo = &sbi.IwmscInfo{ScNumber: g.cfg.SCAddress}
	return []*sbi.NFProfile{gmsc, iwmsc}
}

func trimSlash(p string) string {
	for len(p) > 0 && p[0] == '/' {
		p = p[1:]
	}
	for len(p) > 0 && p[len(p)-1] == '/' {
		p = p[:len(p)-1]
	}
	return p
}

// startNRF registers both instances and keeps them alive until stopNRF.
func (g *FiveG) startNRF() {
	ctx, cancel := context.WithCancel(g.ctx)
	g.nrfStop = cancel
	for i, p := range g.profiles() {
		reg := &nfRegistration{profile: p, heartbeat: g.cfg.Heartbeat, check: g.nrfCheck[i]}
		reg.state = nfState{NFType: p.NFType, InstanceID: p.NFInstanceID}
		g.nfs = append(g.nfs, reg)
		g.m.registered.WithLabelValues(p.NFType).Set(0)
		g.nrfWG.Add(1)
		go func() {
			defer g.nrfWG.Done()
			g.keepRegistered(ctx, reg)
		}()
	}
}

// keepRegistered registers, then sends heartbeats at the NRF's timer, or
// earlier when checkNRF asks. A heartbeat the NRF does not know (404) registers
// again at once; other failures retry with back-off, at most the timer.
func (g *FiveG) keepRegistered(loop context.Context, reg *nfRegistration) {
	c := sbi.Consumer{NFType: reg.profile.NFType, NFInstanceID: reg.profile.NFInstanceID}
	const firstBackoff = time.Second
	backoff := firstBackoff
	registered := false
	for {
		select { // this request answers what checkNRF asked so far
		case <-reg.check:
		default:
		}
		ctx, cancel := context.WithTimeout(loop, g.cfg.Timeout)
		var err error
		var timer int
		lost := false
		if !registered {
			var out *sbi.NFProfile
			out, err = g.nrf.Register(ctx, reg.profile)
			g.m.request("Nnrf_NFManagement_NFRegister", err)
			if err == nil {
				registered, timer = true, out.HeartBeatTimer
				g.logger.Info("registered with the NRF", zap.String("nf_type", c.NFType), zap.String("instance", c.NFInstanceID),
					zap.Int("heartbeat_sec", timer))
				reg.set(func(s *nfState) { s.Registered, s.Since = true, time.Now() })
			}
		} else {
			timer, err = g.nrf.Heartbeat(ctx, c)
			g.m.request("Nnrf_NFManagement_NFUpdate", err)
			if e := sbi.AsError(err); e != nil && e.Status == http.StatusNotFound {
				// The NRF lost the profile (restart, or the heartbeat came late).
				registered, lost = false, true
			}
		}
		cancel()
		g.peers.seen(sbi.NFTypeNRF, "", g.nrf.Root, "config", 0, err)
		if timer > 0 {
			reg.heartbeat = time.Duration(timer) * time.Second
		}
		wait, check := reg.heartbeat, reg.check
		if err != nil {
			g.logger.Warn("NRF", zap.String("nf_type", c.NFType), zap.Error(err))
			reg.set(func(s *nfState) {
				s.LastError, s.LastErrorAt = err.Error(), time.Now()
				s.Registered = registered
			})
			check = nil // tried again soon anyway
			if lost {
				wait = 0
			} else {
				wait = min(backoff, reg.heartbeat)
				backoff = min(backoff*2, time.Minute)
			}
		} else {
			backoff = firstBackoff
			reg.set(func(s *nfState) {
				s.LastHeartbeat, s.LastError = time.Now(), ""
				s.HeartbeatSec = int(reg.heartbeat / time.Second)
			})
		}
		v := 0.0
		if registered {
			v = 1
		}
		g.m.registered.WithLabelValues(c.NFType).Set(v)
		done := time.Now()
		select {
		case <-loop.Done():
			return
		case <-time.After(wait):
		case <-check:
			select {
			case <-loop.Done():
				return
			case <-time.After(minNRFGap - time.Since(done)):
			}
		}
	}
}

func (r *nfRegistration) set(f func(*nfState)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(&r.state)
}

func (r *nfRegistration) get() nfState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// stopNRF ends the heartbeats, then deregisters both instances (a heartbeat
// after the deregistration would register again).
func (g *FiveG) stopNRF(ctx context.Context) {
	if g.nrf == nil || g.nrfStop == nil {
		return
	}
	g.nrfStop()
	g.nrfWG.Wait()
	for _, reg := range g.nfs {
		c := sbi.Consumer{NFType: reg.profile.NFType, NFInstanceID: reg.profile.NFInstanceID}
		err := g.nrf.Deregister(ctx, c)
		g.m.request("Nnrf_NFManagement_NFDeregister", err)
		if err != nil {
			g.logger.Info("NRF deregistration", zap.String("nf_type", c.NFType), zap.Error(err))
		}
		g.m.registered.WithLabelValues(c.NFType).Set(0)
	}
}
