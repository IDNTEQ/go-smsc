package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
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
	callCount    atomic.Int64             // HTTP callbacks
	submitQueued [queueCount]atomic.Int64 // messages, by PendingSubmit.queue
	laneMu       sync.Mutex
	laneCount    map[string]int  // messages waiting for room, by next hop
	laneMore     map[string]bool // the last look found as many as it asked for
	accounts     accountQueues   // queue_accounts.go
	load         loadMeter       // what is in memory and was never sent (load_signal.go)

	// Messages whose end is on its way to the database, by gateway id and by
	// SMSC id. A second receipt must not find them there.
	ending *ShardMap[struct{}]

	cdrs atomic.Pointer[CDRLog]

	// The other instances (instances.go).
	view         atomic.Pointer[view]
	numbers      atomic.Pointer[[]int] // groups of numbers whose next attempts this one makes
	retryMu      sync.Mutex            // held from taking messages by their group until hooks.retrying has them
	channel      string                // for notifications
	watchedSince time.Time             // of runWatch: when it has seen the database since
	watchedAt    time.Time
	extended     atomic.Int64 // when the claim was extended, in Unix nanoseconds
	hookMu       sync.Mutex
	hooks        storeHooks
	orphans      []*PendingSubmit // taken over, before there are hooks
	changeMu     sync.Mutex
	revision     int64 // of the settings, as far as it was looked at
	ownChanges   map[int64]bool
	readers      []func() error // settings_follow.go
	readAgain    atomic.Int64   // when settings are to be read again, 0: not
	// settingsMu is held for writing while the settings are read again, and for
	// reading while the admin API changes some: first in the store, then in memory.
	settingsMu sync.RWMutex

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

	// Attempted: a next hop has had it, and did not refuse it as one too many.
	Attempted bool
	first     bool   // the last MarkSent was for its first attempt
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
	Attempted      bool              `json:"attempted,omitempty"`
}

func (p *PendingSubmit) progress() (string, error) {
	data, err := json.Marshal(&progress{p.RetryCount, p.EnqueuedAt, p.NextAttempt, p.Deadline, p.LastError, p.Route, p.Pool, p.AwaitHandset, p.ThrottledSince, p.Attempted})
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
		laneCount: map[string]int{}, laneMore: map[string]bool{}, ending: NewShardMap[struct{}](), ownChanges: map[int64]bool{}}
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
	s.w = newWriter(wdb, s.id, s.channel, logger)
	s.w.cdrs = func() bool { return s.cdrs.Load().enabled() }
	s.w.claimLost = s.loseClaim
	s.w.back = func() { // the idle connections are those from before
		db.Reset()
		wdb.Reset()
	}
	for _, run := range []func(context.Context){s.extendClaims, s.runWatch, s.runNotes} {
		s.claims.Go(func() { run(bg) })
	}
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
	var schema string
	if err := s.db.QueryRow(ctx, "SELECT current_schema(), n FROM settings_revision").Scan(&schema, &s.revision); err != nil {
		return err
	}
	s.extended.Store(time.Now().UnixNano())
	s.channel = fmt.Sprintf("smsc_%x", sha256.Sum256([]byte(schema)))[:21]
	if err := s.claim(ctx); err != nil {
		return err
	}
	if err := s.lookAround(ctx); err != nil {
		return err
	}
	if err := s.loadPaused(); err != nil {
		return err
	}
	return s.count(ctx)
}

