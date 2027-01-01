package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// MessageStore keeps everything that has to survive a restart in PostgreSQL:
// the accepted messages and what becomes of them, receipts and callbacks that
// wait, the message log, the CDRs, the audit log and the settings. The tables
// are in schema/. A change of a message goes through the writer
// (store_writer.go); a message is accepted when its transaction is committed.
type MessageStore struct {
	db       *pgxpool.Pool // queries, settings
	wdb      *pgxpool.Pool // the writer and the claim
	w        *writer
	logger   *zap.Logger
	instance string // name
	id       int32  // owner of this gateway's messages, new at every start

	lost     chan struct{} // closed: another gateway has the messages
	lostOnce sync.Once
	closing  func() // ends what waits for the database
	closed   <-chan struct{}
	cancel   context.CancelFunc
	claims   sync.WaitGroup
	close    func() error

	// What waits, counted as it changes.
	retryCount   atomic.Int64             // receipts and MO
	submitQueued [queueCount]atomic.Int64 // messages, by PendingSubmit.queue
	laneMu       sync.Mutex
	laneCount    map[string]int // messages waiting for room, by next hop
	accounts     accountQueues  // queue_accounts.go

	// Messages whose end is on its way to the database, by gateway id and by
	// SMSC id. A second receipt must not find them there.
	ending *ShardMap[struct{}]

	cdrs atomic.Pointer[CDRLog]

	keepMu sync.Mutex // keepPartitions

	sizes struct {
		messages, log atomic.Int64
	}
}

// ErrNotFound: there is no value with that key.
var ErrNotFound = errors.New("not found")

// queryTimeout bounds one query outside the writer.
const queryTimeout = 15 * time.Second

// SubmitRecord is a message the next hop accepted, for its receipt.
type SubmitRecord struct {
	GwMsgID     string
	SmscMsgID   string
	NorthConnID string
	MSISDN      string
	SourceAddr  string
	CallbackURL string
	Reference   string
}

// PendingSubmit is an accepted message on its way south.
type PendingSubmit struct {
	GwMsgID    string
	ConnID     string
	MSISDN     string
	SourceAddr string
	RawBody    []byte // full submit_sm body, forwarded byte for byte
	RetryCount int
	EnqueuedAt time.Time // when it was accepted, or when its next attempt is due
	// Set for a message held by a delivery policy (delivery.go).
	NextAttempt time.Time
	Deadline    time.Time
	// LastError is the last negative response, for the receipt at the end.
	LastError *smpp.StatusError
	// Reason is why the last attempt failed, for the message log.
	Reason string
	// Route and Pool: the MT route prefix and the pool of the last attempt.
	Route string
	Pool  string
	// AwaitHandset: the last attempt found the handset unavailable
	// (delivery_failure_reason 0); the message waits for it to come back.
	AwaitHandset bool
	// Lane is the next hop the message waits for room at (lanes.go); empty in
	// the general queue.
	Lane string
	// ThrottledSince: the SMSC has refused the message as one too many since
	// then (waitThrottled).
	ThrottledSince time.Time
	// Of a message from the REST API.
	CallbackURL string
	Reference   string
	KeyID       string

	Sent      bool   // the SMSC may have the message
	SmscMsgID string // the next hop accepted it
	// ReceiptDue: it was delivered, and the receipt that its pool sends right
	// behind the answer, only once, has not come yet (lost_receipts.go).
	ReceiptDue bool
	// DeliveredAt is when the pool with response_after_delivery answered that
	// the message was delivered.
	DeliveredAt time.Time
	Final       *finalReceipt // it was given up
	// Tried are the pools that said, in the current attempt, that they do not
	// serve the destination (notServedError).
	Tried map[string]bool
	// inLane: a lane's worker sends the message (lanes.go).
	inLane bool
	// kept: the device gateway has it and stores when it is sent (keepMT).
	kept bool
}

// progress is the part of a waiting message that only the gateway reads.
type progress struct {
	RetryCount     int               `json:"retry_count,omitempty"`
	EnqueuedAt     time.Time         `json:"enqueued_at"`
	NextAttempt    time.Time         `json:"next_attempt,omitzero"`
	Deadline       time.Time         `json:"deadline,omitzero"`
	LastError      *smpp.StatusError `json:"last_error,omitempty"`
	Route          string            `json:"route,omitempty"`
	Pool           string            `json:"pool,omitempty"`
	AwaitHandset   bool              `json:"await_handset,omitempty"`
	ThrottledSince time.Time         `json:"throttled_since,omitzero"`
}

