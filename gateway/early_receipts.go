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
// receipt is held under its SMSC id until the router publishes that id's
// correlation (then it is routed) or until the wait ends.
//
// A receipt for a submit the SMSC refused also has an id the router never
// learns: the engine got no SMSC id, so the SMSC sends the failure (e.g. with
// the handset's report) under a fresh one. It is held too, and matched to the
// refused submit by address when the refusal's wait ends (or when its own
// wait ends first). Matching only then keeps an early failure receipt of an
// accepted submit from being taken for a refused submit to the same address.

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
	// mu orders publishing a correlation against holding a receipt.
	mu   sync.Mutex
	byID map[string]*earlyReceipt
	// SMSC ids whose submit is being recorded (forwarded) but whose
	// correlation is not published yet; their Pebble record may already be
	// visible and must not be used.
	recording map[string]struct{}
}

func newEarlyReceipts() *earlyReceipts {
	return &earlyReceipts{byID: make(map[string]*earlyReceipt), recording: make(map[string]struct{})}
}

// unknownReceipt is called for a receipt whose SMSC id has no in-memory
// correlation. It returns the correlation from the Pebble store (crash
// recovery) or one published meanwhile; otherwise it holds the receipt and
// returns nil.
func (r *Router) unknownReceipt(d *smpp.Deliver, smscID, status string, start time.Time) *correlation {
	r.early.mu.Lock()
	defer r.early.mu.Unlock()
	if corr, ok := r.smscCorrelation.Get(smscID); ok {
		return corr
	}
	if _, busy := r.early.recording[smscID]; !busy && r.store != nil {
		if record, _ := r.store.GetSubmit(smscID); record != nil {
			return &correlation{
				GwMsgID:     record.GwMsgID,
				NorthConnID: record.NorthConnID,
				MSISDN:      record.MSISDN,
			}
		}
	}
	if _, dup := r.early.byID[smscID]; dup || len(r.early.byID) >= maxEarlyReceipts {
		r.dropUnknownReceipt(d, smscID, status, 0)
		return nil
	}
	e := &earlyReceipt{d: d, status: status, start: start}
	e.timer = time.AfterFunc(r.earlyReceiptWait, func() { r.expireEarlyReceipt(smscID, e) })
	r.early.byID[smscID] = e
	r.metrics.DLRHeldTotal.Inc()
	r.logger.Debug("receipt with an unknown id, held", zap.String("smsc_msg_id", smscID))
	return nil
}

// recording marks an SMSC id whose submit is being recorded; correlate ends it.
func (r *Router) recording(smscID string) {
	r.early.mu.Lock()
	r.early.recording[smscID] = struct{}{}
	r.early.mu.Unlock()
}

// correlate publishes an SMSC id -> gateway id correlation and routes a
// receipt that was held for it.
func (r *Router) correlate(smscID string, corr *correlation) {
	r.early.mu.Lock()
	r.smscCorrelation.Set(smscID, corr)
	delete(r.early.recording, smscID)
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

// expireEarlyReceipt ends the wait of a held receipt: it goes to a refused
// submit to its address, if one waits, or is dropped.
func (r *Router) expireEarlyReceipt(smscID string, e *earlyReceipt) {
	r.early.mu.Lock()
	if r.early.byID[smscID] != e {
		r.early.mu.Unlock()
		return
	}
	delete(r.early.byID, smscID)
	r.early.mu.Unlock()
	if e.status != "DELIVRD" {
		if rs := r.takeRejected(e.d.SourceAddr, e.d.DestAddr); rs != nil {
			r.routeRefusedReceipt(e, smscID, rs)
			return
		}
	}
	r.dropUnknownReceipt(e.d, smscID, e.status, time.Since(e.start))
}

// takeHeldFailure returns and forgets the oldest held failure receipt (not
// DELIVRD; a refused submit was not delivered) for the handset address addr.
func (r *Router) takeHeldFailure(addr string) (string, *earlyReceipt) {
	r.early.mu.Lock()
	defer r.early.mu.Unlock()
	var id string
	var oldest *earlyReceipt
	for k, e := range r.early.byID {
		if e.status == "DELIVRD" || (e.d.SourceAddr != addr && e.d.DestAddr != addr) {
			continue
		}
		if oldest == nil || e.start.Before(oldest.start) {
			id, oldest = k, e
		}
	}
	if oldest != nil {
		delete(r.early.byID, id)
		oldest.timer.Stop()
	}
	return id, oldest
}

// routeRefusedReceipt sends a held failure receipt to the engine under the
// gateway id of the refused submit it belongs to.
func (r *Router) routeRefusedReceipt(e *earlyReceipt, smscID string, rs *rejectedSubmit) {
	r.logger.Info("receipt for a refused submit",
		zap.String("gw_msg_id", rs.gwMsgID),
		zap.String("smsc_msg_id", smscID),
		zap.String("status", e.status),
	)
	r.routeReceipt(e.d, e.start, smscID, e.status, &correlation{GwMsgID: rs.gwMsgID, NorthConnID: rs.connID, MSISDN: rs.destAddr})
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
