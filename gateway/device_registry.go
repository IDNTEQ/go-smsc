package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coder/websocket"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// Receipt err values for MTs that got no answer from the device.
const (
	errDeviceTimeout = 998 // no sms.mt.result within the MT timeout
	errDeviceOffline = 999 // the device did not connect before the hold time ended
)

// mtEntry is one MT for a device, from submit to receipt.
type mtEntry struct {
	smscID    string
	gid       string // "g-<n>", assigned when first sent
	sm        *submitSM
	tpdu      []byte
	submitted time.Time
	timer     *time.Timer   // result timeout while sent on a live connection
	keeper    *mtKeeper     // nil: nobody stores it
	marked    bool          // stored as sent, so it may be sent
	onWire    bool          // the device may have it
	moved     int32         // the instance that gets it, when markMT is done
	told      chan struct{} // closed when keeper.sent is done; nil before the first send
}

// mtKeeper tells the router what happens to an MT. Until it goes to its device it
// is stored as not sent, so that after a crash it is sent, and not lost.
type mtKeeper struct {
	send   func() error // the MT is about to be sent; after an error it must not be
	sent   func(smscID string)
	unsent func()            // it was not sent after all: the gateway stops or the device has gone
	quiet  func(onWire bool) // it has ended, and nobody asked for a receipt
	pass   func(to int32)    // not sent: another instance has the device
}

// deviceSession is the gateway's state for one device: its live connection
// (if any), the MT in flight and the queue. It outlives a dropped connection
// for the hold time so the app can resume. Guarded by DeviceGateway.mu.
type deviceSession struct {
	id       string
	dev      *Device
	conn     *deviceConn
	inflight *mtEntry
	queue    []*mtEntry
	hold     *time.Timer
	gseq     uint64
	moTimes  []time.Time
}

func newSessionID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "s-" + hex.EncodeToString(b)
}

func (g *DeviceGateway) countMT(outcome string) {
	if g.metrics != nil && g.metrics.DeviceMTTotal != nil {
		g.metrics.DeviceMTTotal.WithLabelValues(outcome).Inc()
	}
}

func (g *DeviceGateway) countMO(outcome string) {
	if g.metrics != nil && g.metrics.DeviceMOTotal != nil {
		g.metrics.DeviceMOTotal.WithLabelValues(outcome).Inc()
	}
}

func refuse(status uint32) *smpp.SubmitResponse {
	return &smpp.SubmitResponse{Error: &smpp.StatusError{Command: "submit_sm", Status: status}}
}

// submit takes an MT submit_sm for a device. It returns at once with the
// SMSC message id, or with a refusal: ESME_RINVDSTADR (no device holds the
// number), ESME_RINVMSGLEN (more than one SMS), ESME_RINVDCS (data_coding not
// carried), ESME_RMSGQFUL (queue full), ESME_RSUBMITFAIL (malformed).
func (g *DeviceGateway) submit(body []byte, k *mtKeeper) *smpp.SubmitResponse {
	sm, err := parseSubmitSM(body)
	if err != nil {
		g.countMT("refused")
		g.logger.Warn("device MT: malformed submit_sm", zap.Error(err))
		return refuse(smpp.StatusSubmitFail)
	}
	dest := normalizeMSISDN(sm.DestAddr)
	now := time.Now()
	dev, ok := g.store.ByMSISDN(dest)
	if !ok || dev.Expired(now) {
		g.countMT("no_device")
		g.logger.Info("device MT: no device for destination", zap.String("dest", dest))
		return refuse(smpp.StatusInvDstAdr)
	}
	tpdu, err := buildSMSDeliver(sm, now)
	if err != nil {
		g.countMT("refused")
		g.logger.Info("device MT refused", zap.String("dest", dest), zap.Error(err))
		switch {
		case errors.Is(err, errMsgTooLong):
			return refuse(smpp.StatusInvMsgLen)
		case errors.Is(err, errBadDataCoding):
			return refuse(smpp.StatusInvDCS)
		}
		return refuse(smpp.StatusSubmitFail)
	}
	e := &mtEntry{smscID: g.newMsgID(), sm: sm, tpdu: tpdu, submitted: now, keeper: k, marked: k == nil}

	g.mu.Lock()
	s := g.sessionLocked(dev)
	if len(s.queue) >= g.cfg.MTQueue {
		g.mu.Unlock()
		g.countMT("queue_full")
		return refuse(smpp.StatusMsgQFull)
	}
	s.queue = append(s.queue, e)
	g.pumpLocked(s)
	g.mu.Unlock()
	g.logger.Debug("device MT queued", zap.String("device", dev.String()), zap.String("smsc_msg_id", e.smscID))
	return &smpp.SubmitResponse{MessageID: e.smscID}
}

