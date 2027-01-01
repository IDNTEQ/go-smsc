package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// Every change of a message goes through the writer. It collects changes for a
// moment and writes them in one transaction, so that many messages share one
// disk write. A few transactions are on their way at the same time; changes of
// the same message are never in two of them.

const (
	// writers are the transactions at the same time.
	writers = 4
	// writeBatch is how many changes a transaction has at most, about.
	writeBatch = 1000
	// writeLinger is how long a change that somebody waits for waits for
	// others, and lazyLinger one that nobody waits for.
	writeLinger = 3 * time.Millisecond
	lazyLinger  = 20 * time.Millisecond
	// writeQueue is how many changes can wait before callers do.
	writeQueue = 50000
	// writeTimeout is how long a transaction can take. After that its
	// connection is given up and the changes are written again.
	writeTimeout = 30 * time.Second
	// writeRetry is the longest pause between two tries while the database
	// does not take writes.
	writeRetry  = time.Second
	writeShards = 64
)

// changeKind is what a change does. They are written in this order.
type changeKind int

const (
	changeAccept    changeKind = iota // a new message (p)
	changeDiscard                     // it was refused after all: its accept failed halfway
	changeUnsent                      // it was not sent, and stays with this instance
	changeSent                        // it is about to be sent
	changeWait                        // it waits for its next attempt or for room (p)
	changeAnswered                    // the next hop accepted it (p)
	changeNoReceipt                   // its receipt is not expected any more
	changeFinal                       // its result, before the client gets it (p.Final)
	changeEnd                         // it has its result (end)
	changeLog                         // a refused submit, for the log only (log)
	changeKeep                        // a receipt or MO that waits for its client (deliver)
	changeLetGo                       // the client did not take it: any instance can try it
	changeKept                        // the client has it
	changeHTTP                        // a callback that waits (http), new or for its next attempt
	changeHTTPDone                    // the target has it, or it is given up
	changeCallback                    // the state of a callback in the log (log)
	changeKinds
)

// ended is the result of a message, for the log.
type ended struct {
	smscID        string // of its receipt
	status, dlr   string
	reason        *string // nil: the last one stays
	deliveredCost float64
	http          *queuedCallback
}

// change is one change of a message. Which fields count depends on kind.
type change struct {
	kind    changeKind
	id      msgUUID
	p       *PendingSubmit
	at      time.Time
	cost    float64
	end     *ended
	log     *MessageLogEntry
	deliver *storedDeliver
	http    *queuedCallback
	again   bool   // it may have been written already
	mine    bool   // changeKeep: a session here has it
	note    string // for the other instances, when it is committed

	// done gets the result; it must not wait for anything. Nil: nobody wants it.
	done func(error)
	lazy bool
	due  time.Time // when it has lingered
	no   bool      // changeSent: the message is not ours any more
}

var (
	errNotOurs     = errors.New("the message belongs to another instance")
	errStoreClosed = errors.New("the store is closed")
	errDown        = errors.New("the database does not take writes")
)

type writer struct {
	db        *pgxpool.Pool
	owner     int32
	channel   string // for notes
	logger    *zap.Logger
	cdrs      func() bool // whether CDRs are written
	back      func()      // called when the database is there again
	claimLost func()

	mu     sync.Mutex
	work   sync.Cond // for the writers: something to do
	room   sync.Cond // for the others: something was written
	wakeAt time.Time // when the next writer is woken, zero if nobody is
	shards [writeShards]struct {
		list []*change
		busy bool
	}
	turn    int // the shard the next transaction starts with
	waiting int // changes in the shards
	writing int // changes in transactions
	down    error
	downAt  time.Time
	retryAt time.Time
	closed  bool
	wg      sync.WaitGroup
	ctx     context.Context
	cancel  context.CancelFunc

	batches, changes int64 // for tests and the log
}

