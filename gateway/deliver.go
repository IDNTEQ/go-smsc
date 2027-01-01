package gateway

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// A client session that is slow, or frozen with its connection still up, may
// delay what was sent to it and nothing else. So
//
//   - a session has at most sessionWindow deliver_sm without an answer, and
//     what finds no room goes to another session of the client or to the store;
//   - the worker of a southbound connection waits handover for room and the answer.
//     After that the receipt is in the store, the SMSC gets its answer and the
//     worker goes on;
//   - what a session has not answered after answerWait, or when it ends, goes
//     from the store to a session that has room.

const (
	// sessionWindow is how many receipts and MO one client session can have
	// without an answer. Each waits a round trip: 100 and 20 ms are 5,000 per
	// second.
	sessionWindow = 100
	// directWindow of them can come straight from a pool. The rest is for what
	// waits in the store, which would never get out next to a busy pool.
	directWindow = 80
	// answerWait is how long a client has for its deliver_sm_resp.
	answerWait = 10 * time.Second
	// handover is how long a worker of a southbound connection waits for room and
	// that answer before it stores the message instead. 100 workers and 20 ms: one
	// connection passes on 5,000 per second whatever the clients do.
	handover = 20 * time.Millisecond
	// probeAnyway is when a session that stopped answering is tried again
	// although nothing came from it.
	probeAnyway = time.Minute
)

var (
	errNoReceiver = errors.New("the client has no session that can receive")
	errNoRoom     = errors.New("no session of the client has room")
	errNoAnswer   = errors.New("deliver_sm_resp timeout")
	errSessionEnd = errors.New("the session ended before the deliver_sm_resp")
)

// deliverNack is a negative deliver_sm_resp.
type deliverNack struct{ status uint32 }

func (e *deliverNack) Error() string { return "deliver_sm NACKed: " + FormatError(e.status) }

// sentDeliver is a deliver_sm that waits for its answer.
type sentDeliver struct {
	seq    uint32
	result chan error // gets one value: nil when the client took it
	late   func()     // the client took it after answerWait
	timer  *time.Timer
}

// unanswered is the deliver_sm a session has not answered.
type unanswered struct {
	mu   sync.Mutex
	sent map[uint32]*sentDeliver
	late map[uint32]func() // not answered in time; the answer may still come
	// stalled is when an answer was last missing, zero after an answer in time.
	// Until then the session gets one deliver_sm at a time, and only after a
	// sign of life.
	stalled time.Time
	ended   bool
}

// roomLocked reports whether the session can get one more deliver_sm.
func (c *Connection) roomLocked(direct bool) bool {
	u := &c.unanswered
	switch {
	case u.ended:
		return false
	case !u.stalled.IsZero():
		return len(u.sent) == 0 && (c.LastActivity().After(u.stalled) || time.Since(u.stalled) > probeAnyway)
	case direct:
		return len(u.sent) < directWindow
	default:
		return len(u.sent) < sessionWindow
	}
}

func (c *Connection) hasRoom() bool {
	c.unanswered.mu.Lock()
	defer c.unanswered.mu.Unlock()
	return c.roomLocked(false)
}

// expect makes room for a deliver_sm and waits for its answer from now on, nil
// if there is none.
func (c *Connection) expect(direct bool, wait time.Duration, late func()) *sentDeliver {
	u := &c.unanswered
	u.mu.Lock()
	defer u.mu.Unlock()
	if !c.roomLocked(direct) {
		return nil
	}
	d := &sentDeliver{seq: c.seqNum.Add(1), result: make(chan error, 1), late: late}
	if u.sent == nil {
		u.sent, u.late = map[uint32]*sentDeliver{}, map[uint32]func(){}
	}
	u.sent[d.seq] = d
	d.timer = time.AfterFunc(wait, func() { c.missed(d) })
	return d
}

// missed ends the wait for an answer.
func (c *Connection) missed(d *sentDeliver) {
	u := &c.unanswered
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.sent[d.seq] != d {
		return
	}
	delete(u.sent, d.seq)
	if d.late != nil && len(u.late) < sessionWindow {
		u.late[d.seq] = d.late
	}
	if u.stalled.IsZero() {
		c.logger.Warn("the client does not answer deliver_sm: it gets one at a time until it does", zap.Int("unanswered", len(u.sent)+1))
	}
	u.stalled = time.Now()
	d.result <- errNoAnswer
}

// answered takes a deliver_sm_resp.
func (c *Connection) answered(seq, status uint32) {
	u := &c.unanswered
	u.mu.Lock()
	if d := u.sent[seq]; d != nil {
		delete(u.sent, seq)
		d.timer.Stop()
		u.stalled = time.Time{}
		if status == smpp.StatusOK {
			d.result <- nil
		} else {
			d.result <- &deliverNack{status}
		}
		u.mu.Unlock()
		return
	}
	late := u.late[seq]
	delete(u.late, seq)
	if late != nil && len(u.late) == 0 && len(u.sent) == 0 {
		u.stalled = time.Time{} // it has caught up
	}
	u.mu.Unlock()
	if late != nil && status == smpp.StatusOK {
		late()
	}
}

// endDelivers ends every wait: the connection is closed, or a write failed.
func (c *Connection) endDelivers() {
	u := &c.unanswered
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ended = true
	for _, d := range u.sent {
		d.timer.Stop()
		d.result <- errSessionEnd
	}
	u.sent, u.late = nil, nil
}