// count counts what waits. Between two counts an instance counts only what it
// does itself.
func (s *MessageStore) count(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 4*queryTimeout)
	defer cancel()
	s.accounts.startCount()
	defer s.accounts.stopCount()
	var queued [queueCount]int
	lanes, accounts, mo, delivers := map[string]int{}, map[string]*[queueCount + 1]int{}, map[string]int{}, 0
	of := func(account string) *[queueCount + 1]int {
		if accounts[account] == nil {
			accounts[account] = &[queueCount + 1]int{}
		}
		return accounts[account]
	}
	var account, lane string
	var queue, n int
	var isMO bool
	rows, err := s.db.Query(ctx, "SELECT account, lane, queue, count(*) FROM messages WHERE waits GROUP BY 1, 2, 3")
	if err != nil {
		return err
	}
	if _, err := pgx.ForEachRow(rows, []any{&account, &lane, &queue, &n}, func() error {
		queued[queue] += n
		of(account)[queue] += n
		if lane != "" {
			lanes[lane] += n
		}
		return nil
	}); err != nil {
		return err
	}
	if rows, err = s.db.Query(ctx, "SELECT account, mo, count(*) FROM to_clients GROUP BY 1, 2"); err != nil {
		return err
	}
	if _, err := pgx.ForEachRow(rows, []any{&account, &isMO, &n}, func() error {
		delivers += n
		of(account)[queueReceipts] += n
		if isMO {
			mo[account] = n
		}
		return nil
	}); err != nil {
		return err
	}
	var calls int
	if err := s.db.QueryRow(ctx, "SELECT count(*) FROM to_http").Scan(&calls); err != nil {
		return err
	}
	for i := range queued {
		s.submitQueued[i].Store(int64(queued[i]))
	}
	s.retryCount.Store(int64(delivers))
	s.callCount.Store(int64(calls))
	s.laneMu.Lock()
	s.laneCount = lanes
	s.laneMu.Unlock()
	s.accounts.replace(accounts, mo)
	return nil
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
	account, id := p.ConnID, p.GwMsgID
	s.load.add(account, id)
	s.w.put(&change{kind: changeAccept, id: uuidOf(id), p: p, done: func(err error) {
		if err != nil {
			s.load.drop(account, id, false)
		}
		done(err)
	}})
}

// MarkSent stores that a message is about to be sent. Only when it returns nil
// may the message be sent: with errNotOurs another instance has it. While the
// database is away it waits.
func (s *MessageStore) MarkSent(p *PendingSubmit) error {
	err := s.w.write(&change{kind: changeSent, id: uuidOf(p.GwMsgID), again: p.Sent})
	s.load.drop(p.ConnID, p.GwMsgID, err == nil)
	if err == nil {
		p.first, p.Attempted = !p.Attempted, true
	}
	return err
}

// Unsent stores that a message of MarkSent was not sent after all and is sent
// some other way.
func (s *MessageStore) Unsent(p *PendingSubmit) error {
	s.notTaken(p)
	return s.w.write(&change{kind: changeUnsent, id: uuidOf(p.GwMsgID)})
}