// sessionLocked returns the device's session, creating an offline one (with
// the hold timer running) if there is none.
func (g *DeviceGateway) sessionLocked(dev *Device) *deviceSession {
	if s, ok := g.sessions[dev.ID]; ok {
		return s
	}
	s := &deviceSession{id: newSessionID(), dev: dev}
	g.sessions[dev.ID] = s
	g.armHoldLocked(s)
	return s
}

// armHoldLocked starts the hold timer of a session without a connection.
func (g *DeviceGateway) armHoldLocked(s *deviceSession) {
	if s.hold != nil {
		s.hold.Stop()
	}
	s.hold = time.AfterFunc(g.cfg.Hold, func() { g.holdExpired(s) })
}

// pumpLocked sends the next queued MT if the device is connected and idle.
func (g *DeviceGateway) pumpLocked(s *deviceSession) {
	if s.conn == nil || s.inflight != nil || len(s.queue) == 0 {
		return
	}
	e := s.queue[0]
	s.queue = s.queue[1:]
	s.inflight = e
	if e.gid == "" {
		s.gseq++
		e.gid = fmt.Sprintf("g-%d", s.gseq)
	}
	if e.marked {
		g.sendMTLocked(s, e)
		return
	}
	g.marks.Add(1)
	go func() {
		defer g.marks.Done()
		g.markMT(s.dev.ID, e)
	}()
}

// markMT stores that the MT in flight is about to be sent, and sends it.
func (g *DeviceGateway) markMT(device string, e *mtEntry) {
	for {
		err := e.keeper.send()
		g.mu.Lock()
		if g.stopped {
			g.mu.Unlock()
			if err == nil {
				e.keeper.unsent()
			}
			return
		}
		s := g.sessions[device]
		if s == nil || s.inflight != e { // it has ended meanwhile
			to := e.moved
			g.mu.Unlock()
			if to != 0 && err == nil {
				e.keeper.pass(to)
			}
			return
		}
		if err != nil { // somebody else has it, or the store closes
			s.inflight = nil
			g.pumpLocked(s)
			g.mu.Unlock()
			return
		}
		if s.conn != nil {
			e.marked = true
			g.sendMTLocked(s, e)
			g.mu.Unlock()
			return
		}
		g.mu.Unlock()

		// The device has gone: the message waits for it as one that was not sent.
		e.keeper.unsent()
		g.mu.Lock()
		s = g.sessions[device]
		back := s != nil && s.inflight == e && !g.stopped
		if back && s.conn == nil {
			s.inflight, e.gid = nil, ""
			s.queue = append([]*mtEntry{e}, s.queue...)
			back = false
		}
		to := e.moved
		g.mu.Unlock()
		if !back {
			if to != 0 {
				e.keeper.pass(to)
			}
			return
		}
	}
}

// sendMTLocked sends (or re-sends) the MT in flight and arms its timeout.
func (g *DeviceGateway) sendMTLocked(s *deviceSession, e *mtEntry) {
	if e.timer != nil {
		e.timer.Stop()
	}
	s.conn.send(msgSMSMT{Type: "sms.mt", ID: e.gid, TPDU: hex.EncodeToString(e.tpdu),
		SC: g.cfg.SCAddress, ExpiresMs: g.cfg.MTTimeout.Milliseconds()})
	e.timer = time.AfterFunc(g.cfg.MTTimeout, func() { g.mtTimeout(s, e) })
	if !e.onWire && e.keeper != nil { // it can wait for the database, and every device needs the lock
		e.told = make(chan struct{})
		g.marks.Add(1)
		go func() {
			defer g.marks.Done()
			defer close(e.told)
			e.keeper.sent(e.smscID)
		}()
	}
	e.onWire = true
}

func (g *DeviceGateway) mtTimeout(s *deviceSession, e *mtEntry) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s.inflight != e || s.conn == nil || g.stopped {
		return
	}
	s.inflight = nil
	g.logger.Info("device MT timed out", zap.String("device", s.dev.String()), zap.String("id", e.gid))
	g.settleLocked(s, e, receiptOutcome{Err: errDeviceTimeout}, "timeout")
	g.pumpLocked(s)
}

