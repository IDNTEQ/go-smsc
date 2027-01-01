package gateway

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// The connection to PostgreSQL, the schema, message ids, and the claim that
// makes this process the owner of its messages.

//go:embed schema/*.sql
var schemaFiles embed.FS

// Advisory locks.
const (
	lockSchema = 0x736d7363_0001 + iota
	lockInstances
	lockPartitions
)

const (
	// minPostgres is the oldest PostgreSQL the store runs on.
	minPostgres = 150000
	// queryConns are the connections for everything but the message writes.
	queryConns = 8
)

// claimTime is how long the claim of an instance lasts, and claimEvery how
// often it is extended. Another instance takes over the messages when it has
// ended. They are variables for the tests.
var (
	claimTime  = 15 * time.Second
	claimEvery = 3 * time.Second
)

// ErrClaimLost: another gateway has taken over the messages of this one. The
// process must end: what it still has in memory is not its own any more.
var ErrClaimLost = errors.New("another instance has taken over the messages of this one")

var idText = base32.HexEncoding.WithPadding(base32.NoPadding)

type msgUUID = [16]byte

// newMsgID returns a UUIDv7 as 26 letters and digits, which sort by time.
func newMsgID() string { return idString(newUUIDv7(time.Now())) }

func newUUIDv7(t time.Time) (u msgUUID) {
	_, _ = rand.Read(u[6:]) // never fails
	setUUIDTime(&u, t)
	u[6], u[8] = u[6]&0x0f|0x70, u[8]&0x3f|0x80
	return u
}

func setUUIDTime(u *msgUUID, t time.Time) {
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(max(t.UnixMilli(), 0)))
	copy(u[:6], ms[2:])
}

func idString(u msgUUID) string { return idText.EncodeToString(u[:]) }

// parseMsgID reads an id of newMsgID; ok is false for anything else.
func parseMsgID(id string) (u msgUUID, ok bool) {
	if len(id) != 26 {
		return u, false
	}
	n, err := idText.Decode(u[:], []byte(id))
	return u, err == nil && n == len(u)
}

// idTime is when the message with an id was accepted, to the millisecond.
func idTime(u msgUUID) time.Time {
	return time.UnixMilli(int64(binary.BigEndian.Uint64(append([]byte{0, 0}, u[:6]...))))
}

// firstID is lower than every id of a message accepted at t or later.
func firstID(t time.Time) (u msgUUID) {
	setUUIDTime(&u, t)
	return u
}

// pgText makes s fit for a text column, which takes valid UTF-8 without NUL. An
// address in another character set stays as it was in the body of its message.
func pgText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "\uFFFD")
	}
	return s
}

// dbPools opens the connections: one pool for the writers of the messages, one
// for the rest, so that a long query does not hold up the messages.
func dbPools(ctx context.Context, url string, writers int) (write, query *pgxpool.Pool, err error) {
	open := func(conns int, params map[string]string) (*pgxpool.Pool, error) {
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			return nil, errors.New("not a PostgreSQL connection string (postgres://user:password@host:5432/database)") // err has the password in it
		}
		// With several hosts, and after a failover: only the one that takes writes.
		cfg.ConnConfig.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadWrite
		if cfg.ConnConfig.ConnectTimeout == 0 {
			cfg.ConnConfig.ConnectTimeout = 5 * time.Second
		}
		cfg.MaxConns = int32(conns)
		for k, v := range params {
			cfg.ConnConfig.RuntimeParams[k] = v
		}
		if cfg.ConnConfig.RuntimeParams["application_name"] == "" {
			cfg.ConnConfig.RuntimeParams["application_name"] = "smsc-gateway"
		}
		return pgxpool.NewWithConfig(ctx, cfg)
	}
	// The writes go by primary key. A plan made while the table was empty must
	// not scan it when it has millions of rows.
	if write, err = open(writers+1, map[string]string{"jit": "off", "plan_cache_mode": "force_generic_plan",
		"enable_seqscan": "off", "enable_hashjoin": "off", "enable_mergejoin": "off"}); err != nil {
		return nil, nil, err
	}
	if query, err = open(queryConns, map[string]string{"jit": "off"}); err != nil {
		write.Close()
		return nil, nil, err
	}
	return write, query, nil
}