// notTaken counts a message in again that no next hop has had after all.
func (s *MessageStore) notTaken(p *PendingSubmit) {
	if p.first {
		p.first, p.Attempted = false, false
		s.load.back(p.ConnID, p.GwMsgID)
	}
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
	s.load.drop(r.account, r.id, false)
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
		if err == nil && r.http != nil {
			s.callCount.Add(1)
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
		p.AwaitHandset, p.ThrottledSince, p.Attempted = g.AwaitHandset, g.ThrottledSince, g.Attempted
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
	case !p.Attempted:
		return queueReady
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
	note := ""
	if q.Lane != "" && !s.Alone() {
		note = noteLane + ":" + q.Lane
	}
	// Counted first: it can be taken out as soon as it is written.
	s.countWaiting(q.ConnID, q.Lane, q.queue(), 1)
	s.load.drop(q.ConnID, q.GwMsgID, false)
	s.w.put(&change{kind: changeWait, id: uuidOf(q.GwMsgID), p: &q, lazy: lazy, note: note, done: func(err error) {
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
	n := s.laneCount[pool]
	if n == 0 && s.laneMore[pool] {
		n = 1
	}
	return n
}

// runs reports whether an instance is running.
func (s *MessageStore) runs(id int32) bool {
	_, ok := s.seen().instances[id]
	return ok
}

// SetClientOf stores that a client was the last one that sent to a number.
func (s *MessageStore) SetClientOf(msisdn, account string) {
	s.w.put(&change{kind: changeClientOf, id: keyShard(msisdn), number: pgText(msisdn), account: pgText(account), lazy: true})
}

// ClientOf returns the client that sent to a number last, "" for none.
func (s *MessageStore) ClientOf(msisdn string) (account string, err error) {
	ctx, cancel := s.query()
	defer cancel()
	err = s.db.QueryRow(ctx, "SELECT account FROM number_clients WHERE msisdn = $1", pgText(msisdn)).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return account, err
}

// Lanes returns the next hops that stored messages wait for.
func (s *MessageStore) Lanes() []string {
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	out := slices.Collect(maps.Keys(s.laneCount))
	for _, l := range s.seen().lanes {
		if l != "" && s.laneCount[l] == 0 {
			out = append(out, l)
		}
	}
	return out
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
	list, err := s.take(pool, limit)
	if err == nil && !s.Alone() { // what others put there is not in the count
		s.laneMu.Lock()
		s.laneMore[pool] = len(list) == limit
		s.laneMu.Unlock()
	}
	return list, err
}

func (s *MessageStore) take(lane string, limit int) ([]*PendingSubmit, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	where := "lane = $1 AND due <= $2 AND NOT account = ANY($3::text[])"
	args := []any{pgText(lane), time.Now(), s.accounts.pausedList(), limit}
	if lane == "" {
		where += " AND " + groupOfNumber + " = ANY($5::int[])"
		args = append(args, *s.numbers.Load())
	}
	list, err := s.takeWaiting(nil, where+" ORDER BY due LIMIT $4", args...)
	slices.SortStableFunc(list, func(a, b *PendingSubmit) int { return a.dueAt().Compare(b.dueAt()) })
	return list, err
}

// takeWaiting takes the waiting messages of a condition out of the queue: they are
// this instance's then, with a result if final is not nil.
func (s *MessageStore) takeWaiting(final []byte, where string, args ...any) ([]*PendingSubmit, error) {
	var result *string
	if final != nil {
		f := string(final)
		result = &f
	}
	list, err := takeRows[msgUUID](s, rowsToTake{
		table: "messages", key: "id", free: "waits", where: where, args: args,
		set: "waits = false, final = $3::json", setArg: result, mine: "state = 0", columns: submitColumns,
	}, scanSubmit)
	for _, p := range list {
		if p.queue() == queueReady && final == nil {
			s.load.add(p.ConnID, p.GwMsgID)
		}
		s.countWaiting(p.ConnID, p.Lane, p.queue(), -1)
		p.Lane = ""
	}
	return list, err
}

// rowsToTake says which free rows of a table an instance takes.
type rowsToTake struct {
	table, key string
	free       string // condition of a row that nobody has
	where      string // which of them, with an order and a limit
	args       []any
	set        string // what changes besides the owner; $3 is setArg
	setArg     any
	mine       string // condition of a row that has just been taken
	columns    string
}

// takeRows makes free rows this instance's, except those that another one is
// taking now. When the connection breaks it is not known whether they are. So it
// goes on until the database says it, or the store closes: nobody else would look
// after them.
func takeRows[K, T any](s *MessageStore, t rowsToTake, scan pgx.RowToFunc[T]) ([]T, error) {
	var keys []K
	var list []T
	change := func(b *pgx.Batch, again bool) {
		args := []any{s.id, keys, again}
		set := "owner = $1"
		if t.set != "" {
			args = []any{s.id, keys, t.setArg, again}
			set += ", " + t.set
		}
		b.Queue(fmt.Sprintf("UPDATE %s SET %s WHERE %s = ANY($2) AND (%s OR $%d AND owner = $1 AND %s) RETURNING %s",
			t.table, set, t.key, t.free, len(args), t.mine, t.columns), args...).Query(func(rows pgx.Rows) (err error) {
			list, err = pgx.CollectRows(rows, scan)
			return err
		})
	}
	first := func() error {
		ctx, cancel := s.query()
		defer cancel()
		c, err := s.db.Acquire(ctx)
		if err != nil {
			return err
		}
		defer c.Release() // closes one with an open transaction
		b := &pgx.Batch{}
		b.Queue("BEGIN")
		guard(b, s.id)
		b.Queue(fmt.Sprintf("SELECT %s FROM %s WHERE %s AND %s FOR UPDATE SKIP LOCKED", t.key, t.table, t.free, t.where), t.args...).Query(func(rows pgx.Rows) error {
			list, err := pgx.CollectRows(rows, pgx.RowTo[K])
			if err == nil {
				keys = list
			}
			return err
		})
		if err := c.SendBatch(ctx, b).Close(); err != nil {
			keys = nil // nothing is committed
			return err
		}
		b = &pgx.Batch{}
		if len(keys) > 0 {
			change(b, false)
		}
		b.Queue("COMMIT")
		return c.SendBatch(ctx, b).Close()
	}
	err := first()
	for ; err != nil && len(keys) > 0; err = func() error {
		ctx, cancel := s.query()
		defer cancel()
		b := &pgx.Batch{}
		guard(b, s.id)
		change(b, true)
		return s.db.SendBatch(ctx, b).Close()
	}() {
		list = nil
		if claimLost(err) || dataError(err) {
			break
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-s.closed:
			return nil, errStoreClosed
		}
	}
	if claimLost(err) {
		s.loseClaim()
		return nil, ErrClaimLost
	}
	return list, err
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

// EnqueueRetry stores a receipt or MO for its client. With mine, a session here
// has it already, without an answer so far: no other one sends it until
// LetGoDeliver.
func (s *MessageStore) EnqueueRetry(id string, pending *PendingDeliver, mine bool) error {
	d := &storedDeliver{key: retryKey(id, pending), PendingDeliver: *pending}
	s.countDeliver(d, 1)
	c := &change{kind: changeKeep, id: keyShard(d.key), deliver: d, mine: mine}
	if !mine && !s.Alone() {
		c.note = noteClient + ":" + d.TargetConnID
		if d.isMO() {
			c.note = noteMO + ":" + d.TargetConnID
		}
	}
	err := s.w.write(c)
	if err != nil {
		s.countDeliver(d, -1)
	}
	return err
}

func (s *MessageStore) countDeliver(d *storedDeliver, delta int) {
	s.retryCount.Add(int64(delta))
	s.accounts.addDelivers(d.TargetConnID, d.isMO(), delta)
}

// ClaimDelivers takes up to limit receipts and MO stored for an account (the MO
// only, with mo), oldest first. They stay in the store until DropDeliver or
// LetGoDeliver, and no other instance takes them.
func (s *MessageStore) ClaimDelivers(account string, mo bool, limit int) ([]*storedDeliver, error) {
	where := "account = $1"
	if mo {
		where += " AND mo"
	}
	list, err := takeRows[string](s, rowsToTake{
		table: "to_clients", key: "key", free: "owner IS NULL", where: where + " ORDER BY key LIMIT $2", args: []any{pgText(account), limit},
		mine: "true", columns: deliverColumns,
	}, scanDeliver)
	slices.SortFunc(list, func(a, b *storedDeliver) int { return strings.Compare(a.key, b.key) })
	return list, err
}

const deliverColumns = "key, account, msisdn, source, dest, esm, at, body"

func scanDeliver(row pgx.CollectableRow) (*storedDeliver, error) {
	d := &storedDeliver{}
	var esm int16
	err := row.Scan(&d.key, &d.TargetConnID, &d.MSISDN, &d.SourceAddr, &d.DestAddr, &esm, &d.EnqueuedAt, &d.PDUBody)
	d.ESMClass = byte(esm)
	return d, err
}

// LetGoDeliver puts a receipt or MO back for the next try, at any instance.
// done is called when that is stored.
func (s *MessageStore) LetGoDeliver(d *storedDeliver, done func()) {
	s.w.put(&change{kind: changeLetGo, id: keyShard(d.key), deliver: d, done: func(error) { done() }})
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
	err := s.w.write(&change{kind: changeHTTP, id: c.id, http: &q})
	if err == nil && c.Attempts == 0 {
		s.callCount.Add(1)
	}
	return err
}

// DropCallback removes a callback.
func (s *MessageStore) DropCallback(c *queuedCallback) error {
	err := s.w.write(&change{kind: changeHTTPDone, id: c.id})
	if err == nil {
		s.callCount.Add(-1)
	}
	return err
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

// ClaimCallbacks takes callbacks of a target that are due. Each stays in the store
// until DropCallback, or PutCallback for its next attempt.
func (s *MessageStore) ClaimCallbacks(target string, limit int) ([]*queuedCallback, error) {
	return s.claimCallbacks("due", target, time.Now(), limit)
}

// ClaimOldCallbacks takes callbacks of a target that were queued before a time.
func (s *MessageStore) ClaimOldCallbacks(target string, before time.Time, limit int) ([]*queuedCallback, error) {
	return s.claimCallbacks("queued", target, before, limit)
}

func (s *MessageStore) claimCallbacks(column, target string, until time.Time, limit int) ([]*queuedCallback, error) {
	list, err := takeRows[msgUUID](s, rowsToTake{
		table: "to_http", key: "id", free: "owner IS NULL", where: "target = $1 AND " + column + " <= $2 ORDER BY due LIMIT $3",
		args: []any{pgText(target), until, limit}, mine: "true", columns: callbackColumns,
	}, scanCallback)
	slices.SortFunc(list, func(a, b *queuedCallback) int { return cmp.Or(a.due.Compare(b.due), bytes.Compare(a.id[:], b.id[:])) })
	return list, err
}

// WaitingCallbacks returns how many callbacks wait.
func (s *MessageStore) WaitingCallbacks() int { return int(s.callCount.Load()) }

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
		// One instance does it; the lease goes with it.
		if first, _ := s.takeSlots(ctx, "cleanup", true, 0); len(first) == 0 {
			select {
			case <-ticker.C:
				continue
			case <-ctx.Done():
				return
			}
		}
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
