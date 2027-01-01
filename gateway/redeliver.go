package gateway

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// Receipts and MO that their client did not take are in the store, and
// RunRetryLoop tries them again. Each client has its own turn: one that is away
// or does not answer does not hold up what waits for the others.

// passPatience is how long a pass waits for the next answer of its client. What
// has none by then is waited for in the background (settle).
const passPatience = time.Second

type redelivery struct {
	batch int           // messages per client and pass
	again chan struct{} // there may be more to send now

	mu   sync.Mutex
	busy map[string]bool // clients with a pass running; true: more came for them meanwhile
	left map[string]bool // clients that had no room for what is stored
	soon bool            // a poke is coming
}

func (q *redelivery) init(batch int) {
	if batch <= 0 {
		batch = 200
	}
	q.batch, q.again = batch, make(chan struct{}, 1)
	q.busy, q.left = map[string]bool{}, map[string]bool{}
}

// letGo puts stored messages that nobody has now back for the next pass, of any
// instance.
func (r *Router) letGo(list []*storedDeliver) {
	for _, d := range list {
		r.store.LetGoDeliver(d, func() {})
	}
}

// leftOver notes that a client has something stored because it had no room.
func (q *redelivery) leftOver(client string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.left[client] = true
}

// takeLeftOver reports whether there was such a note, and removes it: a pass
// follows.
func (q *redelivery) takeLeftOver(client string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	left := q.left[client]
	delete(q.left, client)
	return left
}

// pokeSoon starts a pass shortly. Each pass reads the store, so not every
// answer can start one.
func (q *redelivery) pokeSoon() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.soon {
		return
	}
	q.soon = true
	time.AfterFunc(200*time.Millisecond, func() {
		q.mu.Lock()
		q.soon = false
		q.mu.Unlock()
		q.poke()
	})
}

// poke starts the next pass now instead of at the next interval.
func (q *redelivery) poke() {
	select {
	case q.again <- struct{}{}:
	default:
	}
}

// RunRetryLoop tries the stored receipts and MO again every interval, and at
// once while a client takes them.
func (r *Router) RunRetryLoop(ctx context.Context, interval, maxAge time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			r.redeliverStored(maxAge)
		case <-r.redelivery.again:
			r.startPasses()
		case <-ctx.Done():
			return
		}
	}
}

// mayGoToAny reports whether the MO of a client go to any other one now: it is
// away for longer than the grace, or it is "", for an MO without a client.
func (r *Router) mayGoToAny(client string) bool {
	if r.server.canReceive(client) || r.server.receivesElsewhere(client) {
		return false
	}
	at, away := r.server.DisconnectedAt(client)
	return !away || time.Since(at) >= r.reconnectGrace
}

// redeliverStored removes what is too old and starts a pass for every client
// that can take something and has none running.
func (r *Router) redeliverStored(maxAge time.Duration) {
	if r.store == nil {
		return
	}
	if err := r.store.ExpireDelivers(maxAge); err != nil {
		r.logger.Warn("cannot remove old receipts", zap.Error(err))
	}
	r.startPasses()
}

// startPasses starts a pass for each client that can take something that is
// stored and has none running. A receipt goes to the client that submitted the
// message and to no other; an MO goes to any when its own is away for longer
// than GW_RECONNECT_GRACE_SEC.
func (r *Router) startPasses() {
	if r.store == nil || !r.beginDelivery() {
		return
	}
	defer r.deliveries.Done()
	stored, mo := r.store.receiptQueues()
	from := map[string][]string{} // accounts whose messages a client gets, by client
	for account := range stored {
		if r.server.canReceive(account) {
			from[account] = append(from[account], account)
		}
	}
	for account := range mo {
		if r.mayGoToAny(account) {
			if to := r.server.RoundRobinConnID(); to != "" {
				from[to] = append(from[to], account)
			}
		}
	}
	q := &r.redelivery
	for to, accounts := range from {
		q.mu.Lock()
		_, busy := q.busy[to]
		q.busy[to] = busy // true: more came for it meanwhile
		q.mu.Unlock()
		if busy {
			continue
		}
		if !r.beginDelivery() {
			return
		}
		go func() {
			defer r.deliveries.Done()
			batch := r.claimStored(to, accounts)
			more := len(batch) > 0 && r.redeliver(to, batch)
			q.mu.Lock()
			missed := q.busy[to]
			delete(q.busy, to)
			q.mu.Unlock()
			if missed {
				q.pokeSoon()
			}
			if more && len(batch) == q.batch {
				q.poke()
			}
		}()
	}
}

// claimStored takes the next messages of the accounts for a client.
func (r *Router) claimStored(to string, accounts []string) []*storedDeliver {
	var batch []*storedDeliver
	for _, account := range accounts {
		if len(batch) >= r.redelivery.batch {
			break
		}
		list, err := r.store.ClaimDelivers(account, account != to, r.redelivery.batch-len(batch))
		batch = append(batch, list...)
		if err != nil {
			r.logger.Warn("cannot read the stored receipts", zap.Error(err))
			break
		}
	}
	return batch
}

// redeliver sends stored messages to a client as its sessions have room, and
// returns whether the client keeps taking them. One that it refuses stays for
// the next pass. When the client says that it gets too many, or has no room for
// passPatience, no more are sent.
func (r *Router) redeliver(to string, batch []*storedDeliver) bool {
	q := &r.redelivery
	var took, full atomic.Bool
	waiting, answered := 0, make(chan struct{}, len(batch))
	patience := time.NewTimer(passPatience)
	defer patience.Stop()
	next := func() bool { // waits for an answer
		patience.Reset(passPatience)
		select {
		case <-answered:
			waiting--
			return true
		case <-patience.C:
			return false
		}
	}
	for i, d := range batch {
		if full.Load() {
			r.letGo(batch[i:])
			break
		}
		send := func() (*sentDeliver, error) {
			return r.server.deliver(to, d.PDUBody, false, func() { go r.dropDelivered(d) })
		}
		sent, err := send()
		for errors.Is(err, errNoRoom) && waiting > 0 && !full.Load() && next() {
			sent, err = send()
		}
		if err != nil {
			r.letGo(batch[i:])
			q.leftOver(to)
			break
		}
		waiting++
		r.answers.begin()
		go func() {
			defer r.answers.end()
			err := <-sent.result
			var nack *deliverNack
			if err == nil {
				took.Store(true)
			} else if errors.As(err, &nack) && (nack.status == smpp.StatusThrottled || nack.status == smpp.StatusMsgQFull) {
				full.Store(true)
			}
			answered <- struct{}{} // its session has room again; the store can be slower
			r.settle(to, d, err)
		}()
	}
	for waiting > 0 && next() {
	}
	return took.Load() && !full.Load()
}