func (p *PendingSubmit) progress() (string, error) {
	data, err := json.Marshal(&progress{p.RetryCount, p.EnqueuedAt, p.NextAttempt, p.Deadline, p.LastError, p.Route, p.Pool, p.AwaitHandset, p.ThrottledSince})
	return string(data), err
}

// PendingDeliver represents a DLR/MO that couldn't be delivered to an engine
// (e.g. disconnected) and is queued for retry.
type PendingDeliver struct {
	TargetConnID string
	MSISDN       string
	PDUBody      []byte
	ESMClass     byte
	SourceAddr   string
	DestAddr     string
	EnqueuedAt   time.Time
}

func (d *PendingDeliver) isMO() bool { return !smpp.IsDLR(d.ESMClass) }

// NewMessageStore opens the store in the PostgreSQL database that url names,
// and brings its schema up to date. instance is the name of this gateway: one
// that starts with the same name again takes over its messages at once,
// another one when their claim has ended.
func NewMessageStore(ctx context.Context, url, instance string, logger *zap.Logger) (*MessageStore, error) {
	wdb, db, err := dbPools(ctx, url, writers)
	if err != nil {
		return nil, err
	}
	bg, cancel := context.WithCancel(context.Background())
	s := &MessageStore{db: db, wdb: wdb, logger: logger, instance: instance, lost: make(chan struct{}), cancel: cancel,
		laneCount: map[string]int{}, ending: NewShardMap[struct{}]()}
	s.accounts.init()
	s.close = sync.OnceValue(s.end)
	if err := s.open(ctx); err != nil {
		cancel()
		db.Close()
		wdb.Close()
		return nil, fmt.Errorf("PostgreSQL: %w", err)
	}
	closing, closeNow := context.WithCancel(context.Background())
	s.closing, s.closed = closeNow, closing.Done()
	s.w = newWriter(wdb, s.id, logger)
	s.w.cdrs = func() bool { return s.cdrs.Load().enabled() }
	s.w.claimLost = s.loseClaim
	s.w.back = func() { // the idle connections are those from before
		db.Reset()
		wdb.Reset()
	}
	s.claims.Add(1)
	go func() {
		defer s.claims.Done()
		s.extendClaims(bg)
	}()
	return s, nil
}

func (s *MessageStore) open(ctx context.Context) error {
	if err := checkServer(ctx, s.db, s.logger); err != nil {
		return err
	}
	if err := migrate(ctx, s.db, s.logger); err != nil {
		return err
	}
	if err := s.keepPartitions(ctx, "message_log", 0, day/4); err != nil {
		return err
	}
	if err := s.keepPartitions(ctx, "cdrs", 0, day); err != nil {
		return err
	}
	if err := s.claim(ctx); err != nil {
		return err
	}
	return s.count(ctx)
}

// count counts what waits when the store opens.
func (s *MessageStore) count(ctx context.Context) error {
	rows, err := s.db.Query(ctx, "SELECT account, lane, queue, count(*) FROM messages WHERE waits GROUP BY 1, 2, 3")
	if err != nil {
		return err
	}
	var account, lane string
	var queue, n int
	if _, err := pgx.ForEachRow(rows, []any{&account, &lane, &queue, &n}, func() error {
		s.countWaiting(account, lane, queue, n)
		return nil
	}); err != nil {
		return err
	}
	if rows, err = s.db.Query(ctx, "SELECT account, mo, count(*) FROM to_clients GROUP BY 1, 2"); err != nil {
		return err
	}
	var mo bool
	if _, err := pgx.ForEachRow(rows, []any{&account, &mo, &n}, func() error {
		s.retryCount.Add(int64(n))
		s.accounts.addDelivers(account, mo, n)
		return nil
	}); err != nil {
		return err
	}
	return s.ScanPrefix(pausedPrefix, func(key string, _ []byte) error {
		s.accounts.pause[strings.TrimPrefix(key, pausedPrefix)] = true
		return nil
	})
}

func (s *MessageStore) query() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), queryTimeout)
}

// Down returns since when the database has not taken writes, and why; zero if
// it does.
func (s *MessageStore) Down() (time.Time, error) { return s.w.state() }

// ---- the way of a message ----

