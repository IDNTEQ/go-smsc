package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// Several instances share one database. They do not talk to each other: each
// looks into the database once a second, and a notification says "look now".
// A lost notification costs that second.
//
// What only one of them can have at a time is a row in leases. Its primary key
// decides who gets it, and it goes with the row of its instance.

// watchEvery is how often an instance looks at the others and at what waits. It
// is a variable for the tests.
var watchEvery = time.Second

// numberGroups are the parts of the numbers, by a hash. Messages for one
// handset go out one after the other when it is back, so the next attempts for a
// number are made by the instance that has its group.
const numberGroups = 256

const groupOfNumber = "(hashtext(ltrim(msisdn, '+')) & 255)"

const leaseNumbers = "numbers"

type lease struct {
	n     int64 // no other one had this number
	slot  int
	owner int32
	up    bool
}

// view is what the database said about the instances and their work.
type view struct {
	at        time.Time        // it is not older than this
	instances map[int32]string // running, by id; this one included
	lastID    int32            // of the last one that started
	leases    map[string][]lease
	revision  int64
	loads     map[string]Load // of the other instances together, by account

	// Something waits there.
	lanes           []string
	clients, movers []string // accounts with receipts or MO, and with MO
	targets         []string // of callbacks that are due
}

// storeHooks are what the gateway does when something in the database asks for it.
type storeHooks struct {
	taken func([]*PendingSubmit) // messages of an instance that is gone, which may have been sent
	look  func(*view)            // every second
	note  func(kind, arg string) // an instance has something for the others
	// retrying returns the numbers whose messages are being sent again.
	retrying func() []string
	cut      func() // the claim can have ended: no database for that long
}

// Kinds of notes.
const (
	noteLane   = "lane"   // messages for a next hop
	noteClient = "client" // a receipt for an account
	noteMO     = "mo"     // an MO for an account
	noteDevice = "device" // a device has connected
	noteAlert  = "alert"  // the handset with this number is back
)

// watch sets the hooks. Messages taken over so far go to taken at once.
func (s *MessageStore) watch(h storeHooks) {
	s.hookMu.Lock()
	s.hooks = h
	list := s.orphans
	s.orphans = nil
	s.hookMu.Unlock()
	h.taken(list)
}

func (s *MessageStore) currentHooks() storeHooks {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	return s.hooks
}

// orphaned passes on messages taken over, or keeps them for watch.
func (s *MessageStore) orphaned(list []*PendingSubmit) {
	s.hookMu.Lock()
	taken := s.hooks.taken
	if taken == nil {
		s.orphans = append(s.orphans, list...)
	}
	s.hookMu.Unlock()
	if taken != nil && len(list) > 0 {
		taken(list)
	}
}

// seen returns the last view, nil before the first.
func (s *MessageStore) seen() *view { return s.view.Load() }

// expect adds something to the view before the next look finds it.
func (s *MessageStore) expect(add func(*view)) {
	old := s.seen()
	v := *old
	add(&v)
	s.view.CompareAndSwap(old, &v) // a newer one has it
}

// live returns how many instances are running.
func (s *MessageStore) live() int {
	if v := s.seen(); v != nil {
		return max(1, len(v.instances))
	}
	return 1
}

// Alone reports whether no other instance is running.
func (s *MessageStore) Alone() bool {
	return s.live() == 1
}

// runWatch looks at the database until ctx ends.
func (s *MessageStore) runWatch(ctx context.Context) {
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	counted := time.Now()
	pause := time.Minute
	for {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
		before := s.seen()
		if err := s.lookAround(ctx); err != nil {
			if ctx.Err() == nil {
				s.logger.Debug("cannot look at the other instances", zap.Error(err))
			}
			s.watchedSince = time.Time{}
			// By its own clock, from before the last extension was asked for. Alone,
			// nobody takes anything over.
			if cut := s.currentHooks().cut; cut != nil && !s.Alone() && time.Since(time.Unix(0, s.extended.Load())) > claimTime {
				cut()
			}
			continue
		}
		now := time.Now()
		if s.watchedSince.IsZero() || now.Sub(s.watchedAt) > claimTime/2 {
			s.watchedSince = now
		}
		s.watchedAt = now
		if len(s.seen().instances) != len(before.instances) {
			pause = 0
		}
		if now.Sub(counted) >= pause {
			if err := s.count(ctx); err != nil {
				s.logger.Debug("cannot count what waits", zap.Error(err))
			}
			// At most a twentieth of the time.
			counted = time.Now()
			pause = 20 * counted.Sub(now)
			if s.Alone() {
				pause = max(pause, time.Minute)
			} else {
				pause = max(pause, 5*time.Second)
			}
		}
		if look := s.currentHooks().look; look != nil {
			look(s.seen())
		}
	}
}