func newWriter(db *pgxpool.Pool, owner int32, channel string, logger *zap.Logger) *writer {
	w := &writer{db: db, owner: owner, channel: channel, logger: logger, cdrs: func() bool { return true }, back: func() {}, claimLost: func() {}}
	w.work.L, w.room.L = &w.mu, &w.mu
	w.ctx, w.cancel = context.WithCancel(context.Background())
	for range writers {
		w.wg.Add(1)
		go w.run()
	}
	return w
}

// put hands over a change. It waits only while writeQueue others do.
func (w *writer) put(c *change) {
	c.due = time.Now().Add(writeLinger)
	if c.lazy {
		c.due = c.due.Add(lazyLinger - writeLinger)
	}
	w.mu.Lock()
	for w.waiting >= writeQueue && !w.closed {
		w.room.Wait()
	}
	if err := w.refuseLocked(c); err != nil {
		w.mu.Unlock()
		if c.done != nil {
			c.done(err)
		}
		return
	}
	sh := &w.shards[c.id[15]%writeShards]
	sh.list = append(sh.list, c)
	w.waiting++
	if w.wakeAt.IsZero() || c.due.Before(w.wakeAt) || w.waiting == writeBatch {
		w.work.Signal()
	}
	w.mu.Unlock()
}

// refuseLocked: while the database is away no new message is accepted. What
// happened to the others is kept until it is back.
func (w *writer) refuseLocked(c *change) error {
	switch {
	case w.closed:
		return errStoreClosed
	case w.down != nil && c.kind == changeAccept && time.Now().Before(w.retryAt):
		return errDown
	}
	return nil
}

// write hands over a change and waits until it is stored.
func (w *writer) write(c *change) error {
	res := make(chan error, 1)
	c.done = func(err error) { res <- err }
	w.put(c)
	return <-res
}

// flush waits until everything handed over so far is stored, or ctx ends.
func (w *writer) flush(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.room.Broadcast()
	})
	defer stop()
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.waiting+w.writing > 0 {
		if ctx.Err() != nil {
			return errors.Join(errDown, w.down)
		}
		w.room.Wait()
	}
	return nil
}

// close writes what is left, until ctx ends.
func (w *writer) close(ctx context.Context) error {
	err := w.flush(ctx)
	w.mu.Lock()
	w.closed = true
	w.work.Broadcast()
	w.room.Broadcast()
	w.mu.Unlock()
	w.cancel()
	w.wg.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := range w.shards {
		for _, c := range w.shards[i].list {
			if c.done != nil {
				c.done(errStoreClosed)
			}
		}
		w.shards[i].list = nil
	}
	return err
}

// state returns since when the database has not taken writes, zero if it does.
func (w *writer) state() (time.Time, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down == nil {
		return time.Time{}, nil
	}
	return w.downAt, w.down
}

func (w *writer) run() {
	defer w.wg.Done()
	for {
		list, taken := w.take()
		if list == nil {
			return
		}
		again := w.commit(list)
		w.mu.Lock()
		// What has to be written again comes before what was added meanwhile.
		for _, i := range taken {
			sh := &w.shards[i]
			sh.busy = false
			var first []*change
			for _, c := range again {
				if int(c.id[15]%writeShards) == i {
					first = append(first, c)
				}
			}
			if first != nil {
				sh.list = append(first, sh.list...)
			}
		}
		w.waiting += len(again)
		w.writing -= len(list)
		w.room.Broadcast()
		w.work.Signal() // the shards are free again
		w.mu.Unlock()
	}
}

