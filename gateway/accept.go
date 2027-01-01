package gateway

import (
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// A submit is answered when its message is stored. The reader of a session does
// not wait for that: it goes on with the next submit, and the answers of all
// that one transaction stored go out in one write.

// storedSubmit is a submit whose message is stored, or not (err).
type storedSubmit struct {
	seq   uint32
	msg   *PendingSubmit
	start time.Time
	err   error
}

// answers are the submits of a session that can be answered.
type submitAnswers struct {
	mu      sync.Mutex
	list    []storedSubmit
	running bool
}

// accept stores a message that passed every check, then answers its submit and
// sends the message on its way. c can be nil.
func (r *Router) accept(c *Connection, seqNum uint32, msg *PendingSubmit, start time.Time) {
	if r.store == nil {
		r.answerStored(c, []storedSubmit{{seqNum, msg, start, nil}})
		return
	}
	r.store.Accept(msg, func(err error) {
		s := storedSubmit{seqNum, msg, start, err}
		if c == nil {
			go r.answerStored(nil, []storedSubmit{s})
			return
		}
		a := &c.submitAnswers
		a.mu.Lock()
		defer a.mu.Unlock()
		a.list = append(a.list, s)
		if !a.running {
			a.running = true
			go r.answerSubmits(c)
		}
	})
}

// answerSubmits answers the stored submits of a session until there are none.
func (r *Router) answerSubmits(c *Connection) {
	a := &c.submitAnswers
	for {
		a.mu.Lock()
		list := a.list
		a.list = nil
		if len(list) == 0 {
			a.running = false
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
		r.answerStored(c, list)
	}
}

func (r *Router) answerStored(c *Connection, list []storedSubmit) {
	if c != nil {
		var out []byte
		load := r.loadTLVs(c)
		for _, s := range list {
			status, body := uint32(smpp.StatusOK), append(writeCStringBytes(s.msg.GwMsgID), load...)
			if s.err != nil {
				status, body = smpp.StatusSysErr, []byte{0}
			}
			out = append(out, smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdSubmitSMResp, CommandStatus: status, SequenceNumber: s.seq, Body: body})...)
		}
		_ = c.write(out) // before the message goes out: a receipt must not come first
	}
	for _, s := range list {
		if s.err != nil {
			r.metrics.SubmitTotal.WithLabelValues("store_error").Inc()
			r.metrics.Stage.count(stageFailed)
			continue
		}
		r.metrics.SubmitTotal.WithLabelValues("accepted").Inc()
		r.totalSubmits.Add(1)
		r.metrics.SubmitLatency.Observe(time.Since(s.start).Seconds())
		r.gwCorrelation.Set(s.msg.GwMsgID, newCorrelation(s.msg))
		// The *Connection is captured now so that the in-flight decrement targets
		// the right one even if the engine reconnects.
		if c != nil {
			c.InFlightAdd(1)
		}
		r.enqueueForward(forwardTask{conn: c, msg: s.msg})
	}
}

// acceptNow stores a message and waits for that.
func (r *Router) acceptNow(msg *PendingSubmit) error {
	if r.store == nil {
		return nil
	}
	res := make(chan error, 1)
	r.store.Accept(msg, func(err error) { res <- err })
	return <-res
}

func newCorrelation(p *PendingSubmit) *correlation {
	return &correlation{GwMsgID: p.GwMsgID, NorthConnID: p.ConnID, MSISDN: p.MSISDN, CallbackURL: p.CallbackURL, Reference: p.Reference, SubmittedAt: time.Now()}
}

// markSent stores that p is about to be sent. After an error it must not be.
func (r *Router) markSent(p *PendingSubmit) error {
	if r.store == nil {
		return nil
	}
	err := r.store.MarkSent(p)
	if err == nil {
		p.Sent = true
	}
	return err
}

// notOurs reports whether a message was not sent because another instance has
// it, or because this one has ended: nothing more may be done with it here.
func (r *Router) notOurs(p *PendingSubmit, err error) bool {
	if !errors.Is(err, errNotOurs) && !errors.Is(err, errStoreClosed) {
		return false
	}
	r.logger.Warn("a message was not sent", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
	return true
}

// waitSoon puts a message back into the store, to wait for its next attempt or
// for room. If the store does not take the message, it ends with failed.
func (r *Router) waitSoon(p *PendingSubmit, failed func(error)) {
	r.store.WaitSoon(p, func(err error) {
		if errors.Is(err, errStoreClosed) {
			return // it is still there, as this instance's
		}
		r.logger.Error("cannot store a message that waits", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
		go failed(err)
	})
}
