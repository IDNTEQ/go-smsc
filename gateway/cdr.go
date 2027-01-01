package gateway

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// CDRs (call detail records) for billing. One record is written when a
// message reaches each of two points, in the same transaction as the change of
// the message itself (store_writer.go):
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

// CDRLog prices and reads the CDRs in the store.
type CDRLog struct {
	store    *MessageStore
	settings *SettingsStore
	cost     func(account string) float64

	costMu sync.Mutex
	costs  map[string]cachedCost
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
	l := &CDRLog{store: store, settings: settings, cost: cost, costs: map[string]cachedCost{}}
	if store != nil {
		store.cdrs.Store(l)
	}
	return l
}

// enabled reports whether CDRs are written.
func (l *CDRLog) enabled() bool { return l != nil && l.settings.Get().CDRRetentionDays > 0 }

// costOf is what the account pays for a message when the event (CDRSubmit: the
// next hop accepted it, CDRDelivery: it was delivered) is the one charged for.
func (l *CDRLog) costOf(account, event string) float64 {
	if !l.enabled() || l.settings.Get().CDRChargeOn != event {
		return 0
	}
	return l.accountCost(account)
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

// Prune deletes the records older than the retention, a day at a time; with
// retention 0 it deletes them all.
func (l *CDRLog) Prune(ctx context.Context) error {
	if l == nil || l.store == nil {
		return nil
	}
	days := l.settings.Get().CDRRetentionDays
	if days <= 0 {
		var some bool
		err := l.store.db.QueryRow(ctx, "SELECT EXISTS (SELECT FROM cdrs)").Scan(&some)
		if err == nil && some {
			_, err = l.store.db.Exec(ctx, "TRUNCATE cdrs")
		}
		if err != nil {
			return err
		}
	}
	return l.store.keepPartitions(ctx, "cdrs", time.Duration(days)*day, day)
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

// cdrID is the ID of a record. IDs sort by time.
func cdrID(at time.Time, msg msgUUID, event string) string {
	return fmt.Sprintf("%020d:%s:%s", at.UnixNano(), idString(msg), event)
}

func (q *CDRQuery) args() (a sqlArgs, err error) {
	if !q.From.IsZero() {
		a.where("at >= %s", q.From)
	}
	if !q.To.IsZero() {
		a.where("at < %s", q.To)
	}
	for column, v := range map[string]string{"account": q.Account, "event": q.Event, "outcome": q.Outcome} {
		if v != "" {
			a.where(column+" = %s", pgText(v))
		}
	}
	if q.Before != "" {
		parts := strings.Split(q.Before, ":")
		var nano int64
		var id msgUUID
		ok := len(parts) == 3
		if ok {
			nano, err = strconv.ParseInt(parts[0], 10, 64)
			id, ok = parseMsgID(parts[1])
		}
		if !ok || err != nil {
			return a, fmt.Errorf("%q is not the id of a record", q.Before)
		}
		n := len(a.args)
		a.args = append(a.args, time.Unix(0, nano), id, parts[2])
		a.and(fmt.Sprintf("(at, msg_id, event) < ($%d, $%d, $%d)", n+1, n+2, n+3))
	}
	return a, nil
}

// each calls fn for the matching records, oldest first (or up to limit, newest
// first), until fn fails.
func (l *CDRLog) each(ctx context.Context, q CDRQuery, limit int, fn func(*CDR) error) error {
	a, err := q.args()
	if err != nil {
		return err
	}
	order := " ORDER BY at, msg_id, event"
	if limit > 0 {
		order = fmt.Sprintf(" ORDER BY at DESC, msg_id DESC, event DESC LIMIT %d", limit)
	}
	rows, err := l.store.db.Query(ctx, "SELECT at, msg_id, event, smsc_id, account, source, msisdn, route, pool, outcome, status, reason, cost FROM cdrs WHERE "+a.cond()+order, a.args...)
	if err != nil {
		return err
	}
	var r CDR
	var id msgUUID
	_, err = pgx.ForEachRow(rows, []any{&r.Time, &id, &r.Event, &r.SmscMsgID, &r.Account, &r.Source, &r.Dest, &r.Route, &r.Pool, &r.Outcome, &r.Status, &r.Reason, &r.Cost}, func() error {
		c := r
		c.Time = c.Time.UTC()
		c.ID, c.MsgID, c.SubmittedAt = cdrID(c.Time, id, c.Event), idString(id), idTime(id).UTC()
		return fn(&c)
	})
	return err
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*queryTimeout)
	defer cancel()
	next := ""
	err := l.each(ctx, q, q.Limit+1, func(r *CDR) error {
		if len(out) == q.Limit {
			next = out[len(out)-1].ID
			return nil
		}
		out = append(out, *r)
		return nil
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
	a, err := q.args()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*queryTimeout)
	defer cancel()
	rows, err := l.store.db.Query(ctx, `SELECT account, count(*) FILTER (WHERE outcome = 'accepted'), count(*) FILTER (WHERE outcome = 'rejected'),
		count(*) FILTER (WHERE outcome = 'failed'), count(*) FILTER (WHERE outcome = 'delivered'), sum(cost)
		FROM cdrs WHERE `+a.cond()+` GROUP BY account ORDER BY account COLLATE "C"`, a.args...)
	if err != nil {
		return nil, err
	}
	var t CDRTotals
	_, err = pgx.ForEachRow(rows, []any{&t.Account, &t.Accepted, &t.Rejected, &t.Failed, &t.Delivered, &t.Cost}, func() error {
		out = append(out, t)
		return nil
	})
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
	if l != nil && l.store != nil {
		// As long as the reader takes: it can be millions of records.
		err := l.each(context.Background(), q, 0, func(r *CDR) error {
			n++
			return cw.Write([]string{
				r.ID, r.Time.Format(time.RFC3339Nano), r.Event, r.MsgID, csvText(r.SmscMsgID), csvText(r.Account),
				csvText(r.Source), csvText(r.Dest), csvText(r.Route), csvText(r.Pool), r.Outcome, csvText(r.Status),
				csvText(r.Reason), strconv.FormatFloat(r.Cost, 'f', -1, 64), r.SubmittedAt.Format(time.RFC3339Nano),
			})
		})
		if err != nil {
			return n, err
		}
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
