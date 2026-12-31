package gateway

import (
	"errors"
	"slices"
	"sort"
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

// maxSubmitInProgress bounds how long a held receipt waits on for a submit
// in progress (SubmitRaw waits 30 s for the SMSC's response at most, longer for
// a pool with response_after_delivery: see allowSubmitTime).
const maxSubmitInProgress = 35 * time.Second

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
	// Submits on their way south (SubmitRaw running), by handset address:
	// a held failure receipt for that address may be one of theirs.
	inflight map[string]int
	// maxInProgress is maxSubmitInProgress or more.
	maxInProgress time.Duration
}

// allowSubmitTime: a submit may wait this long for its response.
func (e *earlyReceipts) allowSubmitTime(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.maxInProgress = max(e.maxInProgress, d+5*time.Second)
}

func newEarlyReceipts() *earlyReceipts {
	return &earlyReceipts{byID: make(map[string]*earlyReceipt), recording: make(map[string]struct{}),
		inflight: make(map[string]int), maxInProgress: maxSubmitInProgress}
}

// submitSouth sends a submit south. Until the caller calls release (after it
// recorded the outcome: forwarded, or the refusal registered), the handset
// address counts as in flight; once the SMSC accepted the submit, its SMSC id
// counts as recording until correlate. Either way a receipt that overtakes
// the response is not taken for a refused submit to the same handset.
// It also returns the delivery path the submit took (stage metrics).
func (r *Router) submitSouth(sub Submitter, dest string, body []byte, sending func()) (*smpp.SubmitResponse, string, func(), error) {
	r.early.mu.Lock()
	r.early.inflight[dest]++
	r.early.mu.Unlock()
	release := func() {
		r.early.mu.Lock()
		if n := r.early.inflight[dest]; n <= 1 {
			delete(r.early.inflight, dest)
		} else {
			r.early.inflight[dest] = n - 1
		}
		r.early.mu.Unlock()
	}
	var resp *smpp.SubmitResponse
	var err error
	path := PathSMPP
	if sending == nil {
		sending = func() {}
	}
	if _, waits := sub.(reserver); !waits {
		sending()
	}
	switch s := sub.(type) {
	case reserver:
		path = s.Path()
		var send func([]byte) (*smpp.SubmitResponse, error)
		if send, err = s.Reserve(); err == nil {
			sending()
			resp, err = send(body)
		}
	case pathSubmitter:
		resp, path, err = s.SubmitPath(body)
	case pathed:
		path = s.Path()
		resp, err = sub.SubmitRaw(body)
	default:
		resp, err = sub.SubmitRaw(body)
	}
	if err == nil && resp.Error == nil {
		r.early.mu.Lock()
		r.early.recording[resp.MessageID] = struct{}{}
		r.early.mu.Unlock()
	}
	return resp, path, release, err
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
	r.releaseReceipt(e, smscID, corr)
}

// maxReleasing bounds the released receipts that are on their way north at the
// same time; one more waits up to releaseWait for its turn.
const (
	maxReleasing = 1000
	releaseWait  = time.Second
)

// releaseReceipt routes a receipt that was held for its submit. The caller is
// the forward worker of the submit, and a callback can take 10 seconds to answer,
// so the receipt goes north in the background. When its turn does
// not come within releaseWait (slow clients), or the gateway stops, it waits in
// the store like one whose client is away.
func (r *Router) releaseReceipt(e *earlyReceipt, smscID string, corr *correlation) {
	if !r.beginDelivery() {
		_ = r.routeReceipt(e.d, e.start, smscID, e.status, corr, true)
		return
	}
	go func() {
		defer r.deliveries.Done()
		turn := time.NewTimer(releaseWait)
		defer turn.Stop()
		select {
		case r.releasing <- struct{}{}:
			defer func() { <-r.releasing }()
			_ = r.routeReceipt(e.d, e.start, smscID, e.status, corr, false)
		case <-turn.C:
			_ = r.routeReceipt(e.d, e.start, smscID, e.status, corr, true)
			r.redelivery.poke() // its client may well be there
		}
	}()
}