// settleLocked ends an MT: counts it and sends its receipt if one was asked for.
func (g *DeviceGateway) settleLocked(s *deviceSession, e *mtEntry, o receiptOutcome, outcome string) {
	if e.timer != nil {
		e.timer.Stop()
	}
	g.countMT(outcome)
	if g.stopped {
		return
	}
	wanted, onWire, told, done := wantsReceipt(e.sm.RegisteredDelivery, o.Delivered), e.onWire, e.told, time.Now()
	if !wanted && e.keeper == nil {
		return
	}
	g.receipts.Add(1)
	go func() {
		defer g.receipts.Done()
		if told != nil {
			<-told
		}
		if wanted {
			g.emitReceipt(e, s.dev.MSISDN, o, done)
		} else {
			e.keeper.quiet(onWire)
		}
	}()
}

// emitReceipt sends an MT's receipt to the router. It may get there before
// the router stored the MT's SMSC id; the router holds it until then.
func (g *DeviceGateway) emitReceipt(e *mtEntry, msisdn string, o receiptOutcome, done time.Time) {
	body := buildDeviceReceipt(e.smscID, msisdn, e.sm, e.submitted, done, o)
	d, err := smpp.ParseDeliver(body)
	if err != nil {
		g.logger.Error("device receipt does not parse", zap.Error(err))
		return
	}
	for g.handler != nil {
		err := g.handler(d)
		if err == nil {
			return
		}
		g.logger.Warn("device receipt not taken", zap.String("smsc_msg_id", e.smscID), zap.Error(err))
		if !errors.Is(err, errNotKept) {
			return
		}
		select { // the database is away
		case <-time.After(time.Second):
		case <-g.ctx.Done():
			return
		}
	}
}

// holdExpired ends a session whose device did not come back in time.
func (g *DeviceGateway) holdExpired(s *deviceSession) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessions[s.dev.ID] != s || s.conn != nil || g.stopped {
		return
	}
	g.endSessionLocked(s)
}

// endSessionLocked removes a session: the MT that was sent gets err 998, the others
// err 999.
func (g *DeviceGateway) endSessionLocked(s *deviceSession) {
	if g.sessions[s.dev.ID] == s {
		delete(g.sessions, s.dev.ID)
	}
	if s.hold != nil {
		s.hold.Stop()
		s.hold = nil
	}
	if e := s.inflight; e != nil {
		s.inflight = nil
		if e.onWire {
			g.settleLocked(s, e, receiptOutcome{Err: errDeviceTimeout}, "timeout")
		} else {
			g.settleLocked(s, e, receiptOutcome{Err: errDeviceOffline}, "offline")
		}
	}
	for _, e := range s.queue {
		g.settleLocked(s, e, receiptOutcome{Err: errDeviceOffline}, "offline")
	}
	s.queue = nil
}

// endDevice closes a device's connection with 4410 and ends its session.
func (g *DeviceGateway) endDevice(id, reason string) {
	g.mu.Lock()
	s, ok := g.sessions[id]
	var c *deviceConn
	if ok {
		c = s.conn
		s.conn = nil
		g.endSessionLocked(s)
	}
	g.mu.Unlock()
	if c != nil {
		c.terminate(closeRevoked, reason)
	}
	g.updateConnectedGauge()
}

// identityMismatch checks the card in hello against the token's scope.
func identityMismatch(d *Device, h *deviceMsg) string {
	if d.ICCID != "" && normalizeICCID(h.Card.ICCID) != d.ICCID {
		return "the card's ICCID does not match this token"
	}
	if d.IMSI != "" && strings.TrimSpace(h.Card.IMSI) != d.IMSI {
		return "the card's IMSI does not match this token"
	}
	return ""
}