func uuidOf(id string) msgUUID {
	u, ok := parseMsgID(id)
	if !ok {
		panic("not a message id: " + id)
	}
	return u
}

// Accept stores a new message. done gets the result when it is committed; it
// must not wait for anything. After an error the message is not stored.
func (s *MessageStore) Accept(p *PendingSubmit, done func(error)) {
	s.w.put(&change{kind: changeAccept, id: uuidOf(p.GwMsgID), p: p, done: done})
}

// MarkSent stores that a message is about to be sent. Only when it returns nil
// may the message be sent: with errNotOurs another instance has it. While the
// database is away it waits.
func (s *MessageStore) MarkSent(p *PendingSubmit) error {
	return s.w.write(&change{kind: changeSent, id: uuidOf(p.GwMsgID), again: p.Sent})
}

// Unsent stores that a message of MarkSent was not sent after all and is sent
// some other way.
func (s *MessageStore) Unsent(p *PendingSubmit) error {
	return s.w.write(&change{kind: changeUnsent, id: uuidOf(p.GwMsgID)})
}

// Answered stores that the next hop accepted a message (SmscMsgID, Route, Pool,
// ReceiptDue). stored is called when that is done; nobody has to wait for it.
func (s *MessageStore) Answered(p *PendingSubmit, stored func()) {
	s.w.put(&change{kind: changeAnswered, id: uuidOf(p.GwMsgID), p: p, at: cmp.Or(p.DeliveredAt, time.Now()), lazy: true,
		cost: s.cdrs.Load().costOf(p.ConnID, CDRSubmit), done: func(err error) {
			if err != nil && !errors.Is(err, errStoreClosed) {
				s.logger.Error("the answer to a message is not stored", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
			}
			stored()
		}})
}

// NoReceipt ends the wait for the receipt of a message with ReceiptDue.
func (s *MessageStore) NoReceipt(gwMsgID string) {
	s.w.put(&change{kind: changeNoReceipt, id: uuidOf(gwMsgID), lazy: true})
}

// SetFinal stores the result of a message before its client hears of it, so
// that it hears the same after a crash.
func (s *MessageStore) SetFinal(p *PendingSubmit) error {
	return s.w.write(&change{kind: changeFinal, id: uuidOf(p.GwMsgID), p: p})
}

// result is how a message ended.
type result struct {
	id, account string
	smscID      string
	stat        string          // of the receipt
	reason      *string         // nil: that of the last attempt stays
	http        *queuedCallback // the callback that reports it
}

// logStatus is the status in the message log for that of a receipt.
func logStatus(stat string) string {
	if stat == "DELIVRD" {
		return "delivered"
	}
	return "failed"
}

// End moves a message to the log, with its result. stored (may be nil) is
// called when that is done.
func (s *MessageStore) End(r result, stored func(error)) {
	e := &ended{smscID: r.smscID, status: logStatus(r.stat), dlr: r.stat, reason: r.reason, http: r.http}
	if e.status == "delivered" {
		e.deliveredCost = s.cdrs.Load().costOf(r.account, CDRDelivery)
	}
	keys := []string{r.id}
	if r.smscID != "" {
		keys = append(keys, "smsc:"+r.smscID)
	}
	for _, k := range keys {
		s.ending.Set(k, struct{}{})
	}
	s.w.put(&change{kind: changeEnd, id: uuidOf(r.id), at: time.Now(), end: e, lazy: stored == nil, done: func(err error) {
		for _, k := range keys {
			s.ending.Delete(k)
		}
		if stored != nil {
			stored(err)
		} else if err != nil && !errors.Is(err, errStoreClosed) {
			s.logger.Error("the end of a message is not stored", zap.String("gw_msg_id", r.id), zap.Error(err))
		}
	}})
}

// FindSubmit returns the message that the next hop gave an id, nil for none.
func (s *MessageStore) FindSubmit(smscID string) (*SubmitRecord, error) {
	if _, ok := s.ending.Get("smsc:" + smscID); ok { // before the query: the end can be stored meanwhile
		return nil, nil
	}
	ctx, cancel := s.query()
	defer cancel()
	r := &SubmitRecord{SmscMsgID: smscID}
	var id msgUUID
	// MATERIALIZED, or PostgreSQL may walk through all messages in the order of their ids.
	err := s.db.QueryRow(ctx, `WITH m AS MATERIALIZED (SELECT id, account, msisdn, source, callback_url, reference FROM messages WHERE smsc_id = $1 AND smsc_id <> '')
		SELECT * FROM m ORDER BY id DESC LIMIT 1`, pgText(smscID)).
		Scan(&id, &r.NorthConnID, &r.MSISDN, &r.SourceAddr, &r.CallbackURL, &r.Reference)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	r.GwMsgID = idString(id)
	return r, err
}

const submitColumns = "id, account, msisdn, source, route, pool, smsc_id, reason, callback_url, reference, key_id, body, state, receipt_due, held, due, answered_at, progress, final, lane"

func scanSubmit(row pgx.CollectableRow) (*PendingSubmit, error) {
	p := &PendingSubmit{}
	var id msgUUID
	var state int
	var held bool
	var due, answered *time.Time
	var prog, final []byte
	if err := row.Scan(&id, &p.ConnID, &p.MSISDN, &p.SourceAddr, &p.Route, &p.Pool, &p.SmscMsgID, &p.Reason, &p.CallbackURL, &p.Reference, &p.KeyID,
		&p.RawBody, &state, &p.ReceiptDue, &held, &due, &answered, &prog, &final, &p.Lane); err != nil {
		return nil, err
	}
	p.GwMsgID, p.EnqueuedAt, p.Sent = idString(id), idTime(id), state > 0
	if strings.ContainsRune(p.SourceAddr+p.MSISDN, '\uFFFD') && len(p.RawBody) > 0 {
		p.SourceAddr, p.MSISDN = ParseSubmitSMAddresses(p.RawBody) // another character set
	}
	if prog != nil {
		var g progress
		if err := json.Unmarshal(prog, &g); err != nil {
			return nil, fmt.Errorf("message %s: %w", p.GwMsgID, err)
		}
		p.RetryCount, p.EnqueuedAt, p.NextAttempt, p.Deadline, p.LastError = g.RetryCount, g.EnqueuedAt, g.NextAttempt, g.Deadline, g.LastError
		p.AwaitHandset, p.ThrottledSince = g.AwaitHandset, g.ThrottledSince
		p.Route, p.Pool = cmp.Or(p.Route, g.Route), cmp.Or(p.Pool, g.Pool)
	}
	if held && due != nil {
		p.NextAttempt = *due // an alert moves it
	}
	if answered != nil {
		p.DeliveredAt = *answered
	}
	if final != nil {
		p.Final = &finalReceipt{}
		if err := json.Unmarshal(final, p.Final); err != nil {
			return nil, fmt.Errorf("message %s: %w", p.GwMsgID, err)
		}
	}
	return p, nil
}

// ActiveDeliveries returns the messages that an earlier start left without a
// result although they may have been sent, or whose client has not got its
// receipt. Call it before the first delivery.
func (s *MessageStore) ActiveDeliveries() ([]*PendingSubmit, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*queryTimeout)
	defer cancel()
	rows, err := s.db.Query(ctx, "SELECT "+submitColumns+" FROM messages WHERE owner = $1 AND (state = 1 OR final IS NOT NULL OR receipt_due) ORDER BY id", s.id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanSubmit)
}

