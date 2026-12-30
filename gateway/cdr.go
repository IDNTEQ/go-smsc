package gateway

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
)

// CDRs (call detail records) for billing. One record is written when a
// message reaches each of two points, taken from the message log:
//
//   - submit: the next hop accepted the message (outcome accepted, with route,
//     pool and its message id), the gateway refused it (rejected: a filter,
//     the account's limits or the throttle) or it failed before the next hop
//     took it (failed);
//   - delivery: the receipt ended it (delivered or failed, with the receipt's
//     status).
//
// The account's cost_per_sms goes on the submit record (accepted) or on the
// delivery record (delivered), as Settings.CDRChargeOn says; every other
// record costs 0. Records are never changed; they are deleted after
// Settings.CDRRetentionDays. REST submits count as the account "rest-api".

// cdrPrefix keys the CDRs: "cdr:{unix nano, 20 digits}:{gateway id}:{event}".
const cdrPrefix = "cdr:"

// Outcomes of a CDR.
const (
	CDRAccepted  = "accepted"
	CDRRejected  = "rejected"
	CDRFailed    = "failed"
	CDRDelivered = "delivered"
)

// CDR is one record.
type CDR struct {
	ID          string    `json:"id"`
	Time        time.Time `json:"time"`
	Event       string    `json:"event"` // submit | delivery
	MsgID       string    `json:"msg_id"`
	SmscMsgID   string    `json:"smsc_msg_id,omitempty"`
	Account     string    `json:"account"`
	Source      string    `json:"source"`
	Dest        string    `json:"dest"`
	Route       string    `json:"route,omitempty"`
	Pool        string    `json:"pool,omitempty"`
	Outcome     string    `json:"outcome"`          // accepted | rejected | failed | delivered
	Status      string    `json:"status,omitempty"` // the receipt's status (DELIVRD, UNDELIV, EXPIRED, ...)
	Reason      string    `json:"reason,omitempty"`
	Cost        float64   `json:"cost"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// CDRLog writes and reads the CDRs in the store.
type CDRLog struct {
	store    *MessageStore
	settings *SettingsStore
	cost     func(account string) float64

	costMu sync.Mutex
	costs  map[string]cachedCost

	now    func() time.Time
	timeMu sync.Mutex
	last   time.Time // of the newest record
}

type cachedCost struct {
	v  float64
	at time.Time
}

// costCacheTTL is how long an account's cost_per_sms is used before it is
// read again: a changed price applies within this time.
const costCacheTTL = 10 * time.Second

// NewCDRLog returns the CDR log in store; cost gives an account's
// cost_per_sms.
func NewCDRLog(store *MessageStore, settings *SettingsStore, cost func(account string) float64) *CDRLog {
	return &CDRLog{store: store, settings: settings, cost: cost, costs: map[string]cachedCost{}, now: time.Now}
}

// nextTime is the time of a new record: now, but always after the record
// before. The records are kept in the order of their time, and a clock can
// give the same time twice (on Windows it moves in steps).
func (l *CDRLog) nextTime() time.Time {
	l.timeMu.Lock()
	defer l.timeMu.Unlock()
	t := l.now().UTC().Round(0)
	if !t.After(l.last) {
		t = l.last.Add(1)
	}
	l.last = t
	return t
}

// accountCost is cost(account), cached for costCacheTTL.
func (l *CDRLog) accountCost(account string) float64 {
	if l.cost == nil {
		return 0
	}
	now := time.Now()
	l.costMu.Lock()
	c, ok := l.costs[account]
	l.costMu.Unlock()
	if ok && now.Sub(c.at) < costCacheTTL {
		return c.v
	}
	v := l.cost(account)
	l.costMu.Lock()
	l.costs[account] = cachedCost{v: v, at: now}
	l.costMu.Unlock()
	return v
}

// observe is the message log hook: it writes the CDR of a status change.
func (l *CDRLog) observe(prev string, e *MessageLogEntry) {
	if e.Status == prev {
		return
	}
	set := l.settings.Get()
	if set.CDRRetentionDays <= 0 {
		return
	}
	var event, outcome string
	switch e.Status {
	case "rejected":
		event, outcome = CDRSubmit, CDRRejected
	case "forwarded":
		event, outcome = CDRSubmit, CDRAccepted
	case "delivered":
		event, outcome = CDRDelivery, CDRDelivered
	case "failed":
		event, outcome = CDRDelivery, CDRFailed
		if prev == "accepted" || prev == "" {
			event = CDRSubmit // it never reached the next hop
		}
	default:
		return
	}
	rec := CDR{
		Event: event, MsgID: e.GwMsgID, SmscMsgID: e.SmscMsgID,
		Account: e.ConnID, Source: e.SourceAddr, Dest: e.DestAddr, Route: e.Route, Pool: e.Pool,
		Outcome: outcome, Status: e.DLRStatus, Reason: e.Reason, SubmittedAt: e.CreatedAt.UTC(),
	}
	if (set.CDRChargeOn == CDRSubmit && outcome == CDRAccepted) || (set.CDRChargeOn == CDRDelivery && outcome == CDRDelivered) {
		rec.Cost = l.accountCost(e.ConnID)
	}
	_ = l.Add(&rec)
}

// Add writes a record; its ID and Time are set here.
func (l *CDRLog) Add(rec *CDR) error {
	if l == nil || l.store == nil {
		return nil
	}
	rec.Time = l.nextTime()
	rec.ID = fmt.Sprintf("%020d:%s:%s", rec.Time.UnixNano(), rec.MsgID, rec.Event)
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return l.store.db.Set([]byte(cdrPrefix+rec.ID), data, pebble.NoSync)
}

// Prune deletes the records older than the retention; with retention 0 it
// deletes them all.
func (l *CDRLog) Prune() error {
	if l == nil || l.store == nil {
		return nil
	}
	cut := prefixUpperBound([]byte(cdrPrefix))
	if days := l.settings.Get().CDRRetentionDays; days > 0 {
		cut = []byte(fmt.Sprintf("%s%020d", cdrPrefix, l.now().Add(-time.Duration(days)*24*time.Hour).UnixNano()))
	}
	return l.store.db.DeleteRange([]byte(cdrPrefix), cut, pebble.NoSync)
}

// CDRQuery selects records.
type CDRQuery struct {
	From, To time.Time // records at or after From, before To (zero: open)
	Account  string    // exact
	Event    string    // submit | delivery
	Outcome  string
	Before   string // records older than this ID (the next page)
	Limit    int    // at most 500; default 100
}

func (q *CDRQuery) bounds() (lower, upper []byte) {
	lower = []byte(cdrPrefix)
	upper = prefixUpperBound([]byte(cdrPrefix))
	if !q.From.IsZero() {
		lower = []byte(fmt.Sprintf("%s%020d", cdrPrefix, q.From.UnixNano()))
	}
	if !q.To.IsZero() {
		upper = []byte(fmt.Sprintf("%s%020d", cdrPrefix, q.To.UnixNano()))
	}
	if q.Before != "" {
		if b := []byte(cdrPrefix + q.Before); string(b) < string(upper) {
			upper = b
		}
	}
	return lower, upper
}

func (q *CDRQuery) match(r *CDR) bool {
	return (q.Account == "" || r.Account == q.Account) &&
		(q.Event == "" || r.Event == q.Event) &&
		(q.Outcome == "" || r.Outcome == q.Outcome)
}

// each calls fn for the matching records, oldest first (or newest first with
// desc), until fn returns false.
func (l *CDRLog) each(q CDRQuery, desc bool, fn func(*CDR) bool) error {
	lower, upper := q.bounds()
	iter, err := l.store.db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return err
	}
	defer func() { _ = iter.Close() }()
	step := iter.Next
	ok := iter.First()
	if desc {
		step, ok = iter.Prev, iter.Last()
	}
	for ; ok; ok = step() {
		var r CDR
		if json.Unmarshal(iter.Value(), &r) != nil || !q.match(&r) {
			continue
		}
		if !fn(&r) {
			break
		}
	}
	return nil
}

// List returns records newest first and the ID to continue from ("" at the
// end).
func (l *CDRLog) List(q CDRQuery) ([]CDR, string, error) {
	out := []CDR{}
	if l == nil || l.store == nil {
		return out, "", nil
	}
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 100
	}
	next := ""
	err := l.each(q, true, func(r *CDR) bool {
		if len(out) == q.Limit {
			next = out[len(out)-1].ID
			return false
		}
		out = append(out, *r)
		return true
	})
	return out, next, err
}

// CDRTotals are the counts and the cost of one account.
type CDRTotals struct {
	Account   string  `json:"account"`
	Accepted  int     `json:"accepted"`  // submits the next hop accepted
	Rejected  int     `json:"rejected"`  // submits the gateway refused
	Failed    int     `json:"failed"`    // submits and deliveries that failed
	Delivered int     `json:"delivered"` // deliveries
	Cost      float64 `json:"cost"`
}

// Summary totals the matching records per account, sorted by account.
func (l *CDRLog) Summary(q CDRQuery) ([]CDRTotals, error) {
	out := []CDRTotals{}
	if l == nil || l.store == nil {
		return out, nil
	}
	by := map[string]*CDRTotals{}
	err := l.each(q, false, func(r *CDR) bool {
		t := by[r.Account]
		if t == nil {
			t = &CDRTotals{Account: r.Account}
			by[r.Account] = t
		}
		switch r.Outcome {
		case CDRAccepted:
			t.Accepted++
		case CDRRejected:
			t.Rejected++
		case CDRFailed:
			t.Failed++
		case CDRDelivered:
			t.Delivered++
		}
		t.Cost += r.Cost
		return true
	})
	for _, t := range by {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Account < out[j].Account })
	return out, err
}

// cdrColumns are the CSV columns, in order.
var cdrColumns = []string{"id", "time", "event", "msg_id", "smsc_msg_id", "account", "source", "dest", "route", "pool", "outcome", "status", "reason", "cost", "submitted_at"}

// WriteCSV writes the matching records, oldest first, as CSV with a header
// line, and returns how many it wrote.
func (l *CDRLog) WriteCSV(w io.Writer, q CDRQuery) (int, error) {
	cw := csv.NewWriter(w)
	if err := cw.Write(cdrColumns); err != nil {
		return 0, err
	}
	n := 0
	var werr error
	if l != nil && l.store != nil {
		err := l.each(q, false, func(r *CDR) bool {
			werr = cw.Write([]string{
				r.ID, r.Time.Format(time.RFC3339Nano), r.Event, r.MsgID, csvText(r.SmscMsgID), csvText(r.Account),
				csvText(r.Source), csvText(r.Dest), csvText(r.Route), csvText(r.Pool), r.Outcome, csvText(r.Status),
				csvText(r.Reason), strconv.FormatFloat(r.Cost, 'f', -1, 64), r.SubmittedAt.Format(time.RFC3339Nano),
			})
			n++
			return werr == nil
		})
		if err != nil {
			return n, err
		}
	}
	if werr != nil {
		return n, werr
	}
	cw.Flush()
	return n, cw.Error()
}

// csvText keeps a spreadsheet from reading a cell as a formula: a value that
// starts with = @ or a tab, or with + or - not followed by a digit, gets a
// leading apostrophe. Numbers such as +4917012345678 stay as they are.
func csvText(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '@', '\t', '\r':
		return "'" + s
	case '+', '-':
		if len(s) == 1 || s[1] < '0' || s[1] > '9' {
			return "'" + s
		}
	}
	return s
}

// parseCDRTime reads a time of a CDR query: RFC 3339, or a date (YYYY-MM-DD,
// the start of that day in UTC).
func parseCDRTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q: give a date (2026-12-31) or an RFC 3339 time", s)
	}
	return t, nil
}
