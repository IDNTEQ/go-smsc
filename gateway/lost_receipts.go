package gateway

import (
	"sync"
	"time"

	"go.uber.org/zap"
)

// A pool with response_after_delivery sends a receipt right behind its answer,
// and only once. If the gateway is cut off between the two, or before the
// client or the store has the receipt, nobody sends it again. So the delivery
// record stays until then (PendingSubmit.ReceiptDue). After the restart the
// receipt has lostReceiptWait to come after all; then the client gets
// one from the gateway: DELIVRD, because that is what the pool had answered.
// The message is not sent again.

const (
	// defaultLostReceiptWait is how long after a restart a receipt that was on
	// its way can still come.
	defaultLostReceiptWait = 10 * time.Second
	// receiptPatience is how long a running gateway keeps the record of a
	// receipt that does not come: some pools send none.
	receiptPatience = time.Minute
)

// lostReceipts decides between a receipt that comes after all and the one the
// gateway makes. Pools connect before RecoverDeliveries runs, so a receipt can
// be on its way north before its message is known to have lost one.
type lostReceipts struct {
	mu    sync.Mutex
	north map[string]int  // receipts on their way north, by gateway id
	ended map[string]bool // the client gets the gateway's receipt
}

// routing notes that a receipt of the message goes north now, until routed. It
// returns false if the gateway has ended the message with its own.
func (l *lostReceipts) routing(gwMsgID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended[gwMsgID] {
		return false
	}
	if l.north == nil {
		l.north = map[string]int{}
	}
	l.north[gwMsgID]++
	return true
}

func (l *lostReceipts) routed(gwMsgID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.north[gwMsgID]--; l.north[gwMsgID] == 0 {
		delete(l.north, gwMsgID)
	}
}

// end ends a message with the gateway's receipt, unless one is on its way north.
func (l *lostReceipts) end(gwMsgID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.north[gwMsgID] > 0 {
		return false
	}
	if l.ended == nil {
		l.ended = map[string]bool{}
	}
	l.ended[gwMsgID] = true
	return true
}

// endLostReceipts sends a DELIVRD receipt for each message whose own receipt
// has not come. What a stop keeps it from stays recorded for the next start.
func (r *Router) endLostReceipts(lost []*PendingSubmit) {
	slots := make(chan struct{}, recoverParallel)
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, p := range lost {
		slots <- struct{}{}
		if !r.beginDelivery() {
			return
		}
		wg.Go(func() {
			defer func() { <-slots }()
			defer r.deliveries.Done()
			for !r.lost.end(p.GwMsgID) {
				if r.Stopping() {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			// The record ends when the client or the store has the receipt.
			if due, err := r.store.DeliveryRecorded(p.GwMsgID); !due {
				if err != nil {
					r.logger.Error("cannot read a delivery record", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
				}
				return
			}
			if c, ok := r.smscCorrelation.Get(p.SmscMsgID); ok && c.GwMsgID == p.GwMsgID {
				r.smscCorrelation.Delete(p.SmscMsgID)
				_ = r.store.DeleteSubmit(p.SmscMsgID)
			}
			r.finish(p, finalReceipt{Stat: "DELIVRD", Err: "000", Done: p.DeliveredAt,
				Reason: "the next hop reported the delivery; the SMSC gateway stopped before the receipt came and made this one"})
		})
	}
}

// stopAwaitingReceipts ends the records of receipts that did not come within
// receiptPatience: after a restart nobody has to be told about those.
func (r *Router) stopAwaitingReceipts() {
	if !r.beginDelivery() {
		return
	}
	defer r.deliveries.Done()
	oldest := time.Now().Add(-receiptPatience).UnixNano()
	r.smscCorrelation.Range(func(_ string, c *correlation) bool {
		if due := c.receiptDue.Load(); due != 0 && due < oldest && !c.recovered && c.receiptDue.CompareAndSwap(due, 0) {
			r.endDelivery(c.GwMsgID)
		}
		return true
	})
}
