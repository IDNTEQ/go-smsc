package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// liveInterval is how often the live snapshot is rebuilt and sent.
const liveInterval = 2 * time.Second

// LiveSnapshot is what the dashboard and its widgets show: client sessions
// (ESMEs), next-hop pools, the queue, throttling and the session events.
// Handsets never appear, only counts.
type LiveSnapshot struct {
	TS       time.Time `json:"ts"`
	Instance string    `json:"instance"`
	// Instances are all of them, when there are several. The numbers are for all.
	Instances []LiveInstance `json:"instances,omitempty"`
	Version   string         `json:"version"`
	Mode      string         `json:"mode"`
	ESMEs     []LiveESME     `json:"esmes"`
	Elements  []LiveElement  `json:"elements"`
	Queue     LiveQueue      `json:"queue"`
	Throttle  LiveThrottle   `json:"throttle"`
	Events    []SessionEvent `json:"events"`
	// Paths are the delivery paths with traffic since the start (stage
	// metrics), Core the 5G core when the 5G module runs.
	Paths []LivePath `json:"paths"`
	Core  *LiveCore  `json:"core,omitempty"`
	// Setup is what the gateway lacks to send any message on: no_pools,
	// no_mt_routes. Empty on a configured gateway.
	Setup []string `json:"setup"`
}

// What a gateway needs before it can send messages on (LiveSnapshot.Setup).
const (
	setupNoPools    = "no_pools"
	setupNoMTRoutes = "no_mt_routes"
)

// MissingSetup says what the gateway lacks to send any message on: no next-hop
// pool, no MT route. Empty when it has both.
func (r *Router) MissingSetup() []string {
	out := []string{}
	if r.poolManager == nil || len(r.poolManager.Names()) == 0 {
		out = append(out, setupNoPools)
	}
	if len(r.mtRoutes.ListRoutes()) == 0 {
		out = append(out, setupNoMTRoutes)
	}
	return out
}

// LivePath is one delivery path: attempts per second now, by outcome, and in
// total since the start.
type LivePath struct {
	Path     string             `json:"path"`
	Rate     float64            `json:"rate"`
	Outcomes map[string]float64 `json:"outcomes"` // per second
	Total    uint64             `json:"total"`
}

// LiveCore is the state of the 5G module.
type LiveCore struct {
	NFs           []nfState      `json:"nfs"` // NRF registrations; empty without an NRF
	PeersUp       int            `json:"peers_up"`
	Peers         int            `json:"peers"`
	InFlight      map[string]int `json:"in_flight"` // by path
	Window        int            `json:"window"`
	Subscriptions int            `json:"subscriptions"`
	DomainOrder   []string       `json:"domain_order"`
}

// LiveESME is a client account with its session.
type LiveESME struct {
	ID           string    `json:"id"`
	Description  string    `json:"description"`
	Enabled      bool      `json:"enabled"`
	Sessions     int       `json:"sessions"` // 0: not bound
	BindModes    []string  `json:"bind_modes"`
	Remote       string    `json:"remote,omitempty"`
	Since        time.Time `json:"since,omitzero"`
	InFlight     int       `json:"in_flight"`
	TPS          float64   `json:"tps"`
	MaxTPS       int       `json:"max_tps"` // 0: no limit
	SubmitsTotal uint64    `json:"submits_total"`
	Paused       bool      `json:"paused"`
}

// LiveElement is a next-hop pool (an SMSC or the SS7 gateway behind it).
type LiveElement struct {
	Name        string  `json:"name"`
	Kind        string  `json:"kind"` // smpp | map | diameter | device | 5g
	Host        string  `json:"host,omitempty"`
	Connections int     `json:"connections"`
	Active      int     `json:"active"`
	WindowUsed  int     `json:"window_used"`
	WindowSize  int     `json:"window_size"`
	MaxTPS      int     `json:"max_tps"`              // 0: no limit
	RateUnset   bool    `json:"rate_unset,omitempty"` // a stored pool that does not say how fast it may send
	Waiting     int     `json:"waiting"`              // messages waiting for room at this next hop
	LimitedBy   string  `json:"limited_by,omitempty"` // while messages wait: window or rate
	TPS         float64 `json:"tps"`
	Healthy     bool    `json:"healthy"`
}

