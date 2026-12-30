package gateway

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
)

// A submit the downstream SMSC refused with a permanent status (e.g. 0x45
// after the handset or SIM rejected the message) is not resubmitted: for SIM
// OTA a resent packet is a replay and fails again. Some SMSCs then send a
// failure receipt with details, e.g. the SMS-DELIVER-REPORT of an RP-ERROR in
// a vendor TLV. That receipt carries a fresh message id, because the ESME
// never got one. The router keeps the refused submit for a short while and
// matches such a receipt to it by address; without a receipt in time, the
// engine gets a synthetic UNDELIV receipt. Refused submits to one handset from
// different senders are told apart by the receipt's other address
// (pickRefused).

type rejectedSubmit struct {
	msg        *PendingSubmit
	gwMsgID    string
	connID     string
	destAddr   string
	sourceAddr string
	status     uint32
	at         time.Time
	timer      *time.Timer
}

// errCode is the err field of a receipt for it.
func (rs *rejectedSubmit) errCode() string { return fmt.Sprintf("%03X", rs.status&0xFFF) }

// receipt is what the client gets when the SMSC sends none.
func (rs *rejectedSubmit) receipt() finalReceipt {
	return finalReceipt{Stat: "UNDELIV", Err: rs.errCode()}
}

type rejectedSubmits struct {
	mu     sync.Mutex
	byDest map[string][]*rejectedSubmit // oldest first
}

func newRejectedSubmits() *rejectedSubmits {
	return &rejectedSubmits{byDest: make(map[string][]*rejectedSubmit)}
}

// awaitRejectReceipt records a refused submit and arms the fallback.
func (r *Router) awaitRejectReceipt(p *PendingSubmit, status uint32) {
	rs := &rejectedSubmit{msg: p, gwMsgID: p.GwMsgID, connID: p.ConnID, destAddr: p.MSISDN, sourceAddr: p.SourceAddr, status: status, at: time.Now()}
	if r.rejectReceiptWait <= 0 {
		r.sendFinalReceipt(p, rs.receipt())
		return
	}
	// If the gateway stops during the wait, the receipt is sent after the next start.
	final := rs.receipt()
	_ = r.recordDelivery(&PendingSubmit{GwMsgID: p.GwMsgID, ConnID: p.ConnID, MSISDN: p.MSISDN, SourceAddr: p.SourceAddr, RawBody: p.RawBody,
		Sent: true, Final: &final})
	// The timer is set under the lock, before a receipt can take the entry.
	r.rejected.mu.Lock()
	defer r.rejected.mu.Unlock()
	rs.timer = time.AfterFunc(r.rejectReceiptWait, func() {
		if !r.beginDelivery() {
			return // the store is closing
		}
		defer r.deliveries.Done()
		for _, m := range r.refusalExpired(rs) {
			if m.held != nil {
				// The SMSC's failure receipt came under a fresh id and was held.
				r.routeRefusedReceipt(m.held, m.id, m.rs)
				continue
			}
			r.logger.Info("no receipt for a refused submit, sending a synthetic one",
				zap.String("gw_msg_id", m.rs.gwMsgID),
				zap.String("dest", m.rs.destAddr),
				zap.String("err", m.rs.errCode()),
			)
			r.sendFinalReceipt(m.rs.msg, m.rs.receipt())
		}
	})
	r.rejected.byDest[p.MSISDN] = append(r.rejected.byDest[p.MSISDN], rs)
}

// pickRefused returns the index of the refused submit in list (all to one
// handset, oldest first) that a receipt belongs to, whose address besides the
// handset's is sender; -1 for none. An SMSC can write another sender than the
// submit had, so without an exact match the oldest one takes the receipt, but
// only when all have the same sender: with several senders the receipt could go
// to the wrong client.
func pickRefused(list []*rejectedSubmit, sender string) int {
	if len(list) == 0 {
		return -1
	}
	oneSender := true
	for i, rs := range list {
		if waitKeyDigits(rs.sourceAddr) == waitKeyDigits(sender) {
			return i
		}
		oneSender = oneSender && rs.sourceAddr == list[0].sourceAddr
	}
	if oneSender {
		return 0
	}
	return -1
}

// takeRejected returns and forgets the refused submit a receipt belongs to
// (a receipt's source_addr is the original destination; destAddr is checked
// too for SMSCs that do not swap them).
func (r *Router) takeRejected(sourceAddr, destAddr string) *rejectedSubmit {
	r.rejected.mu.Lock()
	defer r.rejected.mu.Unlock()
	for _, a := range [][2]string{{sourceAddr, destAddr}, {destAddr, sourceAddr}} {
		addr, sender := a[0], a[1]
		list := r.rejected.byDest[addr]
		i := pickRefused(list, sender)
		if i < 0 {
			continue
		}
		rs := list[i]
		if len(list) == 1 {
			delete(r.rejected.byDest, addr)
		} else {
			r.rejected.byDest[addr] = slices.Concat(list[:i], list[i+1:])
		}
		if rs.timer != nil {
			rs.timer.Stop()
		}
		return rs
	}
	return nil
}

// takeRejectedThrough removes and returns the refused submits to rs's
// address up to and including rs, oldest first (none if rs is gone), and
// stops their timers. rest are the newer ones, which wait on.
func (r *Router) takeRejectedThrough(rs *rejectedSubmit) (due, rest []*rejectedSubmit) {
	r.rejected.mu.Lock()
	defer r.rejected.mu.Unlock()
	list := r.rejected.byDest[rs.destAddr]
	for i, x := range list {
		if x != rs {
			continue
		}
		due, rest = slices.Clone(list[:i+1]), slices.Clone(list[i+1:])
		if len(rest) == 0 {
			delete(r.rejected.byDest, rs.destAddr)
		} else {
			r.rejected.byDest[rs.destAddr] = rest
		}
		for _, d := range due {
			if d.timer != nil {
				d.timer.Stop()
			}
		}
		return due, rest
	}
	return nil, nil
}