// AwaitsReceipt reports whether a message with ReceiptDue has not ended yet.
func (s *MessageStore) AwaitsReceipt(gwMsgID string) (due bool, err error) {
	if _, ok := s.ending.Get(gwMsgID); ok {
		return false, nil
	}
	ctx, cancel := s.query()
	defer cancel()
	err = s.db.QueryRow(ctx, "SELECT EXISTS (SELECT FROM messages WHERE id = $1 AND receipt_due)", uuidOf(gwMsgID)).Scan(&due)
	return due, err
}

// ---- messages that wait ----

// What a message waits for: queueReady, queueRetry, queueCoverage.
func (p *PendingSubmit) queue() int {
	switch {
	case p.AwaitHandset:
		return queueCoverage
	case p.NextAttempt.IsZero() && p.RetryCount == 0 && p.ThrottledSince.IsZero():
		return queueReady // waits for room
	default:
		return queueRetry
	}
}

// Wait puts a message back to wait for its next attempt (NextAttempt, else
// EnqueuedAt) or for room at a next hop (Lane). It returns when that is stored.
func (s *MessageStore) Wait(p *PendingSubmit) error {
	res := make(chan error, 1)
	s.wait(p, false, func(err error) { res <- err })
	return <-res
}

// WaitSoon is Wait for a caller with more to do. failed is called when the
// message could not be stored, which is not for lack of a database: then it
// stays with the writer until there is one.
func (s *MessageStore) WaitSoon(p *PendingSubmit, failed func(error)) {
	s.wait(p, true, func(err error) {
		if err != nil {
			failed(err)
		}
	})
}