// expireEarlyReceipt ends the wait of a held receipt: it goes to a refused
// submit to its address, if one waits, or is dropped. A receipt that may
// still belong to a submit in progress (mayBeOwnLocked) waits on. Timer
// callbacks may run out of order, so a receipt ends together with every older
// held receipt (all are due, the wait is the same), oldest first, and the
// failure receipts take the refused submits oldest first.
//
// Lock order: early.mu, then rejected.mu (here and in the refusal's timer),
// so a held receipt and a refused submit are matched by one of the two
// timers, never lost between them.
func (r *Router) expireEarlyReceipt(smscID string, e *earlyReceipt) {
	if !r.beginDelivery() {
		return // the store is closing
	}
	defer r.deliveries.Done()
	r.early.mu.Lock()
	if r.early.byID[smscID] != e {
		r.early.mu.Unlock()
		return
	}
	if r.mayBeOwnLocked(smscID, e) {
		e.timer.Reset(r.earlyReceiptWait)
		r.early.mu.Unlock()
		return
	}
	// Every receipt is held for the same time, so the older ones are due
	// too; their timers have not run yet.
	due := []heldReceipt{{smscID, e}}
	for k, h := range r.early.byID {
		if h == e || h.start.After(e.start) || r.mayBeOwnLocked(k, h) {
			continue
		}
		due = append(due, heldReceipt{k, h})
	}
	sort.Slice(due, func(i, j int) bool { return due[i].e.start.Before(due[j].e.start) })
	refused := make([]*rejectedSubmit, len(due))
	for i, h := range due {
		delete(r.early.byID, h.id)
		h.e.timer.Stop()
		if h.e.status != "DELIVRD" {
			refused[i] = r.takeRejected(h.e.d.SourceAddr, h.e.d.DestAddr)
		}
	}
	r.early.mu.Unlock()
	for i, h := range due {
		if refused[i] != nil {
			r.routeRefusedReceipt(h.e, h.id, refused[i])
		} else {
			r.dropUnknownReceipt(h.e.d, h.id, h.e.status, time.Since(h.e.start))
		}
	}
}

// mayBeOwnLocked tells whether a held receipt may still belong to a submit
// the router is handling: its SMSC id is being recorded, or a submit to its
// handset is on its way south. Such a receipt waits on. Needs early.mu.
func (r *Router) mayBeOwnLocked(smscID string, e *earlyReceipt) bool {
	if time.Since(e.start) > r.earlyReceiptWait+r.early.maxInProgress {
		return false // no submit takes that long: other traffic, not its own
	}
	if _, busy := r.early.recording[smscID]; busy {
		return true
	}
	return r.early.inflight[e.d.SourceAddr] > 0 || r.early.inflight[e.d.DestAddr] > 0
}

type heldReceipt struct {
	id string
	e  *earlyReceipt
}

// refusalMatch is a refused submit whose wait ended, with the held failure
// receipt it gets (nil: none, a synthetic one is sent).
type refusalMatch struct {
	rs   *rejectedSubmit
	id   string
	held *earlyReceipt
}

// refusalExpired ends the wait of a refused submit (its timer fired). Timer
// callbacks may run out of order, so the refused submits to the same handset
// up to and including rs end together, oldest first, and take the held
// failure receipts (not DELIVRD; a refused submit was not delivered) that
// belong to them (pickRefused), oldest first, except receipts that may still
// belong to a submit in progress. A receipt of a newer refused submit is left
// for it. Nothing is returned if a held receipt's timer or an earlier
// refusal's timer took rs already.
func (r *Router) refusalExpired(rs *rejectedSubmit) []refusalMatch {
	r.early.mu.Lock()
	defer r.early.mu.Unlock()
	due, rest := r.takeRejectedThrough(rs)
	if len(due) == 0 {
		return nil
	}
	var held []heldReceipt
	for k, e := range r.early.byID {
		if e.status == "DELIVRD" || (e.d.SourceAddr != rs.destAddr && e.d.DestAddr != rs.destAddr) {
			continue
		}
		if r.mayBeOwnLocked(k, e) {
			continue
		}
		held = append(held, heldReceipt{k, e})
	}
	sort.Slice(held, func(i, j int) bool { return held[i].e.start.Before(held[j].e.start) })
	out := make([]refusalMatch, len(due))
	for i, x := range due {
		out[i].rs = x
	}
	open := append(slices.Clone(due), rest...)
	for _, h := range held {
		sender := h.e.d.DestAddr
		if h.e.d.SourceAddr != rs.destAddr {
			sender = h.e.d.SourceAddr
		}
		i := pickRefused(open, sender)
		if i < 0 {
			continue
		}
		if n := slices.Index(due, open[i]); n >= 0 {
			out[n].id, out[n].held = h.id, h.e
			delete(r.early.byID, h.id)
			h.e.timer.Stop()
		}
		open = slices.Delete(open, i, i+1)
	}
	return out
}

// routeRefusedReceipt sends a held failure receipt to the engine under the
// gateway id of the refused submit it belongs to.
func (r *Router) routeRefusedReceipt(e *earlyReceipt, smscID string, rs *rejectedSubmit) {
	r.logger.Info("receipt for a refused submit",
		zap.String("gw_msg_id", rs.gwMsgID),
		zap.String("smsc_msg_id", smscID),
		zap.String("status", e.status),
	)
	err := r.routeReceipt(e.d, e.start, smscID, e.status, &correlation{GwMsgID: rs.gwMsgID, NorthConnID: rs.connID, MSISDN: rs.destAddr}, false)
	if errors.Is(err, errNotKept) {
		return // the record stays
	}
	if err != nil { // e.g. too long with the gateway's id
		r.sendFinalReceipt(rs.msg, rs.receipt())
		return
	}
	r.endDelivery(rs.gwMsgID)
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