// attach binds a connection that sent a valid hello to its device session
// and sends welcome, then any MT to (re)send. A hello resuming the current
// session keeps it (resumed: true) and re-sends the unanswered MT with the
// same id. Otherwise a new session starts: an MT sent in the old one and not
// answered gets err 998, MTs not yet sent move to the new session. An older
// live connection of the same device is closed with 4409.
func (g *DeviceGateway) attach(c *deviceConn, h *deviceMsg) (websocket.StatusCode, string) {
	g.startClaim(c.dev.ID)
	err := g.claimDevice(c)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.endClaimLocked(c.dev.ID)
	if err != nil {
		g.logger.Warn("cannot claim a device", zap.String("device", c.dev.String()), zap.Error(err))
		return claimFailed()
	}
	if g.stopped {
		return websocket.StatusGoingAway, "gateway stopping"
	}
	dev, ok := g.store.Get(c.dev.ID)
	if !ok || dev.Expired(time.Now()) {
		return closeRevoked, "token revoked or expired"
	}
	s := g.sessions[dev.ID]
	resumed := s != nil && h.Resume != nil && h.Resume.Session != "" && h.Resume.Session == s.id
	if s != nil && !resumed {
		if s.conn != nil {
			s.conn.terminate(closeReplaced, "replaced by a newer connection")
			s.conn = nil
		}
		if s.hold != nil {
			s.hold.Stop()
		}
		ns := &deviceSession{id: newSessionID(), dev: dev, queue: s.queue, moTimes: s.moTimes}
		if e := s.inflight; e != nil && e.onWire {
			g.settleLocked(s, e, receiptOutcome{Err: errDeviceTimeout}, "timeout")
		} else if e != nil { // markMT finds it in the new session
			ns.gseq, e.gid, ns.inflight = 1, "g-1", e
		}
		s.inflight = nil
		s.queue = nil
		g.sessions[dev.ID] = ns
		s = ns
	}
	if s == nil {
		s = &deviceSession{id: newSessionID(), dev: dev}
		g.sessions[dev.ID] = s
	}
	if s.conn != nil && s.conn != c {
		s.conn.terminate(closeReplaced, "replaced by a newer connection")
	}
	if s.hold != nil {
		s.hold.Stop()
		s.hold = nil
	}
	s.dev = dev
	s.conn = c
	c.sess = s
	c.dev = dev

	tunnel := g.tunnelEnabled(dev)
	w := msgWelcome{Type: "welcome", Re: h.ID, Session: s.id, Resumed: resumed, MSISDN: dev.MSISDN,
		HeartbeatS: max(1, int(g.cfg.Heartbeat.Round(time.Second)/time.Second)),
		Limits: welcomeLimits{MaxFrame: g.cfg.MaxFrame, MTTimeoutMs: g.cfg.MTTimeout.Milliseconds(),
			MTQueue: g.cfg.MTQueue, MOPerMinute: g.cfg.MOPerMinute, BIPChannels: g.cfg.BIPChannels,
			BIPWindow: g.cfg.BIPWindow, BIPChunk: g.cfg.BIPChunk, BIPBytesPerSecond: g.cfg.BIPBytesPerSecond},
		BIP: welcomeBIP{Tunnel: tunnel, Targets: []string{}}}
	if tunnel {
		w.BIP.Targets = g.targetStrings()
		w.BIP.DefaultTarget = g.defaultTarget()
	}
	c.send(w)
	if s.inflight != nil && s.inflight.marked {
		g.sendMTLocked(s, s.inflight)
	}
	g.pumpLocked(s)
	g.logger.Info("device connected", zap.String("device", dev.String()), zap.String("remote", c.remote),
		zap.String("session", s.id), zap.Bool("resumed", resumed),
		zap.String("client", h.Client.Name+" "+h.Client.Version))
	return 0, ""
}

// detach unbinds a closed connection: the session waits the hold time for a
// resume; the MT in flight stops its timeout until it is re-sent.
func (g *DeviceGateway) detach(c *deviceConn) {
	g.mu.Lock()
	s := c.sess
	if s == nil || s.conn != c {
		g.mu.Unlock()
		return
	}
	s.conn = nil
	if s.inflight != nil && s.inflight.timer != nil {
		s.inflight.timer.Stop()
	}
	if g.sessions[s.dev.ID] == s {
		g.armHoldLocked(s)
	}
	g.mu.Unlock()
	g.letGoDevice(s.dev.ID)
	g.logger.Info("device disconnected", zap.String("device", s.dev.String()), zap.String("session", s.id))
}