// firstOfEach reads the distinct values of a column by its index, a probe each.
func firstOfEach(column, table, where string) string {
	return strings.NewReplacer("$column", column, "$table", table, "$where", where).Replace(
		`WITH RECURSIVE v AS ((SELECT $column AS x FROM $table WHERE $where ORDER BY $column LIMIT 1)
			UNION ALL SELECT (SELECT $column FROM $table WHERE $where AND $column > v.x ORDER BY $column LIMIT 1) FROM v WHERE v.x IS NOT NULL)
		SELECT x FROM v WHERE x IS NOT NULL`)
}

var (
	sqlLanes   = firstOfEach("lane", "messages", "waits")
	sqlClients = firstOfEach("account", "to_clients", "owner IS NULL")
	sqlMovers  = firstOfEach("account", "to_clients", "mo AND owner IS NULL")
	sqlTargets = "SELECT t.x FROM (" + firstOfEach("target", "to_http", "owner IS NULL") + `) AS t
		WHERE EXISTS (SELECT FROM to_http WHERE target = t.x AND owner IS NULL AND due <= now())`
)

// lookAround reads the view, takes over what belongs to instances that are gone,
// and takes this instance's part of the numbers.
func (s *MessageStore) lookAround(ctx context.Context) error {
	qctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	v := &view{at: time.Now(), instances: map[int32]string{}, leases: map[string][]lease{}, loads: map[string]Load{}}
	gone := false
	b := &pgx.Batch{}
	if s.seen() != nil && !s.Alone() {
		loads, err := json.Marshal(s.LocalLoads())
		if err != nil {
			return err
		}
		b.Queue("UPDATE instances SET loads = $2::json WHERE id = $1", s.id, string(loads))
	}
	b.Queue("SELECT id, name, expires < now(), coalesce(loads, '{}') FROM instances").Query(func(rows pgx.Rows) error {
		var id int32
		var name string
		var expired bool
		var loads []byte
		_, err := pgx.ForEachRow(rows, []any{&id, &name, &expired, &loads}, func() error {
			if expired && id != s.id {
				gone = true
				return nil
			}
			v.instances[id] = name
			if id == s.id {
				return nil
			}
			theirs := map[string]Load{}
			if err := json.Unmarshal(loads, &theirs); err != nil {
				s.logger.Debug("the load of an instance", zap.String("instance", name), zap.Error(err))
			}
			for account, l := range theirs {
				v.loads[account] = v.loads[account].plus(l)
			}
			return nil
		})
		return err
	})
	b.Queue("SELECT last_value FROM instances_id_seq").QueryRow(func(row pgx.Row) error { return row.Scan(&v.lastID) })
	b.Queue("SELECT n FROM settings_revision").QueryRow(func(row pgx.Row) error { return row.Scan(&v.revision) })
	b.Queue("SELECT name, n, slot, owner, up FROM leases").Query(func(rows pgx.Rows) error {
		var name string
		var l lease
		_, err := pgx.ForEachRow(rows, []any{&name, &l.n, &l.slot, &l.owner, &l.up}, func() error {
			v.leases[name] = append(v.leases[name], l)
			return nil
		})
		return err
	})
	for _, q := range []struct {
		sql string
		to  *[]string
	}{{sqlLanes, &v.lanes}, {sqlClients, &v.clients}, {sqlMovers, &v.movers}, {sqlTargets, &v.targets}} {
		b.Queue(q.sql).Query(func(rows pgx.Rows) (err error) {
			*q.to, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
	}
	if err := s.db.SendBatch(qctx, b).Close(); err != nil {
		return err
	}
	gone = gone && s.sureOfExpiry() // of an expired one; one that stopped is surely gone
	from := s.id
	if before := s.seen(); before != nil {
		for id := range before.instances {
			gone = gone || v.instances[id] == ""
		}
		from = before.lastID
	}
	for id := from + 1; id <= v.lastID; id++ { // came and went since then
		gone = gone || v.instances[id] == ""
	}
	if gone {
		if err := s.takeOverGone(qctx); err != nil {
			return err
		}
	}
	mine, surplus, err := s.divide(qctx, v, leaseNumbers, numberGroups)
	if err != nil {
		return err
	}
	s.numbers.Store(&mine)
	s.view.Store(v)
	return s.freeNumbers(qctx, surplus)
}

// freeNumbers gives back groups of numbers, except those in which a message is
// being sent again: the next one for the same handset waits for it. They are still
// too many at the next look.
func (s *MessageStore) freeNumbers(ctx context.Context, slots []int) error {
	if len(slots) == 0 || !s.retryMu.TryLock() {
		return nil
	}
	defer s.retryMu.Unlock()
	var busy []string
	if f := s.currentHooks().retrying; f != nil {
		busy = f()
	}
	_, err := s.db.Exec(ctx, `DELETE FROM leases WHERE name = $1 AND slot = ANY($2::int[]) AND owner = $3
		AND NOT slot = ANY(SELECT `+groupOfNumber+` FROM unnest($4::text[]) AS msisdn)`, leaseNumbers, slots, s.id, notNil(busy))
	return err
}

// sureOfExpiry: after an outage of the database every claim has ended, and the
// others need the time to extend theirs. So another instance counts as gone only
// for one that has seen the database all the time of a claim.
func (s *MessageStore) sureOfExpiry() bool {
	return !s.watchedSince.IsZero() && time.Since(s.watchedSince) >= claimTime
}

// takeOverGone removes the instances whose claim has ended and takes over
// their messages and those of instances that stopped.
func (s *MessageStore) takeOverGone(ctx context.Context) error {
	var list []*PendingSubmit
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) (err error) {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(lockInstances)); err != nil {
			return err
		}
		// This one can have been removed meanwhile; then nothing is for it.
		if err := tx.QueryRow(ctx, "SELECT id FROM instances WHERE id = $1", s.id).Scan(new(int32)); err != nil {
			return err
		}
		if s.sureOfExpiry() {
			if err := removeGone(ctx, tx, "id <> $1 AND expires < now()", s.id); err != nil {
				return err
			}
		}
		list, err = s.takeOver(ctx, tx)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		s.loseClaim()
	}
	if err != nil {
		return err
	}
	if len(list) > 0 {
		s.logger.Warn("messages of an instance that is gone: taken over", zap.Int("sent_or_ended", len(list)))
	}
	s.orphaned(list)
	return nil
}