func (s *MessageStore) wait(p *PendingSubmit, lazy bool, done func(error)) {
	q := *p // the caller may go on with it
	// Counted first: it can be taken out as soon as it is written.
	s.countWaiting(q.ConnID, q.Lane, q.queue(), 1)
	s.w.put(&change{kind: changeWait, id: uuidOf(q.GwMsgID), p: &q, lazy: lazy, done: func(err error) {
		if err != nil {
			s.countWaiting(q.ConnID, q.Lane, q.queue(), -1)
		}
		done(err)
	}})
}

// countWaiting counts messages into or out of the queue.
func (s *MessageStore) countWaiting(account, lane string, queue, delta int) {
	s.submitQueued[queue].Add(int64(delta))
	s.accounts.add(account, queue, delta)
	s.countLane(lane, delta)
}

func (s *MessageStore) countLane(lane string, delta int) {
	if lane == "" {
		return
	}
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	if s.laneCount[lane] += delta; s.laneCount[lane] <= 0 {
		delete(s.laneCount, lane)
	}
}

// LaneWaiting returns the stored messages that wait for room at a next hop.
func (s *MessageStore) LaneWaiting(pool string) int {
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	return s.laneCount[pool]
}

// Lanes returns the next hops that stored messages wait for.
func (s *MessageStore) Lanes() []string {
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	return slices.Collect(maps.Keys(s.laneCount))
}

// ReleaseSubmitRetries makes the messages held for a handset due at the given time and
// returns their number.
func (s *MessageStore) ReleaseSubmitRetries(msisdn string, due time.Time) (n int, err error) {
	ctx, cancel := s.query()
	defer cancel()
	digits := waitKeyDigits(msisdn)
	err = s.db.QueryRow(ctx, `WITH u AS (UPDATE messages SET due = $2 WHERE held AND waits AND msisdn = ANY($1::text[]) AND due > $2)
		SELECT count(*) FROM messages WHERE held AND waits AND msisdn = ANY($1::text[])`, []string{pgText(digits), pgText("+" + digits)}, due).Scan(&n)
	return n, err
}

// DrainSubmitRetries takes up to limit messages whose next attempt is due out
// of the queue: they are this instance's then. Pass limit <= 0 for unlimited. A
// paused account's messages stay in the queue until it is resumed.
func (s *MessageStore) DrainSubmitRetries(limit int) ([]*PendingSubmit, error) {
	return s.take("", limit)
}

// DrainLane does the same for the messages that wait for room at a next hop.
// Those of a paused account go to the general queue.
func (s *MessageStore) DrainLane(pool string, limit int) ([]*PendingSubmit, error) {
	paused := s.accounts.pausedList()
	if len(paused) > 0 {
		ctx, cancel := s.query()
		defer cancel()
		tag, err := s.db.Exec(ctx, "UPDATE messages SET lane = '' WHERE waits AND lane = $1 AND account = ANY($2::text[])", pgText(pool), paused)
		if err != nil {
			return nil, err
		}
		s.countLane(pool, -int(tag.RowsAffected()))
	}
	return s.take(pool, limit)
}

func (s *MessageStore) take(lane string, limit int) ([]*PendingSubmit, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	list, err := s.takeWaiting(nil, "lane = $1 AND due <= $2 AND NOT account = ANY($3::text[]) ORDER BY due LIMIT $4",
		pgText(lane), time.Now(), s.accounts.pausedList(), limit)
	slices.SortStableFunc(list, func(a, b *PendingSubmit) int { return a.dueAt().Compare(b.dueAt()) })
	return list, err
}