// take waits until there is a batch to write: enough changes, or one that has
// lingered. It returns nil at the end.
func (w *writer) take() (list []*change, taken []int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for {
		if w.closed {
			return nil, nil
		}
		now := time.Now()
		free, due := 0, time.Time{}
		for i := range w.shards {
			if sh := &w.shards[i]; !sh.busy && len(sh.list) > 0 {
				free += len(sh.list)
				for _, c := range sh.list {
					if due.IsZero() || c.due.Before(due) {
						due = c.due
					}
					if !c.lazy { // those behind it are later
						break
					}
				}
			}
		}
		if w.down != nil && due.Before(w.retryAt) {
			due = w.retryAt
		}
		if free > 0 && (!due.After(now) || free >= writeBatch && w.down == nil) {
			break
		}
		if free > 0 && (w.wakeAt.IsZero() || due.Before(w.wakeAt)) {
			w.wakeAt = due
			time.AfterFunc(due.Sub(now), func() {
				w.mu.Lock()
				defer w.mu.Unlock()
				if w.wakeAt.Equal(due) {
					w.wakeAt = time.Time{}
				}
				w.work.Signal()
			})
		}
		w.work.Wait()
	}
	w.turn++
	for n := range w.shards {
		i := (w.turn*7 + n) % writeShards
		sh := &w.shards[i]
		if sh.busy || len(sh.list) == 0 {
			continue
		}
		if list != nil && len(list)+len(sh.list) > writeBatch {
			continue
		}
		list = append(list, sh.list...)
		sh.list, sh.busy = nil, true
		taken = append(taken, i)
	}
	w.waiting -= len(list)
	w.writing += len(list)
	w.batches++
	w.changes += int64(len(list))
	if w.waiting > 0 {
		w.work.Signal() // another writer looks at the rest
	}
	return list, taken
}

// commit writes the changes and tells those who wait. It returns what has to be
// written again: all but new messages, when the database did not take them.
func (w *writer) commit(list []*change) (again []*change) {
	err := w.transaction(list)
	switch {
	case err == nil:
		w.setDown(nil)
		for _, c := range list {
			if c.done == nil {
				continue
			}
			if c.no {
				c.done(errNotOurs)
			} else {
				c.done(nil)
			}
		}
		return nil
	case claimLost(err):
		// Another instance has taken over. Results can still be written: their
		// statements touch only what is still this one's.
		w.claimLost()
		for _, c := range list {
			if c.kind == changeAccept {
				c.done(errStoreClosed)
			} else {
				again = append(again, c)
			}
		}
		return again
	case dataError(err):
		// One of them is at fault. It must not hold up the others for ever.
		if len(list) == 1 {
			w.logger.Error("the database refuses a change", zap.String("id", idString(list[0].id)), zap.Int("kind", int(list[0].kind)), zap.Error(err))
			if list[0].done != nil {
				list[0].done(err)
			}
			return nil
		}
		half := len(list) / 2
		return append(w.commit(list[:half]), w.commit(list[half:])...)
	}
	w.setDown(err)
	for _, c := range list {
		if c.kind == changeAccept {
			// The client hears that it was not accepted. It may be stored
			// nevertheless, when the connection broke at the commit.
			c.done(errDown)
			again = append(again, &change{kind: changeDiscard, id: c.id})
			continue
		}
		c.again = true
		again = append(again, c)
	}
	return again
}

func (w *writer) setDown(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	switch {
	case err != nil && w.down == nil:
		w.logger.Error("the database does not take writes: no message is accepted or sent until it does", zap.Error(err))
		w.down, w.downAt = err, now
	case err != nil:
		w.down = err
	case w.down != nil:
		w.logger.Info("the database takes writes again", zap.Duration("after", now.Sub(w.downAt)))
		w.down = nil
		w.back()
	}
	if err != nil {
		w.retryAt = now.Add(min(writeRetry, 50*time.Millisecond+now.Sub(w.downAt)/2))
	}
}

func (w *writer) transaction(list []*change) error {
	var by [changeKinds][]*change
	for _, c := range list {
		by[c.kind] = append(by[c.kind], c)
	}
	b := &pgx.Batch{}
	if len(by[changeAccept]) > 0 {
		guard(b, w.owner)
	}
	for kind, cs := range by {
		if len(cs) > 0 {
			if err := w.queue(b, changeKind(kind), cs); err != nil {
				return err
			}
		}
	}
	var notes []string
	for _, c := range list {
		if c.note != "" && !slices.Contains(notes, c.note) {
			notes = append(notes, c.note)
		}
	}
	if notes != nil {
		b.Queue("SELECT pg_notify($1, n) FROM unnest($2::text[]) AS n", w.channel, notes)
	}
	ctx, cancel := context.WithTimeout(w.ctx, writeTimeout)
	defer cancel()
	return w.db.SendBatch(ctx, b).Close()
}

