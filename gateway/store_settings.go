package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The settings table: accounts, routes, pools, users, API keys, filters and
// devices as JSON, by a key with a prefix per kind.

// SetJSON stores a JSON-serialized value under the given key.
func (s *MessageStore) SetJSON(key string, v any) error {
	return s.SetAll(map[string]any{key: v}, nil)
}

// SetAll stores values and deletes keys in one transaction.
func (s *MessageStore) SetAll(set map[string]any, del []string) error {
	keys, values := make([]string, 0, len(set)), make([]string, 0, len(set))
	for k, v := range set {
		data, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("marshal: %w", err)
		}
		keys, values = append(keys, k), append(values, string(data))
	}
	ctx, cancel := s.query()
	defer cancel()
	b := &pgx.Batch{}
	if len(del) > 0 {
		b.Queue("DELETE FROM settings WHERE key = ANY($1::text[])", del)
	}
	if len(keys) > 0 {
		b.Queue(`INSERT INTO settings (key, value) SELECT k, v::json FROM unnest($1::text[], $2::text[]) AS u(k, v)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, keys, values)
	}
	b.Queue(sqlChanged).QueryRow(s.ownChange)
	return s.db.SendBatch(ctx, b).Close()
}

// sqlChanged tells the other instances that the settings have changed.
const sqlChanged = "UPDATE settings_revision SET n = n + 1 RETURNING n"

func (s *MessageStore) ownChange(row pgx.Row) error {
	var n int64
	if err := row.Scan(&n); err != nil {
		return err
	}
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	s.ownChanges[n] = true
	return nil
}

// settingsChanged reports whether another instance changed the settings since
// the last call. What this one changes it applies itself.
func (s *MessageStore) settingsChanged(revision int64) bool {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	others := false
	for ; s.revision < revision; s.revision++ {
		others = others || !s.ownChanges[s.revision+1]
		delete(s.ownChanges, s.revision+1)
	}
	return others
}

// setNew stores a value unless there is one with that key.
func (s *MessageStore) setNew(key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := s.query()
	defer cancel()
	_, err = s.db.Exec(ctx, "INSERT INTO settings (key, value) VALUES ($1, $2) ON CONFLICT DO NOTHING", key, string(data))
	return err
}

// GetJSON retrieves and deserializes a JSON value by key. It returns
// ErrNotFound if there is none.
func (s *MessageStore) GetJSON(key string, v any) error {
	ctx, cancel := s.query()
	defer cancel()
	var data []byte
	if err := s.db.QueryRow(ctx, "SELECT value FROM settings WHERE key = $1", pgText(key)).Scan(&data); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// touch sets last_used of a value that is still there.
func (s *MessageStore) touch(key string, at time.Time) error {
	ctx, cancel := s.query()
	defer cancel()
	_, err := s.db.Exec(ctx, "UPDATE settings SET value = (value::jsonb || jsonb_build_object('last_used', $2::text))::json WHERE key = $1", key, at.Format(time.RFC3339Nano))
	return err
}

// DeleteKey removes a key from the settings.
func (s *MessageStore) DeleteKey(key string) error { return s.SetAll(nil, []string{key}) }

// ScanPrefix calls fn for each key with the given prefix, in order.
func (s *MessageStore) ScanPrefix(prefix string, fn func(key string, data []byte) error) error {
	return s.scanFrom(prefix, "", 0, fn)
}

// scanFrom is ScanPrefix for up to limit keys (0: all) after the key after.
func (s *MessageStore) scanFrom(prefix, after string, limit int, fn func(key string, data []byte) error) error {
	ctx, cancel := s.query()
	defer cancel()
	var max *int
	if limit > 0 {
		max = &limit
	}
	rows, err := s.db.Query(ctx, "SELECT key, value FROM settings WHERE key >= $1 AND key > $2 AND starts_with(key, $1) ORDER BY key LIMIT $3", prefix, after, max)
	if err != nil {
		return err
	}
	type entry struct {
		Key   string
		Value []byte
	}
	// All of them first: fn can use the store.
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entry])
	if err != nil {
		return err
	}
	for _, e := range list {
		if err := fn(e.Key, e.Value); err != nil {
			return err
		}
	}
	return nil
}