// LiveQueue is the stored queue in total.
type LiveQueue struct {
	Ready    int     `json:"ready"`
	Retry    int     `json:"retry"`
	Coverage int     `json:"coverage"`
	Receipts int     `json:"receipts"` // receipts and MO waiting for their client
	InRate   float64 `json:"in_rate"`  // accepted per second
	OutRate  float64 `json:"out_rate"` // forwarded per second
	Limit    int     `json:"limit"`    // 0: none
}

// LiveThrottle is the rate limiting.
type LiveThrottle struct {
	GlobalTPS      int                  `json:"global_tps"` // GW_RATE_LIMIT_TPS, 0: none
	Ceiling        int                  `json:"ceiling"`    // sum of the bound clients' limits, 0: one has none
	ThrottledTotal int64                `json:"throttled_total"`
	ThrottledRate  float64              `json:"throttled_rate"`
	Accounts       []LiveThrottleRecord `json:"accounts"`
}

// LiveThrottleRecord is one client's rate against its limit.
type LiveThrottleRecord struct {
	ID     string  `json:"id"`
	MaxTPS int     `json:"max_tps"`
	TPS    float64 `json:"tps"`
}

// liveFeed builds one snapshot for every client of the stream.
type liveFeed struct {
	a *AdminAPI

	mu   sync.Mutex
	last []byte
	subs map[chan []byte]struct{}

	// counters at the last build, for the rates
	at        time.Time
	submits   map[string]uint64
	sent      map[string]uint64
	in, out   int64
	throttled int64
	pools     map[string]poolState
	paths     map[string]uint64

	started   time.Time
	elsewhere []instanceStatus // what the other instances said last
}

type poolState struct{ active, connections int }

func newLiveFeed(a *AdminAPI) *liveFeed {
	return &liveFeed{a: a, subs: map[chan []byte]struct{}{}, started: time.Now().UTC()}
}

// Start runs the snapshot builder and the audit retention until ctx ends.
func (a *AdminAPI) Start(ctx context.Context, auditRetention time.Duration) {
	go func() {
		t := time.NewTicker(liveInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.live.publish()
			}
		}
	}()
	// Old audit entries go now and every hour. The first run is not
	// in the goroutine, so it cannot meet a store that is closing.
	prune := func() {
		if err := a.audit.Prune(auditRetention); err != nil {
			a.logger.Warn("cannot delete old audit entries", zap.Error(err))
		}
	}
	prune()
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				prune()
			}
		}
	}()
}

func (f *liveFeed) publish() {
	b, err := json.Marshal(f.build())
	if err != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = b
	for ch := range f.subs {
		select {
		case <-ch: // drop the one not yet sent
		default:
		}
		ch <- b
	}
}

// serve is GET /admin/api/live: server-sent events, a snapshot at once and
// every liveInterval.
func (f *liveFeed) serve(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // the server's WriteTimeout would end the stream
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")

	ch := make(chan []byte, 1)
	f.mu.Lock()
	first := f.last
	f.subs[ch] = struct{}{}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.subs, ch)
		f.mu.Unlock()
	}()
	if first == nil {
		first, _ = json.Marshal(f.build())
	}
	w.WriteHeader(http.StatusOK)
	send := func(b []byte) bool {
		if _, err := fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !send(first) {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			if !send(b) {
				return
			}
		}
	}
}

// build returns the state of all instances now.
func (f *liveFeed) build() LiveSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.a
	s := f.own()
	store := a.router.store
	if store == nil {
		return s
	}
	f.elsewhere = f.ask(store, &s)
	for i := range f.elsewhere {
		s.add(&f.elsewhere[i].Live)
	}
	// The store has what waits there for all of them.
	q := store.SubmitQueues()
	s.Queue.Ready += q[queueReady]
	s.Queue.Retry, s.Queue.Coverage = q[queueRetry], q[queueCoverage]
	s.Queue.Receipts = store.PendingRetryCount()
	for i := range s.Elements {
		e := &s.Elements[i]
		if e.Waiting += store.LaneWaiting(e.Name); e.Waiting == 0 {
			e.LimitedBy = ""
		}
	}
	return s
}