// deliver sends a deliver_sm to a session of a client that has room, in turn.
// It does not wait, not even for the write: the result comes later. late is
// called when the client takes the message after the result was errNoAnswer.
func (s *Server) deliver(connID string, body []byte, direct bool, late func()) (*sentDeliver, error) {
	c, d, err := s.expect(connID, direct, late)
	if err != nil {
		return nil, err
	}
	go func() {
		pdu := &smpp.PDU{CommandID: smpp.CmdDeliverSM, CommandStatus: smpp.StatusOK, SequenceNumber: d.seq, Body: body}
		if err := c.WritePDU(pdu); err != nil { // it closed the connection
			c.endDelivers()
		}
	}()
	return d, nil
}

func (s *Server) expect(connID string, direct bool, late func()) (*Connection, *sentDeliver, error) {
	s.connMu.Lock() // choosing takes the turn
	defer s.connMu.Unlock()
	list := s.conns[connID]
	n, err := s.next[connID], errNoReceiver
	for i := range uint64(len(list)) {
		c := list[(n+i)%uint64(len(list))]
		if !c.receives() {
			continue
		}
		if d := c.expect(direct, s.answerWait, late); d != nil {
			s.next[connID] = n + i + 1
			return c, d, nil
		}
		err = errNoRoom
	}
	return nil, nil, err
}

// DeliverToConn sends a deliver_sm to a client and waits for its answer, 10
// seconds at most. It returns the sequence number, and an error when no session
// of the client has room, the client refuses the message or does not answer.
func (s *Server) DeliverToConn(connID string, body []byte) (uint32, error) {
	d, err := s.deliver(connID, body, false, nil)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", connID, err)
	}
	return d.seq, <-d.result
}

// follow counts the stored messages whose answer from the client is awaited.
type follow struct {
	mu   sync.Mutex
	n    int
	none chan struct{} // closed when n is 0
}

func (f *follow) begin() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n++; f.n == 1 {
		f.none = make(chan struct{})
	}
}

func (f *follow) end() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n--; f.n == 0 {
		close(f.none)
	}
}

// idle returns a channel that is closed when no answer is awaited.
func (f *follow) idle() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n == 0 {
		done := make(chan struct{})
		close(done)
		return done
	}
	return f.none
}

// sendNorth passes a receipt or MO on to a client. It returns nil as soon as
// the client or the store has the message; an error means that neither has it.
// A message the client has not answered within wait is stored. then is called
// once with the result unless there is an error, maybe after the return.
//
// A receipt goes to the client that submitted the message and to no other. An
// MO (mo) goes to another one when its own has been away for longer than
// GW_RECONNECT_GRACE_SEC, or when it has none (connID is ""). One without a
// client of its own stays so in the store: if the first one does not answer, any
// other may have it.
func (r *Router) sendNorth(connID, id string, pd *PendingDeliver, mo bool, wait time.Duration, then func(delivered bool)) error {
	pd.TargetConnID, pd.EnqueuedAt = connID, time.Now()
	stored := &storedDeliver{key: retryKey(id, pd), PendingDeliver: *pd}
	var kept atomic.Bool
	late := func() {
		if kept.Load() {
			go r.dropDelivered(stored)
		}
	}
	d, err := r.server.deliver(connID, pd.PDUBody, true, late)
	// Room comes back with every answer: a burst need not go through the store.
	start := time.Now()
	for errors.Is(err, errNoRoom) && time.Since(start) < min(wait, handover) {
		time.Sleep(time.Millisecond)
		d, err = r.server.deliver(connID, pd.PDUBody, true, late)
	}
	if mo && errors.Is(err, errNoReceiver) {
		if r.mayGoToAny(connID) {
			d, err = r.server.deliver(r.server.RoundRobinConnID(), pd.PDUBody, true, late)
		}
	}
	answered := false
	if err == nil {
		t := time.NewTimer(wait - time.Since(start))
		defer t.Stop()
		select {
		case err = <-d.result:
			answered = true
		case <-t.C:
		}
		if answered && err == nil {
			then(true)
			return nil
		}
	}

	q := &r.redelivery
	waiting := d != nil && !answered // the session has it, without an answer
	if waiting {
		q.claim(stored.key)
	}
	if keepErr := r.keep(id, pd); keepErr != nil {
		if !waiting {
			return keepErr
		}
		q.release(stored.key)
		if err := <-d.result; err != nil { // nowhere else to put it
			return keepErr
		}
		then(true)
		return nil
	}
	if !waiting {
		if errors.Is(err, errNoRoom) {
			q.leftOver(connID)
		} else if !errors.Is(err, errNoReceiver) && !isNack(err) {
			q.pokeSoon()
		}
		then(false)
		return nil
	}
	kept.Store(true)
	r.answers.begin()
	go func() {
		defer r.answers.end()
		err := <-d.result
		r.settle(connID, stored, err)
		then(err == nil)
	}()
	return nil
}

func (r *Router) keep(id string, pd *PendingDeliver) error {
	if r.store == nil {
		return errNotKept
	}
	if err := r.store.EnqueueRetry(id, pd); err != nil {
		return fmt.Errorf("%w: %w", errNotKept, err)
	}
	return nil
}

func isNack(err error) bool {
	var nack *deliverNack
	return errors.As(err, &nack)
}

func (r *Router) dropDelivered(d *storedDeliver) {
	if err := r.store.DropDeliver(d); err != nil {
		r.logger.Error("cannot remove a delivered receipt from the store", zap.Error(err))
	}
}

// settle ends the wait for the answer to a stored message: the client has it, or
// it stays in the store for the next pass.
func (r *Router) settle(client string, d *storedDeliver, err error) {
	q := &r.redelivery
	if err == nil {
		r.dropDelivered(d)
	}
	q.release(d.key)
	switch {
	case err == nil:
		if q.takeLeftOver(client) {
			q.pokeSoon()
		}
	case !isNack(err):
		q.pokeSoon() // maybe another session takes it
	}
}
