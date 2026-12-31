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

	mu      sync.Mutex
	busy    map[string]bool // clients with a pass running; true: more came for them meanwhile
	claimed map[string]bool // store keys of what a client has and has not answered
	left    map[string]bool // clients that had no room for what is stored
	soon    bool            // a poke is coming
}

func (q *redelivery) init(batch int) {
	if batch <= 0 {
		batch = 200
	}
	q.batch, q.again = batch, make(chan struct{}, 1)
	q.busy, q.claimed, q.left = map[string]bool{}, map[string]bool{}, map[string]bool{}
}

// claim takes a stored message for one session; false if one has it already.
func (q *redelivery) claim(key string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.claimed[key] {
		return false
	}
	q.claimed[key] = true
	return true
}

func (q *redelivery) release(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.claimed, key)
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

// pokeSoon starts a pass shortly. Each pass reads the whole queue, so not every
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
			if clients := r.waitingClients(); len(clients) > 0 {
				r.startPasses(maxAge, clients)
			}
		case <-ctx.Done():
			return
		}
	}
}

// deliverTarget is the client a stored message can go to now, "" for none. A
// receipt goes to the client that submitted the message and to no other; an MO
// goes to any when its own is away for longer than GW_RECONNECT_GRACE_SEC.
func (r *Router) deliverTarget(p *PendingDeliver) string {
	if p.TargetConnID != "" && r.server.canReceive(p.TargetConnID) {
		return p.TargetConnID
	}
	if smpp.IsDLR(p.ESMClass) || !r.mayGoToAny(p.TargetConnID) {
		return ""
	}
	return r.server.RoundRobinConnID()
}

// mayGoToAny reports whether the MO of a client go to any other one now: it is
// away for longer than the grace, or it is "", for an MO without a client.
func (r *Router) mayGoToAny(client string) bool {
	if r.server.canReceive(client) {
		return false
	}
	at, away := r.server.DisconnectedAt(client)
	return !away || time.Since(at) >= r.reconnectGrace
}

// waitingClients returns how much is stored that can go now, by the client it is
// stored for: receipts and MO of one that can receive and has no pass running,
// and MO that may go to any.
func (r *Router) waitingClients() map[string]int {
	stored, mo := r.store.receiptQueues()
	anyone := r.server.RoundRobinConnID() != ""
	q := &r.redelivery
	for client := range stored {
		if !r.server.canReceive(client) {
			delete(stored, client)
			if n := mo[client]; n > 0 && anyone && r.mayGoToAny(client) {
				stored[client] = n
			}
			continue
		}
		q.mu.Lock()
		if _, busy := q.busy[client]; busy {
			q.busy[client] = true
			delete(stored, client)
		}
		q.mu.Unlock()
	}
	return stored
}

// redeliverStored starts a pass for every client that can take something and
// has none running. It reads the whole queue.
func (r *Router) redeliverStored(maxAge time.Duration) { r.startPasses(maxAge, nil) }

// startPasses reads the queue until there is a batch, or all there is, for each
// of clients; to the end if that is nil.
func (r *Router) startPasses(maxAge time.Duration, clients map[string]int) {
	if r.store == nil || r.store.PendingRetryCount() == 0 || !r.beginDelivery() {
		return
	}
	defer r.deliveries.Done()
	q := &r.redelivery
	due := map[string]int{}
	target := map[*storedDeliver]string{}
	toEnd := clients == nil
	more := func() bool { return toEnd || len(clients) > 0 }
	list, err := r.store.StoredDelivers(maxAge, more, func(d *storedDeliver) bool {
		to := r.deliverTarget(&d.PendingDeliver)
		if to == "" {
			return false
		}
		if n, ok := clients[d.TargetConnID]; ok {
			if clients[d.TargetConnID] = n - 1; n <= 1 {
				delete(clients, d.TargetConnID)
			}
		}
		if due[to] >= q.batch {
			delete(clients, d.TargetConnID) // an MO for any client: they are served
			return false
		}
		q.mu.Lock()
		taken := q.claimed[d.key]
		if _, busy := q.busy[to]; busy && !taken {
			q.busy[to], taken = true, true
			delete(clients, d.TargetConnID)
		}
		q.mu.Unlock()
		if taken {
			return false
		}
		if due[to]++; due[to] == q.batch {
			delete(clients, to)
		}
		target[d] = to
		return true
	})
	if err != nil {
		r.logger.Warn("cannot read the stored receipts", zap.Error(err))
	}
	byClient := map[string][]*storedDeliver{}
	for _, d := range list {
		to := target[d]
		byClient[to] = append(byClient[to], d)
	}
	for to, batch := range byClient {
		if !r.beginDelivery() {
			return
		}
		q.mu.Lock()
		q.busy[to] = false
		q.mu.Unlock()
		go func() {
			defer r.deliveries.Done()
			more := r.redeliver(to, batch)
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
	for _, d := range batch {
		// The list can be older than an answer: look again once it is claimed.
		if !q.claim(d.key) {
			continue
		}
		if there, err := r.store.HasDeliver(d); err != nil || !there {
			q.release(d.key)
			continue
		}
		send := func() (*sentDeliver, error) {
			return r.server.deliver(to, d.PDUBody, false, func() { r.dropDelivered(d) })
		}
		sent, err := send()
		for errors.Is(err, errNoRoom) && waiting > 0 && !full.Load() && next() {
			sent, err = send()
		}
		if err != nil {
			q.release(d.key)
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
			r.settle(to, d, err)
			answered <- struct{}{}
		}()
		if full.Load() {
			break
		}
	}
	for waiting > 0 && next() {
	}
	return took.Load() && !full.Load()
}