// ---- leases ----

// takeSlots takes free slots and returns those that are this instance's now. It
// can have had some before: a view is older than what came after it.
func (s *MessageStore) takeSlots(ctx context.Context, name string, up bool, slots ...int) ([]int, error) {
	if len(slots) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, "INSERT INTO leases (name, slot, owner, up) SELECT $1, n, $2, $3 FROM unnest($4::int[]) AS n ON CONFLICT (name, slot) DO UPDATE SET up = leases.up WHERE leases.owner = excluded.owner RETURNING slot", name, s.id, up, slots)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int])
}

// free gives slots back.
func (s *MessageStore) free(ctx context.Context, name string, slots ...int) error {
	if len(slots) == 0 {
		return nil
	}
	_, err := s.db.Exec(ctx, "DELETE FROM leases WHERE name = $1 AND slot = ANY($2::int[]) AND owner = $3", name, slots, s.id)
	return err
}

// freeAll gives back every slot of a name that this instance has.
func (s *MessageStore) freeAll(ctx context.Context, name string) error {
	_, err := s.db.Exec(ctx, "DELETE FROM leases WHERE name = $1 AND owner = $2", name, s.id)
	return err
}

// setUp marks the slots that work, of those that this instance has.
func (s *MessageStore) setUp(ctx context.Context, name string, slots []int) error {
	_, err := s.db.Exec(ctx, "UPDATE leases SET up = slot = ANY($2::int[]) WHERE name = $1 AND owner = $3 AND up <> (slot = ANY($2::int[]))", name, notNil(slots), s.id)
	return err
}

