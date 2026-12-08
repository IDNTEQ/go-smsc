package gateway

import (
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// A receipt can reach the router before the router stored the SMSC id of its
// submit. An SMSC that delivers at once writes the receipt right behind the
// submit_sm_resp; the SMPP client hands the response to the waiting forward
// goroutine and the receipt to a deliver worker, and the worker may run
// first. A device gateway receipt can follow SubmitRaw just as fast. Such a
// receipt is held under its SMSC id until the router correlates that id (then
// it is routed) or until the wait ends (then it is dropped as unknown).

// maxEarlyReceipts bounds the receipts held at once; beyond it a receipt with
// an unknown id is dropped at once.
const maxEarlyReceipts = 10000

type earlyReceipt struct {
	d      *smpp.Deliver
	status string // receipt stat
	start  time.Time
	timer  *time.Timer
}

type earlyReceipts struct {
	mu   sync.Mutex // also orders correlate against holdReceipt
	byID map[string]*earlyReceipt
}

func newEarlyReceipts() *earlyReceipts {
	return &earlyReceipts{byID: make(map[string]*earlyReceipt)}
}

// holdReceipt holds a receipt whose SMSC id is not correlated. It returns
// the correlation instead if the id was stored meanwhile.
func (r *Router) holdReceipt(d *smpp.Deliver, smscID, status string, start time.Time) *correlation {
	r.early.mu.Lock()
	defer r.early.mu.Unlock()
	if corr, ok := r.smscCorrelation.Get(smscID); ok {
		return corr
	}
	_, dup := r.early.byID[smscID]
	if dup || len(r.early.byID) >= maxEarlyReceipts {
		r.dropUnknownReceipt(d, smscID, status, 0)
		return nil
	}
	e := &earlyReceipt{d: d, status: status, start: start}
	e.timer = time.AfterFunc(r.earlyReceiptWait, func() { r.expireEarlyReceipt(smscID, e) })
	r.early.byID[smscID] = e
	r.metrics.DLRHeldTotal.Inc()
	r.logger.Debug("receipt ahead of its submit, held", zap.String("smsc_msg_id", smscID))
	return nil
}

// correlate publishes an SMSC id -> gateway id correlation and routes a
// receipt that was held for it.
func (r *Router) correlate(smscID string, corr *correlation) {
	r.early.mu.Lock()
	r.smscCorrelation.Set(smscID, corr)
	e := r.early.byID[smscID]
	if e != nil {
		delete(r.early.byID, smscID)
		e.timer.Stop()
	}
	r.early.mu.Unlock()
	if e == nil {
		return
	}
	r.logger.Info("held receipt released",
		zap.String("gw_msg_id", corr.GwMsgID),
		zap.String("smsc_msg_id", smscID),
		zap.Duration("held", time.Since(e.start)),
	)
	r.routeReceipt(e.d, e.start, smscID, e.status, corr)
}

func (r *Router) expireEarlyReceipt(smscID string, e *earlyReceipt) {
	r.early.mu.Lock()
	if r.early.byID[smscID] != e {
		r.early.mu.Unlock()
		return
	}
	delete(r.early.byID, smscID)
	r.early.mu.Unlock()
	r.dropUnknownReceipt(e.d, smscID, e.status, time.Since(e.start))
}

func (r *Router) dropUnknownReceipt(d *smpp.Deliver, smscID, status string, held time.Duration) {
	r.logger.Warn("receipt for an unknown message id, dropped",
		zap.String("smsc_msg_id", smscID),
		zap.String("status", status),
		zap.String("source", d.SourceAddr),
		zap.String("dest", d.DestAddr),
		zap.Duration("held", held),
	)
	r.metrics.DLRTotal.WithLabelValues(status, "false").Inc()
}