// takeWaiting takes the waiting messages of a condition out of the queue: they are
// this instance's then, with a result if final is not nil. When the connection breaks
// it is not known whether they are. So it goes on until the database says it, or the
// store closes: nobody else would look after them.
func (s *MessageStore) takeWaiting(final []byte, where string, args ...any) ([]*PendingSubmit, error) {
	ctx, cancel := s.query()
	defer cancel()
	rows, err := s.db.Query(ctx, "SELECT id FROM messages WHERE waits AND "+where, args...)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[msgUUID])
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	var result *string
	if final != nil {
		f := string(final)
		result = &f
	}
	var list []*PendingSubmit
	try := func(again bool) error {
		ctx, cancel := s.query()
		defer cancel()
		b := &pgx.Batch{}
		guard(b, s.id)
		b.Queue(`UPDATE messages SET owner = $1, waits = false, final = $3::json WHERE id = ANY($2::uuid[]) AND (waits OR $4 AND owner = $1 AND state = 0)
			RETURNING `+submitColumns, s.id, ids, result, again).Query(func(rows pgx.Rows) (err error) {
			list, err = pgx.CollectRows(rows, scanSubmit)
			return err
		})
		return s.db.SendBatch(ctx, b).Close()
	}
	for err = try(false); err != nil; err = try(true) {
		switch {
		case claimLost(err):
			s.loseClaim()
			return nil, ErrClaimLost
		case dataError(err):
			return nil, err
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-s.closed:
			return nil, errStoreClosed
		}
	}
	for _, p := range list {
		s.countWaiting(p.ConnID, p.Lane, p.queue(), -1)
		p.Lane = ""
	}
	return list, nil
}

func (p *PendingSubmit) dueAt() time.Time {
	if !p.NextAttempt.IsZero() {
		return p.NextAttempt
	}
	return p.EnqueuedAt
}

// PendingSubmitRetryCount returns how many messages wait.
func (s *MessageStore) PendingSubmitRetryCount() int {
	n := 0
	for _, q := range s.SubmitQueues() {
		n += q
	}
	return n
}

// SubmitQueues returns the messages that wait by what they wait for
// (queueReady, queueRetry, queueCoverage).
func (s *MessageStore) SubmitQueues() (q [queueCount]int) {
	for i := range q {
		q[i] = int(s.submitQueued[i].Load())
	}
	return q
}

// ---- receipts and MO that wait for their client ----

// storedDeliver is an entry of the queue of receipts and MO.
type storedDeliver struct {
	key string
	PendingDeliver
}

// retryKey is the key of a pending deliver. It sorts by time.
func retryKey(id string, pending *PendingDeliver) string {
	return fmt.Sprintf("%020d:%s", pending.EnqueuedAt.UnixNano(), id)
}

// keyShard spreads what has no message id over the writers.
func keyShard(key string) (u msgUUID) {
	u[15] = byte(shardIndex(key))
	return u
}

// EnqueueRetry stores a receipt or MO for its client.
func (s *MessageStore) EnqueueRetry(id string, pending *PendingDeliver) error {
	d := &storedDeliver{key: retryKey(id, pending), PendingDeliver: *pending}
	s.countDeliver(d, 1)
	err := s.w.write(&change{kind: changeKeep, id: keyShard(d.key), deliver: d})
	if err != nil {
		s.countDeliver(d, -1)
	}
	return err
}

func (s *MessageStore) countDeliver(d *storedDeliver, delta int) {
	s.retryCount.Add(int64(delta))
	s.accounts.addDelivers(d.TargetConnID, d.isMO(), delta)
}

// StoredDelivers returns up to limit receipts and MO stored for an account (the
// MO only, with mo), oldest first, except those with the keys in skip. They stay
// in the store until DropDeliver.
func (s *MessageStore) StoredDelivers(account string, mo bool, skip []string, limit int) ([]*storedDeliver, error) {
	ctx, cancel := s.query()
	defer cancel()
	rows, err := s.db.Query(ctx, `SELECT key, account, msisdn, source, dest, esm, at, body FROM to_clients
		WHERE account = $1 AND (mo OR NOT $2) AND NOT key = ANY($3::text[]) ORDER BY key LIMIT $4`, pgText(account), mo, notNil(skip), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*storedDeliver, error) {
		d := &storedDeliver{}
		var esm int16
		err := row.Scan(&d.key, &d.TargetConnID, &d.MSISDN, &d.SourceAddr, &d.DestAddr, &esm, &d.EnqueuedAt, &d.PDUBody)
		d.ESMClass = byte(esm)
		return d, err
	})
}