// lookAt reads who has the slots of a name now.
func (s *MessageStore) lookAt(ctx context.Context, name string) (*view, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	v := &view{at: time.Now(), instances: map[int32]string{}, leases: map[string][]lease{}}
	b := &pgx.Batch{}
	b.Queue("SELECT id, name FROM instances WHERE expires > now()").Query(func(rows pgx.Rows) error {
		var id int32
		var name string
		_, err := pgx.ForEachRow(rows, []any{&id, &name}, func() error { v.instances[id] = name; return nil })
		return err
	})
	b.Queue("SELECT n, slot, owner, up FROM leases WHERE name = $1", name).Query(func(rows pgx.Rows) error {
		var l lease
		_, err := pgx.ForEachRow(rows, []any{&l.n, &l.slot, &l.owner, &l.up}, func() error { v.leases[name] = append(v.leases[name], l); return nil })
		return err
	})
	return v, s.db.SendBatch(ctx, b).Close()
}

// divide takes this instance's part of the slots 0 to n-1, as far as they are
// free, and returns what it has now and what of that it must give back: with
// live instances nobody has more than n/live, rounded up. So they all come to
// that without a leader.
func (s *MessageStore) divide(ctx context.Context, v *view, name string, n int) (mine, surplus []int, err error) {
	return s.divideUpTo(ctx, v, name, n, n)
}

// divideUpTo is divide for an instance that wants no more than most.
func (s *MessageStore) divideUpTo(ctx context.Context, v *view, name string, n, most int) (mine, surplus []int, err error) {
	taken := make([]bool, n)
	for _, l := range v.leases[name] {
		if l.slot < n {
			taken[l.slot] = true
		}
		if l.owner != s.id {
			continue
		}
		if l.slot < n {
			mine = append(mine, l.slot)
		} else {
			surplus = append(surplus, l.slot)
		}
	}
	slices.Sort(mine)
	live := max(1, len(v.instances))
	part := min((n+live-1)/live, most)
	if len(mine) > part {
		return mine[:part], append(surplus, mine[part:]...), nil
	}
	var want []int
	for i := 0; i < n && len(mine)+len(want) < part; i++ {
		if !taken[i] {
			want = append(want, i)
		}
	}
	got, err := s.takeSlots(ctx, name, false, want...)
	return append(mine, got...), surplus, err
}

// ---- notes ----

// runNotes listens for notes of the other instances until ctx ends.
func (s *MessageStore) runNotes(ctx context.Context) {
	for ctx.Err() == nil {
		if err := s.listen(ctx); err != nil && ctx.Err() == nil {
			s.logger.Debug("no notifications from the database", zap.Error(err))
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
		}
	}
}

func (s *MessageStore) listen(ctx context.Context) error {
	c, err := s.db.Acquire(ctx)
	if err != nil {
		return err
	}
	conn := c.Hijack()
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, "LISTEN "+s.channel); err != nil {
		return err
	}
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		kind, arg, _ := strings.Cut(n.Payload, ":")
		if note := s.currentHooks().note; note != nil && n.PID != conn.PgConn().PID() {
			note(kind, arg)
		}
	}
}

// tell sends a note to the others, if there are any.
func (s *MessageStore) tell(kind, arg string) {
	if s.Alone() {
		return
	}
	ctx, cancel := s.query()
	defer cancel()
	if _, err := s.db.Exec(ctx, "SELECT pg_notify($1, $2)", s.channel, kind+":"+arg); err != nil {
		s.logger.Debug("cannot notify the other instances", zap.Error(err))
	}
}