// checkServer refuses a server the store cannot rely on.
func checkServer(ctx context.Context, db *pgxpool.Pool, logger *zap.Logger) error {
	var version int
	var encoding, commit, fsync string
	err := db.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, current_setting('server_encoding'),
		current_setting('synchronous_commit'), current_setting('fsync')`).Scan(&version, &encoding, &commit, &fsync)
	switch {
	case err != nil:
		return err
	case version < minPostgres:
		return fmt.Errorf("PostgreSQL %d is too old: %d or newer is needed", version/10000, minPostgres/10000)
	case encoding != "UTF8":
		return fmt.Errorf("the encoding of the database is %s: create it with ENCODING 'UTF8'", encoding)
	case commit == "off":
		return errors.New("synchronous_commit is off: a crash of the database would lose accepted messages and send others twice")
	}
	if fsync == "off" {
		logger.Warn("fsync is off in PostgreSQL: a crash of its server can destroy the database")
	}
	return nil
}

// migrate brings the schema to the version of this program.
func migrate(ctx context.Context, db *pgxpool.Pool, logger *zap.Logger) error {
	files, err := schemaFiles.ReadDir("schema")
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(lockSchema)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_version (version int NOT NULL)"); err != nil {
			return err
		}
		var have int
		if err := tx.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM schema_version").Scan(&have); err != nil {
			return err
		}
		if have > len(files) {
			return fmt.Errorf("the database has schema version %d and this program knows %d: it belongs to a newer version", have, len(files))
		}
		if have == len(files) {
			return nil
		}
		for _, f := range files[have:] {
			sql, err := schemaFiles.ReadFile("schema/" + f.Name())
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("schema %s: %w", f.Name(), err)
			}
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_version VALUES ($1)", len(files)); err != nil {
			return err
		}
		logger.Info("database schema", zap.Int("from", have), zap.Int("to", len(files)))
		return nil
	})
}

// severalInstances lets another instance start while one is running. Not yet:
// the sessions of clients and devices are not shared.
var severalInstances = false

// claim registers this instance and takes over the messages of those that are
// gone: one with the same name (an earlier start of this one, which cannot run
// any more or must not), and those whose claim has ended.
func (s *MessageStore) claim(ctx context.Context) error {
	waited := severalInstances
	where := "name = $1"
	if !severalInstances {
		where += " OR expires < now()"
	}
	for {
		other, left := "", 0.0
		err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(lockInstances)); err != nil {
				return err
			}
			if err := removeGone(ctx, tx, where, s.instance); err != nil {
				return err
			}
			err := tx.QueryRow(ctx, "SELECT name, extract(epoch FROM expires - now())::float8 FROM instances LIMIT 1").Scan(&other, &left)
			if severalInstances {
				other = ""
			} else if err == nil {
				return nil
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err := tx.QueryRow(ctx, "INSERT INTO instances (name, expires) VALUES ($1, now() + $2::float8 * interval '1 second') RETURNING id",
				s.instance, claimTime.Seconds()).Scan(&s.id); err != nil {
				return err
			}
			s.orphans, err = s.takeOver(ctx, tx)
			return err
		})
		if err != nil {
			return err
		}
		if other == "" {
			return nil
		}
		if waited {
			return fmt.Errorf("the gateway %q is running with this database; one gateway at a time can use it", other)
		}
		waited = true
		s.logger.Warn("another gateway has used the database until now: waiting for its claim to end",
			zap.String("instance", other), zap.Float64("seconds", left))
		select {
		case <-time.After(time.Duration(left*float64(time.Second)) + 500*time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// A statement that gives messages to an instance (Accept, take) runs behind
// guard in its transaction: it fails when the instance has been removed, and the
// removal waits for it. Otherwise one that was frozen could take messages after
// its takeover, and nobody would look after them. An advisory lock, as a
// lock on the row would write to the disk each time.
const guardedOwners = 0x534d53 // the first key of these locks

func guard(b *pgx.Batch, owner int32) {
	b.Queue("SELECT pg_advisory_xact_lock_shared($1, $2)", int32(guardedOwners), owner)
	// Division by zero ends the transaction.
	b.Queue("SELECT 1 / count(*) FROM instances WHERE id = $1", owner)
}

// claimLost reports whether guard has ended a transaction.
func claimLost(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "22012"
}

// removeGone removes instances. What they still have with the database is ended
// first.
func removeGone(ctx context.Context, tx pgx.Tx, where string, args ...any) error {
	rows, err := tx.Query(ctx, "SELECT id FROM instances WHERE "+where+" FOR UPDATE", args...)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 2 AND granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND classid = $1::int4::oid AND objid = $2::int4::oid`, int32(guardedOwners), id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", int32(guardedOwners), id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, "DELETE FROM instances WHERE id = ANY($1::int[])", notNil(ids))
	return err
}

