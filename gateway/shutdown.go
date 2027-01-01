package gateway

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"go.uber.org/zap"
)

// A gateway that stops (README, "Stopping") takes no new messages, lets those
// that are with a next hop finish, and leaves the others in the store: they go
// out after the restart. Close connections and pools only after Drain.

// InProgress is the messages of one client that are with one pool: handed
// over, and without a result yet.
type InProgress struct {
	Client   string        `json:"client"`
	Pool     string        `json:"pool"`
	Messages int           `json:"messages"`
	Oldest   time.Duration `json:"oldest"`
}

// handedOver is a message that is with a pool.
type handedOver struct {
	client, pool string
	since        time.Time
}

// handing notes that p goes to its pool now; the function it returns, that the
// result is dealt with. A message that goes on to its route's next pool counts
// there.
func (r *Router) handing(p *PendingSubmit) func() {
	r.southMu.Lock()
	defer r.southMu.Unlock()
	if r.south == nil {
		r.south = map[*PendingSubmit]handedOver{}
	}
	h := handedOver{p.ConnID, p.Pool, time.Now()}
	r.south[p] = h
	return func() {
		r.southMu.Lock()
		defer r.southMu.Unlock()
		if r.south[p] == h { // else the lane of the next pool has it already
			delete(r.south, p)
		}
	}
}

// InProgress lists what is with the pools now, the longest waiting first.
func (r *Router) InProgress() []InProgress {
	type key struct{ client, pool string }
	sums := map[key]*InProgress{}
	r.southMu.Lock()
	for _, h := range r.south {
		k := key{h.client, h.pool}
		if sums[k] == nil {
			sums[k] = &InProgress{Client: h.client, Pool: h.pool}
		}
		sums[k].Messages++
		sums[k].Oldest = max(sums[k].Oldest, time.Since(h.since))
	}
	r.southMu.Unlock()
	out := make([]InProgress, 0, len(sums))
	for _, s := range sums {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b InProgress) int {
		return cmp.Or(cmp.Compare(b.Oldest, a.Oldest), cmp.Compare(a.Client, b.Client), cmp.Compare(a.Pool, b.Pool))
	})
	return out
}

// Stopping reports whether Drain has begun: new messages are refused.
func (r *Router) Stopping() bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.stopped
}

// putBack stores a message that a stop kept from being sent. It was no attempt:
// the message is due at once after the restart, with its retries and deadline.
func (r *Router) putBack(p *PendingSubmit) {
	p.NextAttempt = time.Now()
	err := errNotKept
	if r.store != nil {
		err = r.store.Wait(p)
	}
	if err != nil && !errors.Is(err, errStoreClosed) {
		r.logger.Error("cannot put a message back at the stop", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
	}
}

// StopSending makes every pool send nothing more. A message that waits for room
// in a pool's window fails there as not sent, which puts it back into the store.
func (pm *PoolManager) StopSending() {
	for _, sub := range pm.Submitters() {
		if s, ok := sub.(interface{ StopSending() }); ok {
			s.StopSending()
		}
	}
}

// receiptGrace is how long after the answer of a pool with
// response_after_delivery its receipt can still be on the way.
const receiptGrace = 3 * time.Second

// awaitReceipts waits for the receipts that come right behind the last
// answers. A protocol gateway has no store: a receipt that finds the
// connection closed does not come again, and the client would never get one.
func (r *Router) awaitReceipts(limit <-chan time.Time, enough <-chan struct{}) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		due := 0
		oldest := time.Now().Add(-receiptGrace).UnixNano()
		r.smscCorrelation.Range(func(_ string, c *correlation) bool {
			if c.receiptDue.Load() > oldest {
				due++
			}
			return true
		})
		if due == 0 {
			break
		}
		select {
		case <-tick.C:
			continue
		case <-limit:
		case <-enough:
		}
		r.logger.Warn("not waiting any longer for receipts of delivered messages", zap.Int("messages", due))
		return
	}
	// What the clients got but have not answered is stored, and would come twice.
	grace := time.NewTimer(receiptGrace)
	defer grace.Stop()
	select {
	case <-r.answers.idle():
	case <-grace.C:
	case <-limit:
	case <-enough:
	}
}

// Drain hands no more messages to the pools and waits until those with them
// have their result and the receipt that follows it, at most this long or until enough is closed. It returns
// false if some were left; it has logged which clients and pools they are for.
// The others stay in the store. Close the pools afterwards.
func (r *Router) Drain(atMost time.Duration, enough <-chan struct{}) bool {
	r.stateMu.Lock()
	r.stopped = true
	r.stateMu.Unlock()
	if r.poolManager != nil {
		r.poolManager.StopSending()
	}
	r.logger.Info("stopping: no new messages; waiting for the ones that are with a pool",
		zap.Duration("at_most", atMost), zap.Any("in_progress", r.InProgress()))
	done := make(chan struct{})
	go func() {
		r.deliveries.Wait()
		close(done)
	}()
	limit := time.NewTimer(atMost)
	defer limit.Stop()
	why := ""
	select {
	case <-done:
		r.logger.Info("nothing is with a pool any more")
		r.awaitReceipts(limit.C, enough)
		return true
	case <-limit.C:
		why = "at the limit"
	case <-enough:
		why = "at the second signal"
	}
	n := 0
	for _, w := range r.InProgress() {
		n += w.Messages
		r.logger.Warn("still in progress "+why, zap.String("client", w.Client), zap.String("pool", w.Pool),
			zap.Int("messages", w.Messages), zap.Duration("oldest", w.Oldest.Round(time.Millisecond)))
	}
	r.logger.Warn("not waiting any longer "+why+": a delivery without a result has an unknown outcome", zap.Int("messages", n))
	return false
}