// StillStored returns which of the keys are still there.
func (s *MessageStore) StillStored(keys []string) (map[string]bool, error) {
	ctx, cancel := s.query()
	defer cancel()
	rows, err := s.db.Query(ctx, "SELECT key FROM to_clients WHERE key = ANY($1::text[])", keys)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	var key string
	_, err = pgx.ForEachRow(rows, []any{&key}, func() error { out[key] = true; return nil })
	return out, err
}

// ExpireDelivers removes the receipts and MO older than maxAge.
func (s *MessageStore) ExpireDelivers(maxAge time.Duration) error {
	ctx, cancel := s.query()
	defer cancel()
	rows, err := s.db.Query(ctx, `WITH d AS (DELETE FROM to_clients WHERE key < $1 RETURNING account, mo) SELECT account, mo, count(*) FROM d GROUP BY 1, 2`,
		retryKey("", &PendingDeliver{EnqueuedAt: time.Now().Add(-maxAge)}))
	if err != nil {
		return err
	}
	var account string
	var mo bool
	var n int
	_, err = pgx.ForEachRow(rows, []any{&account, &mo, &n}, func() error {
		s.retryCount.Add(int64(-n))
		s.accounts.addDelivers(account, mo, -n)
		s.logger.Warn("receipts and MO removed: their client did not take them in time", zap.String("conn_id", account), zap.Bool("mo", mo), zap.Int("messages", n))
		return nil
	})
	return err
}

// DropDeliver removes an entry of StoredDelivers. One that is gone already, for
// example because it expired while its client was answering, is not counted
// again.
func (s *MessageStore) DropDeliver(d *storedDeliver) error {
	err := s.w.write(&change{kind: changeKept, id: keyShard(d.key), deliver: d})
	if errors.Is(err, errNotOurs) {
		return nil
	}
	if err == nil {
		s.countDeliver(d, -1)
	}
	return err
}

// PendingRetryCount returns how many receipts and MO wait for their client.
func (s *MessageStore) PendingRetryCount() int { return int(s.retryCount.Load()) }

// ---- HTTP callbacks that wait ----

// PutCallback stores a callback, new or for its next attempt.
func (s *MessageStore) PutCallback(c *queuedCallback) error {
	q := *c
	return s.w.write(&change{kind: changeHTTP, id: c.id, http: &q})
}

// DropCallback removes a callback.
func (s *MessageStore) DropCallback(c *queuedCallback) error {
	return s.w.write(&change{kind: changeHTTPDone, id: c.id})
}

// SetCallbackState writes the state of a receipt's callback to the message log.
func (s *MessageStore) SetCallbackState(gwMsgID, state, reason string) {
	s.w.put(&change{kind: changeCallback, id: uuidOf(gwMsgID), log: &MessageLogEntry{Callback: state, CallbackReason: reason}, lazy: true})
}

const callbackColumns = "id, url, msg_id, payload, due, queued, attempts"

func scanCallback(row pgx.CollectableRow) (*queuedCallback, error) {
	c := &queuedCallback{}
	var of *msgUUID
	err := row.Scan(&c.id, &c.URL, &of, &c.Payload, &c.due, &c.Queued, &c.Attempts)
	if of != nil {
		c.GwMsgID = idString(*of)
	}
	return c, err
}

// notNil is for = ANY: with NULL no row would do.
func notNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// NextCallbacks returns the next callbacks of a target by the time they are
// due, whether that is over or not, except those with the ids in skip.
func (s *MessageStore) NextCallbacks(target string, skip []msgUUID, limit int) ([]*queuedCallback, error) {
	ctx, cancel := s.query()
	defer cancel()
	rows, err := s.db.Query(ctx, "SELECT "+callbackColumns+" FROM to_http WHERE target = $1 AND NOT id = ANY($2::uuid[]) ORDER BY due, id LIMIT $3", pgText(target), notNil(skip), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanCallback)
}

// OldCallbacks returns callbacks of a target that were queued before a time.
func (s *MessageStore) OldCallbacks(target string, before time.Time, skip []msgUUID, limit int) ([]*queuedCallback, error) {
	ctx, cancel := s.query()
	defer cancel()
	rows, err := s.db.Query(ctx, "SELECT "+callbackColumns+" FROM to_http WHERE target = $1 AND queued < $2 AND NOT id = ANY($3::uuid[]) LIMIT $4", pgText(target), before, notNil(skip), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanCallback)
}