// takeOver frees what instances that are gone had. What was not sent waits to be
// sent. What may have been sent, or still owes its client a receipt, is this
// one's now and is returned, for RecoverDeliveries.
func (s *MessageStore) takeOver(ctx context.Context, tx pgx.Tx) ([]*PendingSubmit, error) {
	const gone = " owner IS NOT NULL AND owner NOT IN (SELECT id FROM instances)"
	for _, sql := range []string{
		"UPDATE messages SET owner = NULL, waits = true, held = false, lane = '', queue = 0, due = now() WHERE state = 0 AND final IS NULL AND" + gone,
		"UPDATE to_clients SET owner = NULL WHERE" + gone,
		"UPDATE to_http SET owner = NULL WHERE" + gone,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return nil, err
		}
	}
	rows, err := tx.Query(ctx, "UPDATE messages SET owner = $1 WHERE (state = 1 OR final IS NOT NULL OR receipt_due) AND"+gone+" RETURNING "+submitColumns, s.id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanSubmit)
}

// extendClaims keeps the claim of this instance until ctx ends. When somebody
// else has taken it, lost is called once.
func (s *MessageStore) extendClaims(ctx context.Context) {
	tick := time.NewTicker(claimEvery)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
		at := time.Now()
		qctx, cancel := context.WithTimeout(ctx, claimEvery)
		tag, err := s.wdb.Exec(qctx, "UPDATE instances SET expires = now() + $2::float8 * interval '1 second' WHERE id = $1", s.id, claimTime.Seconds())
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			s.logger.Warn("cannot extend the claim on the messages", zap.Error(err))
		case tag.RowsAffected() == 0:
			s.loseClaim()
			return
		default:
			s.extended.Store(at.UnixNano())
		}
	}
}

func (s *MessageStore) loseClaim() {
	s.lostOnce.Do(func() {
		s.logger.Error("the claim on the messages is lost", zap.Error(ErrClaimLost))
		close(s.lost)
	})
}

// Lost is closed when another gateway has taken over the messages of this one
// (ErrClaimLost).
func (s *MessageStore) Lost() <-chan struct{} { return s.lost }

// release gives back what was not sent and ends the claim.
func (s *MessageStore) release(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		for _, sql := range []string{
			"UPDATE messages SET owner = NULL, waits = true, held = false, lane = '', queue = 0, due = now() WHERE owner = $1 AND state = 0 AND final IS NULL",
			"UPDATE to_clients SET owner = NULL WHERE owner = $1",
			"UPDATE to_http SET owner = NULL WHERE owner = $1",
		} {
			if _, err := tx.Exec(ctx, sql, s.id); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "DELETE FROM instances WHERE id = $1", s.id)
		return err
	})
}

// dataError reports whether a statement failed because of what was in it, so
// that the same statement fails again. Everything else (no connection, a server
// that stops or is full, a deadlock) is over some time.
func dataError(err error) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return false
	}
	return strings.HasPrefix(pe.Code, "22") || strings.HasPrefix(pe.Code, "23") || strings.HasPrefix(pe.Code, "54")
}

// ---- partitions ----

// Partitions are named {table}_{from}_{to}, in Unix seconds. They are made
// ahead of time, and attached and detached without a lock that stops writes.

const partitionsAhead = 3 * 24 * time.Hour

type partition struct {
	name     string
	from, to int64
}

