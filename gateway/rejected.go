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

type rejectedSubmits struct {
	mu     sync.Mutex
	byDest map[string][]*rejectedSubmit // oldest first
}

func newRejectedSubmits() *rejectedSubmits {
	return &rejectedSubmits{byDest: make(map[string][]*rejectedSubmit)}
}

// awaitRejectReceipt records a refused submit and arms the fallback.
func (r *Router) awaitRejectReceipt(gwMsgID, connID, destAddr, sourceAddr string, status uint32) {
	errCode := fmt.Sprintf("%03X", status&0xFFF)
	if r.rejectReceiptWait <= 0 {
		r.sendSyntheticDLRWithErr(connID, gwMsgID, destAddr, sourceAddr, errCode)
		return
	}
	rs := &rejectedSubmit{gwMsgID: gwMsgID, connID: connID, destAddr: destAddr, sourceAddr: sourceAddr, status: status, at: time.Now()}
	// The timer is set under the lock, before a receipt can take the entry.
	r.rejected.mu.Lock()
	defer r.rejected.mu.Unlock()
	rs.timer = time.AfterFunc(r.rejectReceiptWait, func() {
		if r.removeRejected(rs) {
			// The SMSC's failure receipt came under a fresh id and is held.
			if id, e := r.takeHeldFailure(destAddr); e != nil {
				r.routeRefusedReceipt(e, id, rs)
				return
			}
			r.logger.Info("no receipt for a refused submit, sending a synthetic one",
				zap.String("gw_msg_id", gwMsgID),
				zap.String("dest", destAddr),
				zap.String("err", errCode),
			)
			r.sendSyntheticDLRWithErr(connID, gwMsgID, destAddr, sourceAddr, errCode)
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

func (r *Router) removeRejected(rs *rejectedSubmit) bool {
	r.rejected.mu.Lock()
	defer r.rejected.mu.Unlock()
	list := r.rejected.byDest[rs.destAddr]
	for i, x := range list {
		if x == rs {
			list = append(list[:i], list[i+1:]...)
			if len(list) == 0 {
				delete(r.rejected.byDest, rs.destAddr)
			} else {
				r.rejected.byDest[rs.destAddr] = list
			}
			return true
		}
	}
	return false
}