// CallbackTargets returns how many callbacks wait, by target.
func (s *MessageStore) CallbackTargets() (map[string]int, error) {
	ctx, cancel := s.query()
	defer cancel()
	rows, err := s.db.Query(ctx, "SELECT target, count(*) FROM to_http GROUP BY 1")
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	var target string
	var n int
	_, err = pgx.ForEachRow(rows, []any{&target, &n}, func() error { out[target] = n; return nil })
	return out, err
}

// ---- keeping and closing ----

// Cleanup removes what is older than ttl: the message log, and messages whose
// receipt never came. The log goes in whole partitions of 6 hours, or of a day
// when ttl is more than two days.
func (s *MessageStore) Cleanup(ctx context.Context, ttl time.Duration) (int, error) {
	step := day
	if ttl <= 2*day {
		step = day / 4
	}
	if err := s.keepPartitions(ctx, "message_log", ttl, step); err != nil {
		return 0, err
	}
	if err := s.cdrs.Load().Prune(ctx); err != nil {
		return 0, err
	}
	// In steps, so that no transaction keeps the vacuum waiting.
	cutoff, deleted, last := time.Now().Add(-ttl), 0, msgUUID{}
	for {
		var n int
		var next *msgUUID
		err := s.db.QueryRow(ctx, `WITH b AS (SELECT id, state = 2 AND answered_at < $3 AS old FROM messages WHERE id > $1 AND id < $2 ORDER BY id LIMIT 10000),
			d AS (DELETE FROM messages m USING b WHERE m.id = b.id AND b.old)
			SELECT count(*) FILTER (WHERE old), (SELECT id FROM b ORDER BY id DESC LIMIT 1) FROM b`, last, firstID(cutoff), cutoff).Scan(&n, &next)
		if err != nil {
			return deleted, err
		}
		if deleted += n; next == nil {
			return deleted, nil
		}
		last = *next
	}
}

// RunCleanup calls Cleanup now and then.
func (s *MessageStore) RunCleanup(ctx context.Context, interval, ttl time.Duration, logger *zap.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		deleted, err := s.Cleanup(ctx, ttl)
		if err != nil && ctx.Err() == nil {
			logger.Warn("store cleanup error", zap.Error(err))
		} else if deleted > 0 {
			logger.Info("messages without a receipt removed", zap.Int("deleted", deleted))
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// size counts the rows of a table: exactly up to 10,000, then as PostgreSQL
// estimates it.
func (s *MessageStore) size(table string, last *atomic.Int64) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var n int64
	err := s.db.QueryRow(ctx, "SELECT count(*) FROM (SELECT FROM "+table+" LIMIT 10001)").Scan(&n)
	if err == nil && n > 10000 {
		var estimate int64
		err = s.db.QueryRow(ctx, `SELECT coalesce(sum(greatest(c.reltuples, 0)), 0)::bigint FROM pg_class c
			WHERE c.oid = $1::regclass OR c.oid IN (SELECT inhrelid FROM pg_inherits WHERE inhparent = $1::regclass)`, table).Scan(&estimate)
		n = max(n, estimate)
	}
	if err == nil {
		last.Store(n)
	}
	return int(last.Load())
}

// MessageCount returns the number of messages without a result, estimated when
// there are many.
func (s *MessageStore) MessageCount() int { return s.size("messages", &s.sizes.messages) }

// MessageLogCount returns the number of messages with a result in the log,
// estimated when there are many.
func (s *MessageStore) MessageLogCount() int { return s.size("message_log", &s.sizes.log) }

// closeWait is how long Sync and Close wait for a database that does not
// answer. What is not stored then counts as after a crash.
const closeWait = 5 * time.Second

// Sync waits until everything handed over so far is stored.
func (s *MessageStore) Sync() error {
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	return s.w.flush(ctx)
}

// Close stores what is left, and lets go of the messages that were not sent.
func (s *MessageStore) Close() error { return s.close() }

func (s *MessageStore) end() error {
	s.closing()
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	err := s.w.close(ctx)
	s.cancel()
	s.claims.Wait()
	if err == nil {
		err = s.release(ctx)
	}
	s.db.Close()
	s.wdb.Close()
	return err
}

// abandon ends the store as a crash does.
func (s *MessageStore) abandon() {
	s.closing()
	s.w.cancel()
	s.cancel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.w.close(ctx)
	s.claims.Wait()
	s.db.Close()
	s.wdb.Close()
}

// Ensure MessageStore implements io.Closer.
var _ io.Closer = (*MessageStore)(nil)