func partitions(ctx context.Context, db *pgxpool.Pool, table string) (attached, loose []partition, err error) {
	rows, err := db.Query(ctx, `SELECT c.relname, i.inhrelid IS NOT NULL AND NOT i.inhdetachpending FROM pg_class c LEFT JOIN pg_inherits i ON i.inhrelid = c.oid
		WHERE c.relkind = 'r' AND c.relnamespace = (SELECT relnamespace FROM pg_class WHERE oid = $1::regclass) AND starts_with(c.relname, $1 || '_')`, table)
	if err != nil {
		return nil, nil, err
	}
	var name string
	var in bool
	_, err = pgx.ForEachRow(rows, []any{&name, &in}, func() error {
		from, to, ok := strings.Cut(strings.TrimPrefix(name, table+"_"), "_")
		p := partition{name: name}
		var e1, e2 error
		p.from, e1 = strconv.ParseInt(from, 10, 64)
		p.to, e2 = strconv.ParseInt(to, 10, 64)
		if !ok || e1 != nil || e2 != nil {
			return nil
		}
		if in {
			attached = append(attached, p)
		} else {
			loose = append(loose, p)
		}
		return nil
	})
	slices.SortFunc(attached, func(a, b partition) int { return int(a.from - b.from) })
	return attached, loose, err
}

const day = 24 * time.Hour

// keepPartitions makes the partitions of a table for the next days, each step
// long, and drops those in which everything is older than keep (0: none).
func (s *MessageStore) keepPartitions(ctx context.Context, table string, keep, step time.Duration) error {
	db, logger := s.db, s.logger
	// One instance at a time. Not in a transaction: detaching has its own.
	lock, err := db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer lock.Release()
	if _, err := lock.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(lockPartitions)); err != nil {
		return err
	}
	defer func() {
		if _, err := lock.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", int64(lockPartitions)); err != nil {
			_ = lock.Conn().Close(context.WithoutCancel(ctx)) // that lets go of it too
		}
	}()
	attached, loose, err := partitions(ctx, db, table)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, p := range loose { // the rest of a step that was interrupted
		if _, err := db.Exec(ctx, "ALTER TABLE "+table+" DETACH PARTITION "+p.name+" FINALIZE"); err != nil {
			logger.Debug("partition", zap.Error(err))
		}
		if _, err := db.Exec(ctx, "DROP TABLE "+p.name); err != nil {
			return err
		}
	}
	for _, p := range attached {
		if keep == 0 || p.to > now.Add(-keep).Unix() {
			continue
		}
		if _, err := db.Exec(ctx, "ALTER TABLE "+table+" DETACH PARTITION "+p.name+" CONCURRENTLY"); err != nil {
			return err
		}
		if _, err := db.Exec(ctx, "DROP TABLE "+p.name); err != nil {
			return err
		}
		logger.Info("old entries removed", zap.String("table", table), zap.Time("until", time.Unix(p.to, 0).UTC()))
	}
	secs := int64(step.Seconds())
	from := now.Add(-time.Hour).Unix() / secs * secs // the clocks of two servers can differ
	if n := len(attached); n > 0 {
		from = max(from, attached[n-1].to)
	}
	for ; from < now.Add(partitionsAhead).Unix(); from = (from/secs + 1) * secs {
		to := (from/secs + 1) * secs
		name := fmt.Sprintf("%s_%d_%d", table, from, to)
		column := map[string]string{"message_log": "ended_at", "cdrs": "at"}[table]
		bound := func(t int64) string { return "'" + time.Unix(t, 0).UTC().Format(time.RFC3339) + "'" }
		// The check saves a scan under a lock when it is attached.
		if _, err := db.Exec(ctx, fmt.Sprintf(`BEGIN; CREATE TABLE %[1]s (LIKE %[2]s INCLUDING ALL, CHECK (%[3]s >= %[4]s AND %[3]s < %[5]s));
			ALTER TABLE %[2]s ATTACH PARTITION %[1]s FOR VALUES FROM (%[4]s) TO (%[5]s); COMMIT`, name, table, column, bound(from), bound(to)), pgx.QueryExecModeSimpleProtocol); err != nil {
			return fmt.Errorf("partition %s: %w", name, err)
		}
	}
	return nil
}
