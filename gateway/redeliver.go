package gateway

import (
	"context"
	"errors"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// Receipts and MO that their client did not take are in the store, and
// RunRetryLoop tries them again. Each client has its own turn: one that is away
// or does not answer does not hold up what waits for the others.

// receiptWindow is how many receipts and MO of one southbound connection, or
// from the store for one client, can wait for the client's answer at the same
// time. Each waits a round trip: 100 and 20 ms are 5,000 per second.
const receiptWindow = 100

type redelivery struct {
	batch int           // messages per client and pass
	again chan struct{} // a client took a whole batch: there may be more

	mu   sync.Mutex
	busy map[string]bool // clients with a pass running
	sent map[string]bool // store keys of the entries in those passes
}

func (q *redelivery) init(batch int) {
	if batch <= 0 {
		batch = 200
	}
	q.batch, q.again = batch, make(chan struct{}, 1)
	q.busy, q.sent = map[string]bool{}, map[string]bool{}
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
		case <-r.redelivery.again:
		case <-ctx.Done():
			return
		}
		r.redeliverStored(maxAge)
	}
}

// deliverTarget is the client a stored message can go to now, "" for none. A
// receipt goes to the client that submitted the message and to no other; an MO
// goes to any when its own is away for longer than GW_RECONNECT_GRACE_SEC.
func (r *Router) deliverTarget(p *PendingDeliver) string {
	if p.TargetConnID != "" && r.server.canReceive(p.TargetConnID) {
		return p.TargetConnID
	}
	if smpp.IsDLR(p.ESMClass) {
		return ""
	}
	if at, away := r.server.DisconnectedAt(p.TargetConnID); away && time.Since(at) < r.reconnectGrace {
		return ""
	}
	return r.server.RoundRobinConnID()
}

// redeliverStored starts a pass for every client that can take something and
// has none running.
func (r *Router) redeliverStored(maxAge time.Duration) {
	if r.store == nil || r.store.PendingRetryCount() == 0 || !r.beginDelivery() {
		return
	}
	defer r.deliveries.Done()
	q := &r.redelivery
	// The clients with a pass running, as of now: the scan sees the store as it
	// is when it starts, also what such a pass delivers and removes meanwhile.
	q.mu.Lock()
	busy, sent := maps.Clone(q.busy), maps.Clone(q.sent)
	q.mu.Unlock()
	due := map[string]int{}
	target := map[*storedDeliver]string{}
	list, err := r.store.StoredDelivers(maxAge, func(d *storedDeliver) bool {
		if sent[d.key] { // an MO on its way to one client must not go to another
			return false
		}
		to := r.deliverTarget(&d.PendingDeliver)
		if to == "" || busy[to] || due[to] >= q.batch {
			return false
		}
		due[to]++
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
		q.busy[to] = true
		for _, d := range batch {
			q.sent[d.key] = true
		}
		q.mu.Unlock()
		go func() {
			defer r.deliveries.Done()
			more := r.redeliver(to, batch)
			q.mu.Lock()
			delete(q.busy, to)
			for _, d := range batch {
				delete(q.sent, d.key)
			}
			q.mu.Unlock()
			if more && len(batch) == q.batch {
				q.poke()
			}
		}()
	}
}

// redeliver sends stored messages to a client, up to receiptWindow at the same
// time, and returns whether the client keeps taking them. One that it refuses
// stays for the next pass. When the client does not answer or says that it gets
// too many, no more are started.
func (r *Router) redeliver(to string, batch []*storedDeliver) bool {
	var took, failed atomic.Bool
	var wg sync.WaitGroup
	slots := make(chan struct{}, receiptWindow)
	for _, d := range batch {
		slots <- struct{}{}
		if failed.Load() {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			if _, err := r.server.DeliverToConn(to, d.PDUBody); err != nil {
				var nack *deliverNack
				if !errors.As(err, &nack) || nack.status == smpp.StatusThrottled || nack.status == smpp.StatusMsgQFull {
					failed.Store(true)
				}
				return
			}
			if err := r.store.DropDeliver(d); err != nil {
				r.logger.Error("cannot remove a delivered receipt from the store", zap.Error(err))
			}
			took.Store(true)
		})
	}
	wg.Wait()
	return took.Load() && !failed.Load()
}
