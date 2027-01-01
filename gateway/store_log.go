package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// MessageLogEntry represents a logged message for search and tracking. One
// without a result is a row of messages, one with a result a row of message_log.
type MessageLogEntry struct {
	GwMsgID    string `json:"gw_msg_id"`
	SmscMsgID  string `json:"smsc_msg_id,omitempty"`
	ConnID     string `json:"conn_id"`
	SourceAddr string `json:"source_addr"`
	DestAddr   string `json:"dest_addr"`
	Status     string `json:"status"` // accepted, forwarded, delivered, failed, rejected
	DLRStatus  string `json:"dlr_status,omitempty"`
	Reason     string `json:"reason,omitempty"` // why the last attempt failed, or why it was refused
	Route      string `json:"route,omitempty"`  // MT route prefix, once forwarded
	Pool       string `json:"pool,omitempty"`   // next-hop pool, once forwarded
	// Callback is the state of the receipt's HTTP callback: waiting,
	// delivered or failed; "" without one. CallbackReason is why its last
	// attempt failed.
	Callback       string    `json:"callback,omitempty"`
	CallbackReason string    `json:"callback_reason,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`

	// For GET /api/v1/sms/{id}.
	reference, keyID string
	waiting          bool // for another attempt
	unsent           bool // not given to a next hop yet
	held             bool // not with a next hop: it waits for another attempt or for its handset
}

// MessageFilter specifies criteria for querying message logs.
type MessageFilter struct {
	ConnID string
	Status string
	From   string // source address substring match
	To     string // dest address substring match
	After  time.Time
	Before time.Time
	Limit  int
}

// LogMessage writes a submit that was refused, or that ended elsewhere, to the
// log. Its id is made here when it has none.
func (s *MessageStore) LogMessage(e *MessageLogEntry) error {
	if e.GwMsgID == "" {
		e.GwMsgID = newMsgID()
	}
	now := time.Now()
	if e.CreatedAt.IsZero() {
		e.CreatedAt = now
	}
	e.UpdatedAt = now
	c := *e
	s.w.put(&change{kind: changeLog, id: uuidOf(e.GwMsgID), at: now, log: &c, lazy: true})
	return nil
}

const (
	logOpen = `SELECT id, smsc_id, account, source, msisdn, CASE state WHEN 2 THEN 'forwarded' ELSE 'accepted' END, '', reason, route, pool,
		'', '', coalesce(answered_at, to_timestamp(0)), reference, key_id, state < 2 AND queue > 0, state = 0 AND queue = 0, state = 0 AND queue > 0 FROM messages WHERE `
	logEnded = `SELECT id, smsc_id, account, source, msisdn, status, dlr_status, reason, route, pool,
		callback, callback_reason, ended_at, reference, key_id, false, false, false FROM message_log WHERE `
)

func scanLog(row pgx.CollectableRow) (*MessageLogEntry, error) {
	e := &MessageLogEntry{}
	var id msgUUID
	err := row.Scan(&id, &e.SmscMsgID, &e.ConnID, &e.SourceAddr, &e.DestAddr, &e.Status, &e.DLRStatus, &e.Reason, &e.Route, &e.Pool,
		&e.Callback, &e.CallbackReason, &e.UpdatedAt, &e.reference, &e.keyID, &e.waiting, &e.unsent, &e.held)
	e.GwMsgID, e.CreatedAt = idString(id), idTime(id)
	if e.UpdatedAt.Before(e.CreatedAt) {
		e.UpdatedAt = e.CreatedAt
	}
	return e, err
}

// GetMessage returns the log entry of a message, nil if there is none.
func (s *MessageStore) GetMessage(gwMsgID string) (*MessageLogEntry, error) {
	id, ok := parseMsgID(gwMsgID)
	if !ok {
		return nil, nil
	}
	ctx, cancel := s.query()
	defer cancel()
	rows, err := s.db.Query(ctx, logOpen+"id = $1 UNION ALL "+logEnded+"id = $1 AND ended_at >= $2 LIMIT 1", id, idTime(id).Add(-time.Minute))
	if err != nil {
		return nil, err
	}
	e, err := pgx.CollectOneRow(rows, scanLog)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return e, err
}

// QueryMessages queries message log entries matching the given filter.
// Results are returned in reverse chronological order (newest first).
func (s *MessageStore) QueryMessages(f MessageFilter) ([]*MessageLogEntry, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	var q sqlArgs
	if f.ConnID != "" {
		q.where("account = %s", pgText(f.ConnID))
	}
	if f.From != "" {
		q.where("strpos(source, %s) > 0", pgText(f.From))
	}
	if f.To != "" {
		q.where("strpos(msisdn, %s) > 0", pgText(f.To))
	}
	if !f.After.IsZero() {
		q.where("id >= %s", firstID(f.After))
	}
	if !f.Before.IsZero() {
		q.where("id < %s", firstID(f.Before.Add(time.Millisecond)))
	}
	open, ended := q, q
	switch f.Status {
	case "":
	case "accepted":
		open.and("state < 2")
		ended.and("false")
	case "forwarded":
		open.and("state = 2")
		ended.and("false")
	default:
		open.and("false")
		ended.where("status = %s", f.Status)
		open.args = ended.args
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*queryTimeout)
	defer cancel()
	tail := fmt.Sprintf(" ORDER BY id DESC LIMIT %d", limit)
	rows, err := s.db.Query(ctx, "("+logOpen+open.cond()+tail+") UNION ALL ("+logEnded+ended.cond()+tail+")"+tail, ended.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanLog)
}

// sqlArgs builds a WHERE condition.
type sqlArgs struct {
	conds []string
	args  []any
}

func (q *sqlArgs) where(cond string, arg any) {
	q.args = append(q.args[:len(q.args):len(q.args)], arg)
	q.and(fmt.Sprintf(cond, fmt.Sprintf("$%d", len(q.args))))
}

func (q *sqlArgs) and(cond string) { q.conds = append(q.conds[:len(q.conds):len(q.conds)], cond) }

func (q *sqlArgs) cond() string {
	if len(q.conds) == 0 {
		return "true"
	}
	return strings.Join(q.conds, " AND ")
}
