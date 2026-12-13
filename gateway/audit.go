package gateway

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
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

// auditPrefix keys the audit log: "audit:{unix nano, 20 digits}:{seq, 6 digits}".
const auditPrefix = "audit:"

// AuditLog is the append-only log of admin changes, in the store.
type AuditLog struct {
	store *MessageStore
	seq   atomic.Uint64
}

// NewAuditLog returns the audit log kept in store.
func NewAuditLog(store *MessageStore) *AuditLog { return &AuditLog{store: store} }

// Add appends an entry; ID and TS are set here. The write is synced: an
// operator's change is recorded before it is answered.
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
	return l.store.db.Set([]byte(auditPrefix+e.ID), data, pebble.Sync)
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
	upper := prefixUpperBound([]byte(auditPrefix))
	if q.Before != "" {
		upper = []byte(auditPrefix + q.Before)
	}
	iter, err := l.store.db.NewIter(&pebble.IterOptions{LowerBound: []byte(auditPrefix), UpperBound: upper})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = iter.Close() }()
	text := strings.ToLower(q.Text)
	out := []AuditEntry{}
	next := ""
	for iter.Last(); iter.Valid(); iter.Prev() {
		var e AuditEntry
		if json.Unmarshal(iter.Value(), &e) != nil {
			continue
		}
		if q.User != "" && e.User != q.User {
			continue
		}
		if text != "" && !strings.Contains(strings.ToLower(e.Action+" "+e.Target+" "+strings.Join(e.Detail, " ")), text) {
			continue
		}
		if len(out) == q.Limit {
			next = out[len(out)-1].ID
			break
		}
		out = append(out, e)
	}
	return out, next, nil
}

// Prune deletes the entries older than retention.
func (l *AuditLog) Prune(retention time.Duration) error {
	cut := fmt.Sprintf("%s%020d", auditPrefix, time.Now().Add(-retention).UnixNano())
	return l.store.db.DeleteRange([]byte(auditPrefix), []byte(cut), pebble.NoSync)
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