// The columns of a statement, filled row by row.
type columns struct {
	ids  []msgUUID
	at   []time.Time
	text [12][]string
}

func (c *columns) add(id msgUUID, at time.Time, text ...string) {
	c.ids, c.at = append(c.ids, id), append(c.at, at)
	for i, s := range text {
		c.text[i] = append(c.text[i], pgText(s))
	}
}

const (
	insertCDRs = `INSERT INTO cdrs (at, msg_id, event, smsc_id, account, source, msisdn, route, pool, outcome, status, reason, cost) `

	sqlAccept = `INSERT INTO messages (id, owner, state, account, msisdn, source, callback_url, reference, key_id, body)
		SELECT id, $1, 0, a, m, s, c, r, k, b FROM unnest($2::uuid[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::bytea[]) AS u(id, a, m, s, c, r, k, b)`
	sqlDiscard = `DELETE FROM messages WHERE id = ANY($1::uuid[]) AND owner = $2 AND state = 0`
	sqlUnsent  = `UPDATE messages SET state = 0 WHERE id = ANY($1::uuid[]) AND owner = $2 AND state = 1`
	sqlSent    = `UPDATE messages m SET state = 1 FROM unnest($1::uuid[], $2::boolean[]) AS u(id, again)
		WHERE m.id = u.id AND m.owner = $3 AND (m.state = 0 OR m.state = 1 AND u.again) RETURNING m.id`
	sqlWait = `UPDATE messages m SET state = 0, owner = NULL, waits = true, held = u.held, queue = u.queue, due = u.due, lane = u.lane, progress = u.progress::json,
			reason = coalesce(nullif(u.reason, ''), m.reason)
		FROM unnest($1::uuid[], $2::timestamptz[], $3::boolean[], $4::smallint[], $5::text[], $6::text[], $7::text[]) AS u(id, due, held, queue, lane, progress, reason)
		WHERE m.id = u.id AND m.owner = $8 AND m.state < 2`
	sqlAnswered = `WITH m AS (UPDATE messages m SET state = 2, answered_at = u.at, route = u.route, pool = u.pool, smsc_id = u.smsc_id, receipt_due = u.receipt_due,
			body = CASE WHEN u.receipt_due THEN m.body ELSE '' END, progress = NULL
		FROM unnest($1::uuid[], $2::timestamptz[], $3::text[], $4::text[], $5::text[], $6::boolean[], $7::float8[]) AS u(id, at, route, pool, smsc_id, receipt_due, cost)
		WHERE m.id = u.id AND m.owner = $8 AND m.state < 2 RETURNING m.*, u.cost) ` + insertCDRs +
		`SELECT answered_at, id, 'submit', smsc_id, account, source, msisdn, route, pool, 'accepted', '', '', cost FROM m WHERE $9`
	sqlNoReceipt = `UPDATE messages SET receipt_due = false, body = '' WHERE id = ANY($1::uuid[]) AND receipt_due`
	sqlFinal     = `UPDATE messages m SET final = u.final::json FROM unnest($1::uuid[], $2::text[]) AS u(id, final) WHERE m.id = u.id AND m.owner = $3`
	// A message that was accepted by the next hop can get its receipt at any
	// instance.
	sqlEnd = `WITH u AS (SELECT * FROM unnest($1::uuid[], $2::timestamptz[], $3::text[], $4::text[], $5::text[], $6::boolean[], $7::float8[]) AS u(id, at, status, dlr, why, keeps, cost)),
		m AS (DELETE FROM messages m USING u WHERE m.id = u.id AND (m.owner = $8 OR m.state = 2)
			RETURNING m.id, m.state, m.account, m.msisdn, m.source, m.route, m.pool, m.smsc_id, m.callback_url, m.reference, m.key_id,
				u.at, u.status, u.dlr, CASE WHEN u.keeps THEN m.reason ELSE u.why END AS reason, u.cost),
		l AS (INSERT INTO message_log (id, ended_at, account, msisdn, source, route, pool, smsc_id, status, dlr_status, reason, callback, callback_reason, reference, key_id)
			SELECT id, at, account, msisdn, source, route, pool, smsc_id, status, dlr, reason, CASE WHEN callback_url = '' THEN '' ELSE 'waiting' END, '', reference, key_id FROM m) ` + insertCDRs +
		`SELECT at, id, CASE WHEN state = 2 THEN 'delivery' ELSE 'submit' END, smsc_id, account, source, msisdn, route, pool, status, dlr, reason, cost FROM m WHERE $9`
	sqlLog = `WITH u AS (SELECT * FROM unnest($1::uuid[], $2::timestamptz[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::text[], $12::boolean[])
				AS u(id, at, account, msisdn, source, route, pool, smsc_id, status, dlr, reason, again)
			WHERE NOT (again AND EXISTS (SELECT FROM message_log l WHERE l.id = u.id AND l.ended_at = u.at))),
		l AS (INSERT INTO message_log (id, ended_at, account, msisdn, source, route, pool, smsc_id, status, dlr_status, reason, callback, callback_reason, reference, key_id)
			SELECT id, at, account, msisdn, source, route, pool, smsc_id, status, dlr, reason, '', '', '', '' FROM u) ` + insertCDRs +
		`SELECT at, id, 'submit', smsc_id, account, source, msisdn, route, pool, status, dlr, reason, 0 FROM u WHERE $13 AND status = 'rejected'`
	sqlKeep = `INSERT INTO to_clients (key, account, mo, at, msisdn, source, dest, esm, body, owner)
		SELECT k, a, mo, at, m, s, d, e, b, CASE WHEN mine THEN $11::int END
		FROM unnest($1::text[], $2::text[], $3::boolean[], $4::timestamptz[], $5::text[], $6::text[], $7::text[], $8::smallint[], $9::bytea[], $10::boolean[]) AS u(k, a, mo, at, m, s, d, e, b, mine)
		ON CONFLICT DO NOTHING`
	// Most numbers have their client already, and are only read.
	sqlClientOf = `INSERT INTO number_clients AS n (msisdn, account) SELECT * FROM unnest($1::text[], $2::text[]) AS u(msisdn, account)
		WHERE NOT EXISTS (SELECT FROM number_clients o WHERE o.msisdn = u.msisdn AND o.account = u.account)
		ON CONFLICT (msisdn) DO UPDATE SET account = excluded.account WHERE n.account <> excluded.account`
	sqlLetGo = `UPDATE to_clients SET owner = NULL WHERE key = ANY($1::text[]) AND owner = $2`
	sqlKept  = `DELETE FROM to_clients WHERE key = ANY($1::text[]) RETURNING key`
	sqlHTTP  = `INSERT INTO to_http (id, target, due, queued, attempts, url, msg_id, payload)
		SELECT * FROM unnest($1::uuid[], $2::text[], $3::timestamptz[], $4::timestamptz[], $5::int[], $6::text[], $7::uuid[], $8::bytea[])
		ON CONFLICT (id) DO UPDATE SET due = excluded.due, attempts = excluded.attempts, owner = NULL`
	sqlHTTPDone = `DELETE FROM to_http WHERE id = ANY($1::uuid[])`
	sqlCallback = `UPDATE message_log l SET callback = u.state, callback_reason = u.reason FROM unnest($1::uuid[], $2::text[], $3::text[]) AS u(id, state, reason)
		WHERE l.id = u.id AND l.ended_at >= $4`
)