// ask tells the other instances what this one does, and returns what they do.
func (f *liveFeed) ask(store *MessageStore, s *LiveSnapshot) []instanceStatus {
	if store.Alone() {
		return nil
	}
	r := f.a.router
	me := instanceStatus{Name: store.instance, Started: f.started, Live: *s,
		Totals: instanceTotals{r.TotalSubmits(), r.TotalDLRs(), r.TotalMO(), r.TotalForwarded(), r.TotalThrottled()}}
	if f.a.server != nil {
		me.Sessions = f.a.server.ListConnections()
	}
	others, err := store.exchangeStatus(&me)
	if err != nil {
		store.logger.Debug("cannot read what the other instances do", zap.Error(err))
		others = f.elsewhere
	}
	all := append([]instanceStatus{me}, others...)
	for i := range all {
		s.Instances = append(s.Instances, all[i].view())
	}
	s.Instances[0].Answers = true
	slices.SortFunc(s.Instances, func(a, b LiveInstance) int { return strings.Compare(a.Name, b.Name) })
	s.Events = eventsOfAll(all)
	return others
}

// own reads the state of this instance: without what waits in the store, which
// is for all of them.
func (f *liveFeed) own() LiveSnapshot {
	a := f.a
	now := time.Now()
	dt := now.Sub(f.at).Seconds()
	if f.at.IsZero() || dt <= 0 {
		dt = 0
	}
	rate := func(cur, prev uint64) float64 {
		if dt == 0 || cur < prev {
			return 0
		}
		return round1(float64(cur-prev) / dt)
	}

	s := LiveSnapshot{TS: now.UTC(), Instance: a.auth.Instance, Version: Version, Mode: a.mode(),
		ESMEs: []LiveESME{}, Elements: []LiveElement{}, Events: a.events.List(), Setup: a.router.MissingSetup()}
	store := a.router.store

	// Client accounts and their sessions.
	globalTPS := a.router.rateLimitTPS
	byID := map[string]*LiveESME{}
	var order []string
	if a.connConfigStore != nil {
		configs, _ := a.connConfigStore.List()
		for _, c := range configs {
			byID[c.SystemID] = &LiveESME{ID: c.SystemID, Description: c.Description, Enabled: c.Enabled,
				BindModes: []string{}, MaxTPS: c.MaxTPS}
			order = append(order, c.SystemID)
		}
	}
	submits := map[string]uint64{}
	if a.server != nil {
		for _, c := range a.server.boundConnections() {
			e := byID[c.ID]
			if e == nil {
				e = &LiveESME{ID: c.ID, Enabled: true, BindModes: []string{}}
				byID[c.ID] = e
				order = append(order, c.ID)
			}
			e.Sessions++
			e.BindModes = append(e.BindModes, bindModeName(c.BindMode))
			e.Remote = c.conn.RemoteAddr().String()
			if e.Since.IsZero() || c.createdAt.Before(e.Since) {
				e.Since = c.createdAt.UTC()
			}
			e.InFlight += int(c.InFlightCount())
			total := c.TotalSubmits()
			e.SubmitsTotal += total
			submits[c.ID] += total
		}
	}
	sort.Strings(order)
	for _, id := range order {
		e := byID[id]
		e.TPS = rate(submits[id], f.submits[id])
		if e.MaxTPS == 0 {
			e.MaxTPS = globalTPS
		}
		if store != nil {
			e.Paused = store.Paused(id)
		}
		s.ESMEs = append(s.ESMEs, *e)
		if e.Sessions > 0 || e.MaxTPS > 0 {
			s.Throttle.Accounts = append(s.Throttle.Accounts, LiveThrottleRecord{ID: id, MaxTPS: e.MaxTPS, TPS: e.TPS})
		}
	}
	f.submits = submits

	// Next-hop pools.
	sent := map[string]uint64{}
	pools := map[string]poolState{}
	if pm := a.poolManager; pm != nil {
		for _, p := range pm.ListWithHealth() {
			el := LiveElement{Name: p.Name, Kind: PathSMPP, Connections: p.Connections, Active: p.ActiveConnections, Healthy: p.Healthy}
			switch {
			case p.Name == DevicePoolName:
				el.Kind = "device"
			case p.Name == FiveGPoolName:
				el.Kind = "5g"
				if a.fiveG != nil {
					el.Connections = len(a.fiveG.peers.list())
				}
			case p.Path != "":
				el.Kind = p.Path
			}
			if p.Host != "" {
				el.Host = net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
			}
			if cfg := pm.GetConfig(p.Name); cfg != nil {
				el.MaxTPS, el.RateUnset = cfg.maxTPS(), cfg.checkAgreed() != nil
			}
			el.Waiting, el.LimitedBy = a.router.heldHere(p.Name)
			st := poolState{active: el.Active, connections: el.Connections}
			if sub, ok := pm.GetSubmitter(p.Name); ok {
				if sp, ok := sub.(*SMPPSubmitter); ok { // of its part here
					st.connections = sp.pool.Stats().Connections
				}
				if w, ok := sub.(windowed); ok {
					el.WindowUsed, el.WindowSize = w.Window()
				}
				if c, ok := sub.(interface{ Sent() uint64 }); ok {
					sent[p.Name] = c.Sent()
					el.TPS = rate(sent[p.Name], f.sent[p.Name])
				}
			}
			s.Elements = append(s.Elements, el)
			pools[p.Name] = st
		}
	}
	f.sent = sent
	if f.pools != nil {
		for name, st := range pools {
			prev, seen := f.pools[name]
			if seen && prev == st {
				continue
			}
			switch {
			case st.connections == 0 && a.poolManager.onlyElsewhere(name):
			case st.active == 0:
				a.events.Add(EventCrit, fmt.Sprintf("%s down · 0 of %s", name, plural(st.connections, "connection")))
			case st.connections > 0 && st.active < st.connections:
				a.events.Add(EventWarn, fmt.Sprintf("%s partly up · %d of %d connections", name, st.active, st.connections))
			case seen || st.active > 0:
				a.events.Add(EventOK, fmt.Sprintf("%s up · %s", name, plural(st.active, "connection")))
			}
		}
		for name := range f.pools {
			if _, ok := pools[name]; !ok {
				a.events.Add(EventInfo, name+" removed")
			}
		}
		s.Events = a.events.List()
	}
	f.pools = pools

	s.Queue.Ready = a.router.inMemory()
	in, out, thr := a.router.TotalSubmits(), a.router.TotalForwarded(), a.router.TotalThrottled()
	s.Queue.InRate = rate(uint64(in), uint64(f.in))
	s.Queue.OutRate = rate(uint64(out), uint64(f.out))

	// Throttling.
	s.Throttle.GlobalTPS = globalTPS
	s.Throttle.Ceiling = a.router.rateCeiling()
	s.Throttle.ThrottledTotal = thr
	s.Throttle.ThrottledRate = rate(uint64(thr), uint64(f.throttled))
	if s.Throttle.Accounts == nil {
		s.Throttle.Accounts = []LiveThrottleRecord{}
	}
	// Delivery paths: those with attempts since the start.
	counts := a.router.metrics.Stage.pathCounts()
	s.Paths = []LivePath{}
	for _, path := range stagePaths {
		lp := LivePath{Path: path, Outcomes: map[string]float64{}}
		for _, o := range stageOutcomes {
			k := path + "|" + o
			lp.Total += counts[k]
			if r := rate(counts[k], f.paths[k]); r > 0 {
				lp.Outcomes[o] = r
				lp.Rate += r
			}
		}
		if lp.Total > 0 {
			lp.Rate = round1(lp.Rate)
			s.Paths = append(s.Paths, lp)
		}
	}
	f.paths = counts
	if g := a.fiveG; g != nil {
		s.Core = g.liveCore()
	}
	f.in, f.out, f.throttled, f.at = in, out, thr, now
	return s
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

// plural is "1 connection", "2 connections".
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
