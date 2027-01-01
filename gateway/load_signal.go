package gateway

import (
	"maps"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// The load signal tells a client how long a message it submits now will wait
// for its first attempt, so that it can send as fast as the network takes and
// no faster (docs/load-signal.md). It is the SMPP 5.0 congestion_state of a
// submit_sm_resp and of an enquire_link_resp. A client that wants to know where
// one message is asks with query_sm.

const (
	congested     = 90              // congestion_state "nearly congested"
	congestedWait = 3 * time.Second // the expected wait that it stands for
	maxCongestion = 99

	// The rate at which an account's messages go to their next hop is averaged
	// over rateWindow. Only time in which messages waited counts: without any the
	// rate would say how much the client sends, not how much can go.
	rateWindow = 3 * time.Second
	minRate    = 10.0 // messages per second, for a start from nothing
)

// Load is what the load signal of an account is made of.
type Load struct {
	Unsent    int     `json:"unsent"`     // accepted and never given to a next hop
	PerSecond float64 `json:"per_second"` // given to a next hop for the first time
}

func (l Load) plus(o Load) Load {
	return Load{l.Unsent + o.Unsent, l.PerSecond + o.PerSecond}
}

// Congestion is the congestion_state for a load, 0 to 99.
func (l Load) Congestion() int {
	if l.Unsent <= 0 {
		return 0
	}
	wait := float64(l.Unsent) / max(l.PerSecond, minRate)
	return int(min(maxCongestion, math.Round(congested*wait/congestedWait.Seconds())))
}

// loadMeter knows the messages in memory that were never given to a next hop,
// and how fast they go. A message is named by its id, so that it can be counted
// in or out again without harm.
type loadMeter struct {
	mu       sync.Mutex
	accounts map[string]*accountLoad
}

type accountLoad struct {
	unsent map[string]struct{}
	stored int     // more that wait in the store, when it was asked last
	sent   float64 // messages, fading with rateWindow
	busy   float64 // seconds in which messages waited, fading in the same way
	at     time.Time
}

// pass lets the time since the last change go by.
func (a *accountLoad) pass(now time.Time) {
	if dt := now.Sub(a.at).Seconds(); len(a.unsent)+a.stored > 0 && dt > 0 {
		keep := math.Exp(-dt / rateWindow.Seconds())
		a.sent *= keep
		a.busy = a.busy*keep + rateWindow.Seconds()*(1-keep)
	}
	a.at = now
}

func (a *accountLoad) load() Load {
	// Less than a second says little: a window that was empty takes many at once.
	return Load{Unsent: len(a.unsent), PerSecond: a.sent / max(a.busy, 1)}
}

// add counts a message in: it was accepted, or taken out of the store.
func (m *loadMeter) add(account, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.accounts[account]
	if a == nil {
		if m.accounts == nil {
			m.accounts = map[string]*accountLoad{}
		}
		a = &accountLoad{unsent: map[string]struct{}{}, at: time.Now()}
		m.accounts[account] = a
	}
	a.pass(time.Now())
	a.unsent[id] = struct{}{}
}

// drop counts a message out; sent: a next hop gets it now.
func (m *loadMeter) drop(account, id string, sent bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.accounts[account]
	if a == nil {
		return
	}
	if _, ok := a.unsent[id]; !ok {
		return
	}
	a.pass(time.Now())
	delete(a.unsent, id)
	if sent {
		a.sent++
	}
}

// back counts a message in again that was counted out as sent.
func (m *loadMeter) back(account, id string) {
	m.add(account, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.accounts[account]
	a.sent = max(0, a.sent-1)
}

// loads returns the load of each account that had messages since the start.
// stored is how many more of an account wait in the store.
func (m *loadMeter) loads(stored func(account string) int) map[string]Load {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	out := make(map[string]Load, len(m.accounts))
	for name, a := range m.accounts {
		a.stored = stored(name)
		a.pass(now)
		out[name] = a.load()
	}
	return out
}

func (m *loadMeter) of(account string, stored int) Load {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.accounts[account]
	if a == nil {
		return Load{}
	}
	a.stored = stored
	a.pass(time.Now())
	return a.load()
}

// LocalLoads returns, by account, the messages in the memory of this gateway
// that were never given to a next hop, and the rate at which it gives them.
func (s *MessageStore) LocalLoads() map[string]Load {
	return s.load.loads(s.accounts.ready)
}

// Load returns the load of an account at all instances: what is in memory, that
// of the others as of their last look, and what waits in the store for room at a
// next hop.
func (s *MessageStore) Load(account string) Load {
	stored := s.accounts.ready(account)
	l := s.load.of(account, stored)
	if v := s.seen(); v != nil {
		l = l.plus(v.loads[account])
	}
	l.Unsent += stored
	return l
}

// congestion is the congestion_state for an account now. Nothing leaves the
// queue of a paused one.
func (r *Router) congestion(account string) int {
	if r.store == nil {
		return 0
	}
	if r.store.Paused(account) {
		return maxCongestion
	}
	return r.store.Load(account).Congestion()
}

// loadTLVs is the load signal for a client, nil for one that did not bind with
// SMPP 5.0.
func (r *Router) loadTLVs(c *Connection) []byte {
	if !c.smpp50.Load() {
		return nil
	}
	t := smpp.TLVSet{}
	t.SetUint8(smpp.TagCongestionState, byte(r.congestion(c.SystemID)))
	return t.Encode()
}

// ---- query_sm ----

// tagWaiting in a query_sm_resp: the message is not with a next hop, it waits
// here for its next attempt or for its handset.
const tagWaiting smpp.Tag = 0x1404

// maxQueries is how many query_sm of a session are answered at a time. One more
// gets ESME_RTHROTTLED.
const maxQueries = 32

// querySlots bounds the query_sm in progress of a session. After end none is
// answered any more.
type querySlots struct {
	n     atomic.Int32
	mu    sync.Mutex // held while an answer goes out
	ended bool
}

func (q *querySlots) end() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ended = true
}

func (q *querySlots) take() bool {
	if q.n.Add(1) > maxQueries {
		q.n.Add(-1)
		return false
	}
	return true
}

// HandleQuery answers a query_sm. It does not hold up the reader of the session.
func (r *Router) HandleQuery(c *Connection, seq uint32, body []byte) {
	id, off := readCString(body, 0)
	source, _ := readCString(body, off+2) // behind TON and NPI
	answer := func(status uint32, resp []byte) {
		c.queries.mu.Lock()
		defer c.queries.mu.Unlock()
		if !c.queries.ended {
			_ = c.sendResponse(smpp.CmdQuerySMResp, status, seq, resp)
		}
	}
	refuse := func(status uint32) { answer(status, nil) }
	if r.store == nil {
		refuse(smpp.StatusQueryFail)
		return
	}
	if !c.queries.take() {
		refuse(smpp.StatusThrottled)
		return
	}
	go func() {
		defer c.queries.n.Add(-1)
		e, err := r.store.GetMessage(id)
		switch {
		case err != nil:
			r.logger.Warn("cannot answer a query_sm", zap.String("conn_id", c.SystemID), zap.String("gw_msg_id", id), zap.Error(err))
			refuse(smpp.StatusSysErr)
			return
		case e == nil || e.ConnID != c.SystemID || source != "" && !sameSource(source, e.SourceAddr, c.ConnConfig()):
			refuse(smpp.StatusQueryFail)
			return
		}
		state, final := e.messageState()
		if state == smpp.MsgStateScheduled && !c.smpp50.Load() {
			state = smpp.MsgStateEnRoute // SCHEDULED came with SMPP 5.0
		}
		resp := writeCStringBytes(id)
		if final {
			resp = append(resp, writeCStringBytes(smpp.FormatTime(e.UpdatedAt))...)
		} else {
			resp = append(resp, 0)
		}
		resp = append(resp, state, 0) // error_code: the receipt has it
		if e.held {
			t := smpp.TLVSet{}
			t.SetUint8(tagWaiting, 1)
			resp = append(resp, t.Encode()...)
		}
		answer(smpp.StatusOK, resp)
	}()
}

// sameSource compares the source address of a query_sm with that of the message,
// which is another one than the client gave if its account says so.
func sameSource(asked, stored string, cfg *ConnectionConfig) bool {
	return pgText(asked) == stored || cfg != nil && cfg.SourceAddrMode == SourceAddrModeOverride && pgText(cfg.ForceSourceAddr) == stored
}

// messageState is the SMPP message_state of a message.
func (e *MessageLogEntry) messageState() (state byte, final bool) {
	switch {
	case e.DLRStatus != "":
	case e.Status == "rejected":
		return smpp.MsgStateRejected, true
	case e.unsent:
		return smpp.MsgStateScheduled, false
	default:
		return smpp.MsgStateEnRoute, false
	}
	switch e.DLRStatus {
	case "DELIVRD":
		return smpp.MsgStateDelivered, true
	case "EXPIRED":
		return smpp.MsgStateExpired, true
	case "DELETED":
		return smpp.MsgStateDeleted, true
	case "ACCEPTD":
		return smpp.MsgStateAccepted, true
	case "REJECTD":
		return smpp.MsgStateRejected, true
	case "UNKNOWN":
		return smpp.MsgStateUnknown, true
	default:
		return smpp.MsgStateUndeliverable, true
	}
}

// ---- metrics ----

var (
	accountLabels     = []string{"account"}
	accountUnsent     = prometheus.NewDesc("smscgw_account_unsent", "Messages of the client that were accepted and never given to a next hop", accountLabels, nil)
	accountCongestion = prometheus.NewDesc("smscgw_account_congestion_state", "congestion_state that the client gets: 90 is a wait of 3 seconds before the first attempt", accountLabels, nil)
)

// loadCollector reports the load signal when Prometheus asks.
type loadCollector struct{ r *Router }

func (c loadCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- accountUnsent
	ch <- accountCongestion
}

func (c loadCollector) Collect(ch chan<- prometheus.Metric) {
	if c.r.store == nil {
		return
	}
	names := slices.AppendSeq(c.r.store.accounts.names(), maps.Keys(c.r.store.LocalLoads()))
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		ch <- prometheus.MustNewConstMetric(accountUnsent, prometheus.GaugeValue, float64(c.r.store.Load(name).Unsent), name)
		ch <- prometheus.MustNewConstMetric(accountCongestion, prometheus.GaugeValue, float64(c.r.congestion(name)), name)
	}
}
