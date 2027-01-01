package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

// AuditEntry is one change made through the admin API, or a sign-in.
type AuditEntry struct {
	ID     string    `json:"id"`
	TS     time.Time `json:"ts"`
	User   string    `json:"user"`
	Role   string    `json:"role,omitempty"`
	Via    string    `json:"via,omitempty"`
	Action string    `json:"action"`
	Target string    `json:"target,omitempty"`
	Detail []string  `json:"detail,omitempty"`
	Remote string    `json:"remote,omitempty"`
}

// AuditLog is the append-only log of admin changes, in the store.
type AuditLog struct {
	store *MessageStore
	seq   atomic.Uint64
}

// NewAuditLog returns the audit log kept in store.
func NewAuditLog(store *MessageStore) *AuditLog { return &AuditLog{store: store} }

// Add appends an entry; ID ("{unix nano, 20 digits}:{seq, 6 digits}") and TS are
// set here. An operator's change is recorded before it is answered.
func (l *AuditLog) Add(e AuditEntry) error {
	if l == nil || l.store == nil {
		return nil
	}
	now := time.Now().UTC()
	e.TS = now
	e.ID = fmt.Sprintf("%020d:%06d", now.UnixNano(), l.seq.Add(1)%1000000)
	data, err := json.Marshal(&e)
	if err != nil {
		return err
	}
	ctx, cancel := l.store.query()
	defer cancel()
	_, err = l.store.db.Exec(ctx, "INSERT INTO audit (id, at, entry) VALUES ($1, $2, $3)", e.ID, now, string(data))
	return err
}

// AuditQuery selects audit entries.
type AuditQuery struct {
	Before string // entries older than this ID
	User   string // exact user name
	Text   string // in the action, target or detail, any case
	Limit  int
}

// List returns entries newest first and the ID to continue from ("" at the end).
func (l *AuditLog) List(q AuditQuery) ([]AuditEntry, string, error) {
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 100
	}
	var a sqlArgs
	if q.Before != "" {
		a.where("id < %s", pgText(q.Before))
	}
	if q.User != "" {
		a.where("entry->>'user' = %s", pgText(q.User))
	}
	if q.Text != "" {
		a.where(`strpos(lower(concat_ws(' ', entry->>'action', entry->>'target',
			(SELECT string_agg(d, ' ') FROM json_array_elements_text(entry->'detail') AS d))), %s) > 0`, strings.ToLower(pgText(q.Text)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*queryTimeout)
	defer cancel()
	rows, err := l.store.db.Query(ctx, fmt.Sprintf("SELECT entry FROM audit WHERE %s ORDER BY id DESC LIMIT %d", a.cond(), q.Limit+1), a.args...)
	if err != nil {
		return nil, "", err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[AuditEntry])
	if err != nil || len(out) <= q.Limit {
		return append([]AuditEntry{}, out...), "", err
	}
	return out[:q.Limit], out[q.Limit-1].ID, nil
}

// Prune deletes the entries older than retention.
func (l *AuditLog) Prune(retention time.Duration) error {
	ctx, cancel := l.store.query()
	defer cancel()
	_, err := l.store.db.Exec(ctx, "DELETE FROM audit WHERE id < $1", fmt.Sprintf("%020d", time.Now().Add(-retention).UnixNano()))
	return err
}

// secretField reports whether a field's value must never be shown.
func secretField(name string) bool {
	n := strings.ToLower(name)
	for _, s := range []string{"password", "secret", "hash", "token", "key"} {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

// auditDiff lists the fields that differ between two values of the same
// type (either may be nil): "field: old → new", or "field: value" for a new
// object. Secret fields show only "field changed".
func auditDiff(before, after any) []string {
	a, b := fieldMap(before), fieldMap(after)
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	var out []string
	for _, k := range names {
		if k == "created_at" || k == "updated_at" {
			continue
		}
		va, vb := a[k], b[k]
		if reflect.DeepEqual(va, vb) {
			continue
		}
		switch {
		case secretField(k):
			if !isZero(vb) || !isZero(va) {
				out = append(out, k+" changed")
			}
		case a == nil:
			if !isZero(vb) {
				out = append(out, k+": "+show(vb))
			}
		case b == nil:
			if !isZero(va) {
				out = append(out, k+": "+show(va))
			}
		default:
			out = append(out, k+": "+show(va)+" → "+show(vb))
		}
	}
	return out
}

func fieldMap(v any) map[string]any {
	if v == nil || (reflect.ValueOf(v).Kind() == reflect.Pointer && reflect.ValueOf(v).IsNil()) {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

func isZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case bool:
		return !x
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

func show(v any) string {
	if isZero(v) {
		switch v.(type) {
		case bool:
			return "false"
		case float64:
			return "0"
		}
		return "none"
	}
	var s string
	if str, ok := v.(string); ok {
		s = str
	} else {
		b, _ := json.Marshal(v)
		s = string(b)
	}
	if len(s) > 80 {
		s = s[:77] + "..."
	}
	return s
}