// mtResult takes an sms.mt.result.
func (g *DeviceGateway) mtResult(c *deviceConn, m *deviceMsg) {
	var o receiptOutcome
	switch m.Outcome {
	case "rp-ack":
		o.Delivered = true
	case "rp-error":
		if m.Cause == nil || *m.Cause < 0 || *m.Cause > 255 {
			c.sendError(m.Re, "bad_message", "rp-error needs a cause 0-255")
			return
		}
		o.Err = *m.Cause
	default:
		c.sendError(m.Re, "bad_message", "outcome must be rp-ack or rp-error")
		return
	}
	if m.Report != "" {
		if len(m.Report) > 2*maxTPDUOctets {
			c.sendError(m.Re, "too_large", "report too long")
			return
		}
		rep, err := hex.DecodeString(m.Report)
		if err != nil {
			c.sendError(m.Re, "bad_message", "report is not hex")
			return
		}
		o.Report = rep
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s := c.sess
	if !g.ownsLocked(c) || s.inflight == nil || s.inflight.gid != m.Re {
		c.sendError(m.Re, "unknown_id", "no sms.mt in flight with this id")
		return
	}
	e := s.inflight
	s.inflight = nil
	outcome := "delivered"
	if !o.Delivered {
		outcome = "failed"
	}
	detail := m.Detail
	if len(detail) > 200 {
		detail = detail[:200]
	}
	g.logger.Info("device MT result", zap.String("device", s.dev.String()), zap.String("id", e.gid),
		zap.String("outcome", m.Outcome), zap.Int("cause", o.Err), zap.Int("report_len", len(o.Report)),
		zap.String("detail", detail))
	g.settleLocked(s, e, o, outcome)
	g.pumpLocked(s)
}

// ownsLocked reports whether c is the live connection of its device's
// current session.
func (g *DeviceGateway) ownsLocked(c *deviceConn) bool {
	s := c.sess
	return s != nil && s.conn == c && g.sessions[s.dev.ID] == s
}

// maxTPDUOctets bounds a TPDU from a device (an SMS TPDU is at most 176 octets).
const maxTPDUOctets = 200

// RP-causes in sms.mo.result (TS 24.011 8.2.5.4).
const (
	rpCauseRefused    = 21 // short message transfer rejected
	rpCauseCongestion = 42
	rpCauseMalformed  = 96 // invalid mandatory information
)

// mo takes an sms.mo: an SMS-SUBMIT from the card goes north as MO deliver_sm.
func (g *DeviceGateway) mo(c *deviceConn, m *deviceMsg) {
	answer := func(cause int, outcome string) {
		g.countMO(outcome)
		if cause == 0 {
			c.send(msgMOResult{Type: "sms.mo.result", Re: m.ID, Outcome: "rp-ack"})
			return
		}
		c.send(msgMOResult{Type: "sms.mo.result", Re: m.ID, Outcome: "rp-error", Cause: cause})
	}
	if m.ID == "" {
		c.sendError("", "bad_message", "sms.mo needs an id")
		return
	}
	g.mu.Lock()
	s := c.sess
	if !g.ownsLocked(c) {
		g.mu.Unlock()
		return // replaced or revoked: the connection is closing
	}
	now := time.Now()
	cut := now.Add(-time.Minute)
	i := 0
	for i < len(s.moTimes) && s.moTimes[i].Before(cut) {
		i++
	}
	s.moTimes = s.moTimes[i:]
	over := len(s.moTimes) >= g.cfg.MOPerMinute
	if !over {
		s.moTimes = append(s.moTimes, now)
	}
	dev := s.dev
	g.mu.Unlock()
	if over {
		answer(rpCauseCongestion, "rate_limited")
		return
	}
	if len(m.TPDU) > 2*maxTPDUOctets {
		answer(rpCauseMalformed, "malformed")
		return
	}
	raw, err := hex.DecodeString(m.TPDU)
	if err != nil {
		answer(rpCauseMalformed, "malformed")
		return
	}
	sub, err := parseSMSSubmit(raw)
	if err != nil {
		g.logger.Info("device MO malformed", zap.String("device", dev.String()), zap.Error(err))
		answer(rpCauseMalformed, "malformed")
		return
	}
	d, err := smpp.ParseDeliver(buildMODeliverSM(dev.MSISDN, sub))
	if err != nil || g.handler == nil {
		answer(rpCauseRefused, "refused")
		return
	}
	g.mu.Lock()
	owns := g.ownsLocked(c)
	g.mu.Unlock()
	if !owns {
		return
	}
	if err := g.handler(d); err != nil {
		g.logger.Warn("device MO not taken", zap.String("device", dev.String()), zap.Error(err))
		answer(rpCauseRefused, "refused")
		return
	}
	g.logger.Info("device MO", zap.String("device", dev.String()), zap.String("dest", sub.DestAddr),
		zap.Int("len", len(sub.UserData)))
	answer(0, "forwarded")
}