// bytesOf returns b, empty instead of NULL.
func bytesOf(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// queue adds the statement for changes of one kind to the transaction.
func (w *writer) queue(b *pgx.Batch, kind changeKind, cs []*change) error {
	var c columns
	ids := func() []msgUUID {
		out := make([]msgUUID, len(cs))
		for i, x := range cs {
			out[i] = x.id
		}
		return out
	}
	switch kind {
	case changeAccept:
		bodies := make([][]byte, len(cs))
		for i, x := range cs {
			p := x.p
			c.add(x.id, x.at, p.ConnID, p.MSISDN, p.SourceAddr, p.CallbackURL, p.Reference, p.KeyID)
			bodies[i] = bytesOf(p.RawBody)
		}
		b.Queue(sqlAccept, w.owner, c.ids, c.text[0], c.text[1], c.text[2], c.text[3], c.text[4], c.text[5], bodies)
		w.queueClients(b, cs)
	case changeDiscard:
		b.Queue(sqlDiscard, ids(), w.owner)
	case changeUnsent:
		b.Queue(sqlUnsent, ids(), w.owner)
	case changeSent:
		again := make([]bool, len(cs))
		ours := make(map[msgUUID]bool, len(cs))
		for i, x := range cs {
			again[i] = x.again
		}
		b.Queue(sqlSent, ids(), again, w.owner).Query(func(rows pgx.Rows) error {
			var id msgUUID
			if _, err := pgx.ForEachRow(rows, []any{&id}, func() error { ours[id] = true; return nil }); err != nil {
				return err
			}
			for _, x := range cs {
				x.no = !ours[x.id]
			}
			return nil
		})
	case changeWait:
		held, queue := make([]bool, len(cs)), make([]int16, len(cs))
		for i, x := range cs {
			p := x.p
			due := p.EnqueuedAt
			if !p.NextAttempt.IsZero() {
				due, held[i] = p.NextAttempt, true
			}
			queue[i] = int16(p.queue())
			progress, err := p.progress()
			if err != nil {
				return err
			}
			c.add(x.id, due, p.Lane, progress, p.Reason)
		}
		b.Queue(sqlWait, c.ids, c.at, held, queue, c.text[0], c.text[1], c.text[2], w.owner)
	case changeAnswered:
		due, cost := make([]bool, len(cs)), make([]float64, len(cs))
		for i, x := range cs {
			c.add(x.id, x.at, x.p.Route, x.p.Pool, x.p.SmscMsgID)
			due[i], cost[i] = x.p.ReceiptDue, x.cost
		}
		b.Queue(sqlAnswered, c.ids, c.at, c.text[0], c.text[1], c.text[2], due, cost, w.owner, w.cdrs())
	case changeNoReceipt:
		b.Queue(sqlNoReceipt, ids())
	case changeFinal:
		for _, x := range cs {
			data, err := json.Marshal(x.p.Final)
			if err != nil {
				return err
			}
			c.add(x.id, x.at, string(data))
		}
		b.Queue(sqlFinal, c.ids, c.text[0], w.owner)
	case changeEnd:
		keeps, cost := make([]bool, len(cs)), make([]float64, len(cs))
		var calls []*change
		for i, x := range cs {
			why := ""
			if keeps[i] = x.end.reason == nil; !keeps[i] {
				why = *x.end.reason
			}
			c.add(x.id, x.at, x.end.status, x.end.dlr, why)
			cost[i] = x.end.deliveredCost
			if x.end.http != nil {
				calls = append(calls, &change{http: x.end.http})
			}
		}
		b.Queue(sqlEnd, c.ids, c.at, c.text[0], c.text[1], c.text[2], keeps, cost, w.owner, w.cdrs())
		if calls != nil {
			return w.queue(b, changeHTTP, calls)
		}
	case changeLog:
		again := make([]bool, len(cs))
		for i, x := range cs {
			e := x.log
			c.add(x.id, x.at, e.ConnID, e.DestAddr, e.SourceAddr, e.Route, e.Pool, e.SmscMsgID, e.Status, e.DLRStatus, e.Reason)
			again[i] = x.again
		}
		b.Queue(sqlLog, c.ids, c.at, c.text[0], c.text[1], c.text[2], c.text[3], c.text[4], c.text[5], c.text[6], c.text[7], c.text[8], again, w.cdrs())
	case changeKeep:
		mo, mine, esm, bodies := make([]bool, len(cs)), make([]bool, len(cs)), make([]int16, len(cs)), make([][]byte, len(cs))
		for i, x := range cs {
			d := x.deliver
			c.add(x.id, d.EnqueuedAt, d.key, d.TargetConnID, d.MSISDN, d.SourceAddr, d.DestAddr)
			mo[i], mine[i], esm[i], bodies[i] = d.isMO(), x.mine, int16(d.ESMClass), bytesOf(d.PDUBody)
		}
		b.Queue(sqlKeep, c.text[0], c.text[1], mo, c.at, c.text[2], c.text[3], c.text[4], esm, bodies, mine, w.owner)
	case changeLetGo:
		keys := make([]string, len(cs))
		for i, x := range cs {
			keys[i] = x.deliver.key
		}
		b.Queue(sqlLetGo, keys, w.owner)
	case changeKept:
		keys := make([]string, len(cs))
		for i, x := range cs {
			keys[i] = x.deliver.key
		}
		b.Queue(sqlKept, keys).Query(func(rows pgx.Rows) error {
			gone, seen := map[string]bool{}, map[string]bool{}
			var key string
			if _, err := pgx.ForEachRow(rows, []any{&key}, func() error { gone[key] = true; return nil }); err != nil {
				return err
			}
			for _, x := range cs {
				// Of two for the same one, one has removed it.
				x.no = !gone[x.deliver.key] && !x.again || seen[x.deliver.key]
				seen[x.deliver.key] = true
			}
			return nil
		})
	case changeHTTP:
		// The last one of each: a statement cannot change a row twice.
		last := map[msgUUID]*queuedCallback{}
		for _, x := range cs {
			last[x.http.id] = x.http
		}
		queued, attempts, msg, payload := make([]time.Time, 0, len(cs)), make([]int32, 0, len(cs)), make([]*msgUUID, 0, len(cs)), make([][]byte, 0, len(cs))
		for id, h := range last {
			c.add(id, h.due, targetOf(h.URL), h.URL)
			var of *msgUUID
			if u, ok := parseMsgID(h.GwMsgID); ok {
				of = &u
			}
			queued, attempts, msg, payload = append(queued, h.Queued), append(attempts, int32(h.Attempts)), append(msg, of), append(payload, bytesOf(h.Payload))
		}
		b.Queue(sqlHTTP, c.ids, c.text[0], c.at, queued, attempts, c.text[1], msg, payload)
	case changeHTTPDone:
		b.Queue(sqlHTTPDone, ids())
	case changeCallback:
		last := map[msgUUID]*MessageLogEntry{}
		since := time.Now()
		for _, x := range cs {
			last[x.id] = x.log
			if t := idTime(x.id); t.Before(since) {
				since = t
			}
		}
		for id, e := range last {
			c.add(id, since, e.Callback, e.CallbackReason)
		}
		b.Queue(sqlCallback, c.ids, c.text[0], c.text[1], since)
	}
	return nil
}

// queueClients stores the client of each number that new messages go to, in the
// transaction that accepts them: an MO that follows one finds it.
func (w *writer) queueClients(b *pgx.Batch, accepted []*change) {
	last := map[string]*change{} // the changes come from several shards, so not in order
	for _, x := range accepted {
		if x.p.MSISDN == "" || x.p.ConnID == restAccount { // the REST API gets no MO
			continue
		}
		n := pgText(x.p.MSISDN)
		if o := last[n]; o == nil || bytes.Compare(o.id[:], x.id[:]) < 0 {
			last[n] = x
		}
	}
	if len(last) == 0 {
		return
	}
	numbers := slices.Sorted(maps.Keys(last)) // all transactions lock them in the same order
	accounts := make([]string, len(numbers))
	for i, n := range numbers {
		accounts[i] = pgText(last[n].p.ConnID)
	}
	b.Queue(sqlClientOf, numbers, accounts)
}
