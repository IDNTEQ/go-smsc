package gateway

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// PROTOTYPE, step 1 of docs/design/several-instances.md: the path of a message
// in PostgreSQL instead of Pebble, to measure the two against each other. Not
// for use: there is no takeover, no recovery after a restart, and accounts,
// pools, held receipts, REST statuses and callbacks stay in Pebble.
//
//	GW_BENCH_PG           connection string; empty: everything in Pebble as before
//	GW_BENCH_PG_RESET=1   drop the tables first
//	GW_BENCH_PG_WRITERS   batches on the way at once, for each of accept, sent and results (default 4)
//	GW_BENCH_PG_BATCH     messages in a batch at most (default 500)
//	GW_BENCH_PG_LINGER    how long a batch waits for more messages (default 2ms)

const pgSchema = `
CREATE TABLE IF NOT EXISTS messages (
	id       uuid PRIMARY KEY,
	owner    int NOT NULL,
	state    smallint NOT NULL,           -- 0 waiting, 1 sent, 2 answered
	grp      smallint NOT NULL,           -- 0 to 255, by number
	due      timestamptz NOT NULL,
	account  text NOT NULL,
	msisdn   text NOT NULL,
	source   text NOT NULL,
	body     bytea NOT NULL,
	pool     text,
	smsc_id  text,
	parked   text,                        -- waits for room at this next hop, '' for its next attempt
	progress text                         -- attempts, deadline and so on of a parked message
) WITH (fillfactor = 70, autovacuum_vacuum_scale_factor = 0.02, autovacuum_vacuum_cost_delay = 0);
CREATE INDEX IF NOT EXISTS messages_smsc ON messages (smsc_id, pool) WHERE smsc_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS messages_parked ON messages (owner, parked, due) WHERE parked IS NOT NULL;
CREATE TABLE IF NOT EXISTS message_events (
	id      uuid NOT NULL,
	at      timestamptz NOT NULL,
	event   smallint NOT NULL,            -- 0 accepted, 1 forwarded, 2 ended, 3 rejected
	account text, msisdn text, source text,
	route   text, pool text, smsc_id text, status text, reason text
) PARTITION BY RANGE (at);
CREATE INDEX IF NOT EXISTS message_events_id ON message_events (id);
CREATE INDEX IF NOT EXISTS message_events_msisdn ON message_events (msisdn, at) WHERE msisdn IS NOT NULL;`

var pgID = base32.HexEncoding.WithPadding(base32.NoPadding)

// newPGID returns a UUIDv7 as 26 letters and digits.
func newPGID() string {
	var u [16]byte
	_, _ = rand.Read(u[6:])
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(time.Now().UnixMilli()))
	copy(u[:6], ms[2:])
	u[6], u[8] = u[6]&0x0f|0x70, u[8]&0x3f|0x80
	return pgID.EncodeToString(u[:])
}

func pgUUID(id string) (u [16]byte) {
	_, _ = pgID.Decode(u[:], []byte(id))
	return u
}

type pgEvent struct {
	id                                                           [16]byte
	at                                                           time.Time
	event                                                        int16
	account, msisdn, source, route, pool, smscID, status, reason *string
}

func opt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// pgOp is one change of a message. Which fields count depends on the batcher.
type pgOp struct {
	id     [16]byte
	msg    *PendingSubmit // accept, park
	pool   string         // answered
	smscID string
	end    bool // remove the message
	event  *pgEvent
	done   chan bool // nil: nobody waits. true: stored (and, for sent, ours to send)
}

// pgBatcher collects changes and writes them in batches, several at a time.
type pgBatcher struct {
	name  string
	in    []chan *pgOp // one per writer
	next  atomic.Uint32
	write func([]*pgOp) (stored func(*pgOp) bool, err error)
	n, b  atomic.Int64 // changes, batches
}

// put hands over a change. Changes with the same key are written in their order.
func (b *pgBatcher) put(op *pgOp, sticky bool) {
	i := uint32(0)
	if sticky {
		i = uint32(op.id[15])
	} else {
		i = b.next.Add(1)
	}
	b.in[i%uint32(len(b.in))] <- op
}

type pgStore struct {
	pool                    *pgxpool.Pool
	owner                   int32
	logger                  *zap.Logger
	accepts, sents, results *pgBatcher
	batch                   int
	linger                  time.Duration
	wg                      sync.WaitGroup
}

