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
// receipt has lostReceiptWait to come after all; then the client gets an
// UNKNOWN one. The message is not sent again.

const (
	// defaultLostReceiptWait is how long after a restart a receipt that was on
	// its way can still come.
	defaultLostReceiptWait = 10 * time.Second
	// receiptPatience is how long a running gateway keeps the record of a
	// receipt that does not come: some pools send none.
	receiptPatience = time.Minute
)

// lostReceipt is a message whose receipt was on its way at the last stop.
type lostReceipt struct {
	p    *PendingSubmit
	corr *correlation
}

// endLostReceipts sends an UNKNOWN receipt for each message whose own receipt
// has not come. What a stop keeps it from stays recorded for the next start.
func (r *Router) endLostReceipts(lost []lostReceipt) {
	slots := make(chan struct{}, recoverParallel)
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, l := range lost {
		slots <- struct{}{}
		if !r.beginDelivery() {
			return
		}
		wg.Go(func() {
			defer func() { <-slots }()
			defer r.deliveries.Done()
			if !l.corr.settled.CompareAndSwap(false, true) {
				return // it came
			}
			if c, ok := r.smscCorrelation.Get(l.p.SmscMsgID); ok && c == l.corr {
				r.smscCorrelation.Delete(l.p.SmscMsgID)
				if err := r.store.DeleteSubmit(l.p.SmscMsgID); err != nil {
					r.logger.Error("cannot delete a submit record", zap.String("gw_msg_id", l.p.GwMsgID), zap.Error(err))
				}
			}
			r.giveUp(l.p, "UNKNOWN", nil, "the next hop reported the delivery, but the SMSC gateway stopped before the receipt came")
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
