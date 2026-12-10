package gateway

import (
	"fmt"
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
// engine gets a synthetic UNDELIV receipt.

type rejectedSubmit struct {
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

type rejectedSubmits struct {
	mu     sync.Mutex
	byDest map[string][]*rejectedSubmit // oldest first
}

func newRejectedSubmits() *rejectedSubmits {
	return &rejectedSubmits{byDest: make(map[string][]*rejectedSubmit)}
}

// awaitRejectReceipt records a refused submit and arms the fallback.
func (r *Router) awaitRejectReceipt(gwMsgID, connID, destAddr, sourceAddr string, status uint32) {
	rs := &rejectedSubmit{gwMsgID: gwMsgID, connID: connID, destAddr: destAddr, sourceAddr: sourceAddr, status: status, at: time.Now()}
	if r.rejectReceiptWait <= 0 {
		r.sendSyntheticDLRWithErr(connID, gwMsgID, destAddr, sourceAddr, rs.errCode())
		return
	}
	// If the gateway stops during the wait, the receipt is sent after the next start.
	_ = r.recordDelivery(&PendingSubmit{GwMsgID: gwMsgID, ConnID: connID, MSISDN: destAddr, SourceAddr: sourceAddr,
		Sent: true, Final: &finalReceipt{Stat: "UNDELIV", Err: rs.errCode()}})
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
			code := m.rs.errCode()
			r.logger.Info("no receipt for a refused submit, sending a synthetic one",
				zap.String("gw_msg_id", m.rs.gwMsgID),
				zap.String("dest", m.rs.destAddr),
				zap.String("err", code),
			)
			r.sendSyntheticDLRWithErr(m.rs.connID, m.rs.gwMsgID, m.rs.destAddr, m.rs.sourceAddr, code)
		}
	})
	r.rejected.byDest[destAddr] = append(r.rejected.byDest[destAddr], rs)
}

// takeRejected returns and forgets the oldest refused submit to this
// receipt's handset address (a receipt's source_addr is the original
// destination; destAddr is checked too for SMSCs that do not swap them).
func (r *Router) takeRejected(sourceAddr, destAddr string) *rejectedSubmit {
	r.rejected.mu.Lock()
	defer r.rejected.mu.Unlock()
	for _, addr := range []string{sourceAddr, destAddr} {
		list := r.rejected.byDest[addr]
		if len(list) == 0 {
			continue
		}
		rs := list[0]
		if len(list) == 1 {
			delete(r.rejected.byDest, addr)
		} else {
			r.rejected.byDest[addr] = list[1:]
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
// stops their timers.
func (r *Router) takeRejectedThrough(rs *rejectedSubmit) []*rejectedSubmit {
	r.rejected.mu.Lock()
	defer r.rejected.mu.Unlock()
	list := r.rejected.byDest[rs.destAddr]
	for i, x := range list {
		if x != rs {
			continue
		}
		due := append([]*rejectedSubmit(nil), list[:i+1]...)
		if rest := list[i+1:]; len(rest) == 0 {
			delete(r.rejected.byDest, rs.destAddr)
		} else {
			r.rejected.byDest[rs.destAddr] = rest
		}
		for _, d := range due {
			if d.timer != nil {
				d.timer.Stop()
			}
		}
		return due
	}
	return nil
}