func openPGStore(logger *zap.Logger) (*pgStore, error) {
	dsn := os.Getenv("GW_BENCH_PG")
	if dsn == "" {
		return nil, nil
	}
	num := func(key string, def int) int {
		if n, err := strconv.Atoi(os.Getenv(key)); err == nil {
			return n
		}
		return def
	}
	writers := num("GW_BENCH_PG_WRITERS", 4)
	s := &pgStore{logger: logger, batch: num("GW_BENCH_PG_BATCH", 500), linger: 2 * time.Millisecond}
	if d, err := time.ParseDuration(os.Getenv("GW_BENCH_PG_LINGER")); err == nil {
		s.linger = d
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = int32(3*writers + 4)
	ctx := context.Background()
	if s.pool, err = pgxpool.NewWithConfig(ctx, cfg); err != nil {
		return nil, err
	}
	if os.Getenv("GW_BENCH_PG_RESET") == "1" {
		if _, err := s.pool.Exec(ctx, "DROP TABLE IF EXISTS messages, message_events; DROP SEQUENCE IF EXISTS owners"); err != nil {
			return nil, err
		}
	}
	if _, err := s.pool.Exec(ctx, pgSchema+"; CREATE SEQUENCE IF NOT EXISTS owners"); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	for i := range 2 {
		from := today.AddDate(0, 0, i)
		if _, err := s.pool.Exec(ctx, fmt.Sprintf("CREATE TABLE IF NOT EXISTS message_events_%s PARTITION OF message_events FOR VALUES FROM ('%s') TO ('%s')",
			from.Format("20060102"), from.Format(time.RFC3339), from.AddDate(0, 0, 1).Format(time.RFC3339))); err != nil {
			return nil, fmt.Errorf("partition: %w", err)
		}
	}
	if err := s.pool.QueryRow(ctx, "SELECT nextval('owners')::int").Scan(&s.owner); err != nil {
		return nil, err
	}
	s.accepts = s.batcher("accept", writers, s.writeAccepts)
	s.sents = s.batcher("sent", writers, s.writeSents)
	s.results = s.batcher("result", writers, s.writeResults)
	logger.Warn("PROTOTYPE: messages are in PostgreSQL", zap.Int32("owner", s.owner), zap.Int("writers", writers))
	return s, nil
}

func (s *pgStore) batcher(name string, writers int, write func([]*pgOp) (func(*pgOp) bool, error)) *pgBatcher {
	b := &pgBatcher{name: name, write: write}
	for range writers {
		in := make(chan *pgOp, 2*s.batch)
		b.in = append(b.in, in)
		s.wg.Add(1)
		go s.run(b, in)
	}
	return b
}

func (s *pgStore) run(b *pgBatcher, in chan *pgOp) {
	defer s.wg.Done()
	for first := range in {
		ops := append(make([]*pgOp, 0, s.batch), first)
		timer := time.NewTimer(s.linger)
	collect:
		for len(ops) < s.batch {
			select {
			case op, ok := <-in:
				if !ok {
					break collect
				}
				ops = append(ops, op)
			case <-timer.C:
				break collect
			}
		}
		timer.Stop()
		b.n.Add(int64(len(ops)))
		b.b.Add(1)
		stored, err := b.write(ops)
		if err != nil {
			s.logger.Error("PostgreSQL: batch not stored", zap.String("batch", b.name), zap.Int("changes", len(ops)), zap.Error(err))
		}
		for _, op := range ops {
			if op.done != nil {
				op.done <- err == nil && stored(op)
			}
		}
	}
}

func always(*pgOp) bool { return true }

const pgInsertEvents = `INSERT INTO message_events (id, at, event, account, msisdn, source, route, pool, smsc_id, status, reason)
	SELECT * FROM unnest($1::uuid[], $2::timestamptz[], $3::smallint[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::text[])`

func queueEvents(b *pgx.Batch, ops []*pgOp) {
	var ids [][16]byte
	var at []time.Time
	var ev []int16
	var c [8][]*string
	for _, op := range ops {
		e := op.event
		if e == nil {
			continue
		}
		ids, at, ev = append(ids, e.id), append(at, e.at), append(ev, e.event)
		for i, v := range [8]*string{e.account, e.msisdn, e.source, e.route, e.pool, e.smscID, e.status, e.reason} {
			c[i] = append(c[i], v)
		}
	}
	if len(ids) > 0 {
		b.Queue(pgInsertEvents, ids, at, ev, c[0], c[1], c[2], c[3], c[4], c[5], c[6], c[7])
	}
}

// send runs the statements in one round trip and one transaction.
func (s *pgStore) send(b *pgx.Batch) error {
	if b.Len() == 0 {
		return nil
	}
	return s.pool.SendBatch(context.Background(), b).Close()
}

func (s *pgStore) writeAccepts(ops []*pgOp) (func(*pgOp) bool, error) {
	n := len(ops)
	ids, grp, due := make([][16]byte, n), make([]int16, n), make([]time.Time, n)
	account, msisdn, source, body := make([]string, n), make([]string, n), make([]string, n), make([][]byte, n)
	for i, op := range ops {
		p := op.msg
		ids[i], grp[i], due[i] = op.id, int16(fnv8(waitKeyDigits(p.MSISDN))), p.EnqueuedAt
		account[i], msisdn[i], source[i], body[i] = p.ConnID, p.MSISDN, p.SourceAddr, p.RawBody
	}
	b := &pgx.Batch{}
	b.Queue(`INSERT INTO messages (id, owner, state, grp, due, account, msisdn, source, body)
		SELECT u.id, $1, 0, u.grp, u.due, u.account, u.msisdn, u.source, u.body
		FROM unnest($2::uuid[], $3::smallint[], $4::timestamptz[], $5::text[], $6::text[], $7::text[], $8::bytea[]) AS u(id, grp, due, account, msisdn, source, body)`,
		s.owner, ids, grp, due, account, msisdn, source, body)
	queueEvents(b, ops)
	return always, s.send(b)
}

func fnv8(s string) uint8 {
	h := uint32(2166136261)
	for i := range len(s) {
		h = (h ^ uint32(s[i])) * 16777619
	}
	return uint8(h ^ h>>8 ^ h>>16 ^ h>>24)
}

// writeSents marks messages as sent. Only what was still ours may go out.
func (s *pgStore) writeSents(ops []*pgOp) (func(*pgOp) bool, error) {
	ids := make([][16]byte, len(ops))
	for i, op := range ops {
		ids[i] = op.id
	}
	rows, err := s.pool.Query(context.Background(),
		`UPDATE messages SET state = 1 WHERE id = ANY($1::uuid[]) AND owner = $2 AND state = 0 RETURNING id`, ids, s.owner)
	if err != nil {
		return nil, err
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
	if err != nil {
		return nil, err
	}
	ours := make(map[[16]byte]bool, len(got))
	for _, id := range got {
		ours[id] = true
	}
	return func(op *pgOp) bool { return ours[op.id] }, nil
}

// writeResults stores answers, ends of messages and messages that wait. The
// answer of a message that ends in the same batch needs no update.
func (s *pgStore) writeResults(ops []*pgOp) (func(*pgOp) bool, error) {
	ended := map[[16]byte]bool{}
	var ends [][16]byte
	for _, op := range ops {
		if op.end && !ended[op.id] {
			ended[op.id] = true
			ends = append(ends, op.id)
		}
	}
	var ids, parked [][16]byte
	var pools, smsc, lanes, progress []string
	var due []time.Time
	for _, op := range ops {
		switch {
		case op.end || ended[op.id]:
		case op.smscID != "":
			ids, pools, smsc = append(ids, op.id), append(pools, op.pool), append(smsc, op.smscID)
		case op.msg != nil:
			p := *op.msg
			p.RawBody = nil
			data, err := json.Marshal(&p)
			if err != nil {
				return nil, err
			}
			at := p.EnqueuedAt
			if !p.NextAttempt.IsZero() {
				at = p.NextAttempt
			}
			parked, lanes, progress, due = append(parked, op.id), append(lanes, p.Lane), append(progress, string(data)), append(due, at)
		}
	}
	b := &pgx.Batch{}
	if len(ids) > 0 {
		b.Queue(`UPDATE messages m SET state = 2, pool = u.pool, smsc_id = u.smsc_id
			FROM unnest($1::uuid[], $2::text[], $3::text[]) AS u(id, pool, smsc_id) WHERE m.id = u.id AND m.owner = $4`, ids, pools, smsc, s.owner)
	}
	if len(parked) > 0 {
		b.Queue(`UPDATE messages m SET state = 0, parked = u.lane, progress = u.progress, due = u.due
			FROM unnest($1::uuid[], $2::text[], $3::text[], $4::timestamptz[]) AS u(id, lane, progress, due) WHERE m.id = u.id AND m.owner = $5`,
			parked, lanes, progress, due, s.owner)
	}
	if len(ends) > 0 {
		b.Queue(`DELETE FROM messages WHERE id = ANY($1::uuid[]) AND owner = $2`, ends, s.owner)
	}
	queueEvents(b, ops)
	return always, s.send(b)
}

// accept stores a new message. The function it returns waits for that.
func (s *pgStore) accept(p *PendingSubmit) func() error {
	op := &pgOp{id: pgUUID(p.GwMsgID), msg: p, done: make(chan bool, 1)}
	op.event = &pgEvent{id: op.id, at: p.EnqueuedAt, event: 0, account: &p.ConnID, msisdn: &p.MSISDN, source: &p.SourceAddr}
	s.accepts.put(op, false)
	return func() error {
		if !<-op.done {
			return errors.New("the message could not be stored")
		}
		return nil
	}
}

// markSent stores that a message is about to be sent, and reports whether it
// may be: it must still be ours and waiting.
func (s *pgStore) markSent(id string) bool {
	op := &pgOp{id: pgUUID(id), done: make(chan bool, 1)}
	s.sents.put(op, false)
	return <-op.done
}

// answered stores that the next hop accepted a message. The function it
// returns waits for that.
func (s *pgStore) answered(id, smscID string, p *PendingSubmit) func() {
	op := &pgOp{id: pgUUID(id), smscID: smscID, pool: p.Pool, done: make(chan bool, 1)}
	op.event = &pgEvent{id: op.id, at: time.Now(), event: 1, route: opt(p.Route), pool: opt(p.Pool), smscID: &smscID}
	s.results.put(op, true)
	return func() { <-op.done }
}

// log stores how a message ended; end removes the message itself.
func (s *pgStore) log(id string, e *MessageLogEntry) {
	ev := &pgEvent{id: pgUUID(id), at: time.Now(), event: 2, status: opt(e.DLRStatus), reason: opt(e.Reason)}
	s.results.put(&pgOp{id: ev.id, event: ev}, true)
}

func (s *pgStore) rejected(e *MessageLogEntry) {
	ev := &pgEvent{id: pgUUID(newPGID()), at: time.Now(), event: 3, account: &e.ConnID, msisdn: &e.DestAddr, source: &e.SourceAddr, reason: opt(e.Reason)}
	s.results.put(&pgOp{id: ev.id, event: ev}, true)
}

// find returns the message with an id of the next SMSC.
func (s *pgStore) find(smscID string) (*SubmitRecord, error) {
	var id [16]byte
	r := &SubmitRecord{SmscMsgID: smscID}
	err := s.pool.QueryRow(context.Background(), `SELECT id, account, msisdn FROM messages WHERE smsc_id = $1`, smscID).Scan(&id, &r.NorthConnID, &r.MSISDN)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	r.GwMsgID = pgID.EncodeToString(id[:])
	return r, err
}

func (s *pgStore) end(id string) { s.results.put(&pgOp{id: pgUUID(id), end: true}, true) }

// park stores that a message waits, for room at its next hop or its next attempt.
func (s *pgStore) park(p *PendingSubmit) error {
	op := &pgOp{id: pgUUID(p.GwMsgID), msg: p, done: make(chan bool, 1)}
	s.results.put(op, true)
	if !<-op.done {
		return errors.New("the message could not be put back")
	}
	return nil
}

// take returns waiting messages that are due.
func (s *pgStore) take(lane string, limit int) ([]*PendingSubmit, error) {
	if limit <= 0 {
		limit = 10000
	}
	rows, err := s.pool.Query(context.Background(), `UPDATE messages SET parked = NULL WHERE id IN
		(SELECT id FROM messages WHERE owner = $1 AND parked = $2 AND due <= now() ORDER BY due LIMIT $3 FOR UPDATE SKIP LOCKED)
		RETURNING progress, body`, s.owner, lane, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*PendingSubmit, error) {
		var progress string
		var body []byte
		if err := row.Scan(&progress, &body); err != nil {
			return nil, err
		}
		p := &PendingSubmit{}
		err := json.Unmarshal([]byte(progress), p)
		p.RawBody = body
		return p, err
	})
}

func (s *pgStore) close() {
	for _, b := range []*pgBatcher{s.accepts, s.sents, s.results} {
		for _, in := range b.in {
			close(in)
		}
	}
	s.wg.Wait()
	for _, b := range []*pgBatcher{s.accepts, s.sents, s.results} {
		if n := b.b.Load(); n > 0 {
			s.logger.Info("PostgreSQL batches", zap.String("batch", b.name), zap.Int64("batches", n), zap.Int64("mean_size", b.n.Load()/n))
		}
	}
	s.pool.Close()
}
