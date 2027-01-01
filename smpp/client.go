package smpp

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
)

// Config holds the SMPP transceiver connection parameters.
type Config struct {
	Host           string
	Port           int
	SystemID       string
	Password       string
	SystemType     string
	SourceAddr     string
	SourceAddrTON  byte
	SourceAddrNPI  byte
	EnquireLinkSec int // seconds between enquire_link requests (default 15)

	// EnquireLinkTimeout is how long an enquire_link waits for its response
	// (default 10 s). Without one the link is dead: the session ends, and its
	// pending requests get a ConnectionLost error.
	EnquireLinkTimeout time.Duration
	// WriteTimeout bounds each PDU write (default 10 s). A write that does not
	// finish in time ends the session.
	WriteTimeout time.Duration

	// TLS
	TLSEnabled            bool
	TLSInsecureSkipVerify bool

	// Bind
	BindMode         BindMode // default: BindTransceiver (zero value)
	InterfaceVersion byte     // default: 0x34 (set in NewClientWithWorkers if 0)

	// ResponseTimeout is how long Submit and SubmitRaw wait for the response
	// (default 30 s). An SMSC that answers only when the delivery has ended
	// needs more.
	ResponseTimeout time.Duration
	// OnAlert is called for each alert_notification. It must not block.
	OnAlert func(*Alert)
}

// SubmitRequest represents an SMS to submit via SMPP.
type SubmitRequest struct {
	MSISDN      string
	DestTON     byte
	DestNPI     byte
	ESMClass    byte
	ProtocolID  byte
	DataCoding  byte
	Payload     []byte // binary payload (UDH + 03.48 packet)
	RegisterDLR bool
}

// SubmitResponse contains the SMSC's response to a submit_sm.
type SubmitResponse struct {
	MessageID string
	Error     error
}

// DeliverHandler is called when a deliver_sm PDU is received (DLR or MO).
// The Deliver carries the parsed routing fields and the complete body.
// Returning nil causes an ACK (deliver_sm_resp with StatusOK).
// Returning an error causes a NACK (deliver_sm_resp with StatusSysErr),
// which prompts the SMSC to retry delivery.
type DeliverHandler func(d *Deliver) error

// QuerySMResponse contains the SMSC's response to a query_sm.
type QuerySMResponse struct {
	MessageID    string
	FinalDate    string
	MessageState byte
	ErrorCode    byte
	TLVs         TLVSet // vendor parameters, nil without any
}

// ErrResponseTimeout means that the SMSC did not answer a submit_sm in time.
var ErrResponseTimeout = errors.New("submit_sm response timeout")

// ErrNotBound means that the SMSC did not get a submit_sm: there was no bound
// connection for it, or the connection ended before the whole PDU was written.
// It can go to another SMSC without the risk of a second copy. A connection
// that ends later gives a StatusError with ConnectionLost instead.
var ErrNotBound = errors.New("not bound to SMSC")

// errTimeout: a request got no response in time.
var errTimeout = errors.New("response timeout")

// errCanceled: the caller stopped waiting for the response.
var errCanceled = errors.New("canceled")

// connectionLost answers the pending requests of a session that ended.
var connectionLost = &PDU{CommandID: CmdGenericNack, CommandStatus: StatusSysErr}

const (
	bindTimeout      = 15 * time.Second
	operationTimeout = 30 * time.Second

	// unbindGrace is how long an unbind from the SMSC waits for the answers to
	// what was sent before it. An SMSC that unbinds has little left to answer,
	// and closes the connection itself when the unbind_resp takes too long.
	unbindGrace = time.Second
)

// Client is an SMPP client (ESME) to one SMSC.
//
// Each successful Connect runs one session: a TCP connection and the
// goroutines that serve it (a reader, the deliver workers and, once bound,
// the enquire_link loop). The session owns all of them. It ends on Close, an
// unbind from the SMSC, a read or write error, a missed enquire_link_resp or
// a failed bind; then the connection is closed, its pending requests get a
// ConnectionLost error and its goroutines return. A Client can Connect again
// after its session ended.
type Client struct {
	config           Config
	handler          DeliverHandler
	deliverWorkers   int
	deliverQueueSize int
	logger           *zap.Logger

	mu                sync.Mutex // serialises Connect and Close
	sess              atomic.Pointer[session]
	seqNum            atomic.Uint32
	negotiatedVersion atomic.Uint32

	deliverQueueDepth   metric.Int64ObservableGauge
	deliverBackpressure metric.Int64Counter
}

type deliverMessage struct {
	deliver *Deliver
	seqNum  uint32 // original PDU sequence for deferred deliver_sm_resp
}

// NewClient creates a new SMPP transceiver client.
func NewClient(config Config, handler DeliverHandler, logger *zap.Logger) *Client {
	return NewClientWithWorkers(config, handler, 8, 25000, logger)
}

// NewClientWithWorkers creates a new SMPP transceiver client with configurable
// deliver handler workers and queue size.
func NewClientWithWorkers(config Config, handler DeliverHandler, deliverWorkers, deliverQueueSize int, logger *zap.Logger) *Client {
	if config.EnquireLinkSec <= 0 {
		config.EnquireLinkSec = 15
	}
	if config.EnquireLinkTimeout <= 0 {
		config.EnquireLinkTimeout = 10 * time.Second
	}
	if config.WriteTimeout <= 0 {
		config.WriteTimeout = 10 * time.Second
	}
	if config.InterfaceVersion == 0 {
		config.InterfaceVersion = 0x34
	}
	if config.ResponseTimeout <= 0 {
		config.ResponseTimeout = 30 * time.Second
	}
	if deliverWorkers <= 0 {
		deliverWorkers = 8
	}
	if deliverQueueSize <= 0 {
		deliverQueueSize = 25000
	}
	c := &Client{
		config:           config,
		handler:          handler,
		deliverWorkers:   deliverWorkers,
		deliverQueueSize: deliverQueueSize,
		logger:           logger,
	}

	meter := otel.Meter("smpp-client")
	c.deliverBackpressure, _ = meter.Int64Counter("smpp.deliver_backpressure",
		metric.WithDescription("Times deliver queue enqueue was delayed by backpressure"))
	c.deliverQueueDepth, _ = meter.Int64ObservableGauge("smpp.deliver_queue_depth",
		metric.WithDescription("Current deliver queue depth"))
	if c.deliverQueueDepth != nil {
		_, _ = meter.RegisterCallback(
			func(_ context.Context, o metric.Observer) error {
				if s := c.sess.Load(); s != nil {
					o.ObserveInt64(c.deliverQueueDepth, int64(len(s.deliverQ)))
				}
				return nil
			}, c.deliverQueueDepth)
	}

	return c
}

// nextSeq returns the next sequence number (1-based, wrapping).
func (c *Client) nextSeq() uint32 {
	return c.seqNum.Add(1)
}

// Connect dials the SMSC and binds. On any failure everything the attempt
// started is stopped before Connect returns. While a deliver handler of the
// last session runs there is no new session: Connect waits for it until ctx
// ends, and can be called again.
func (c *Client) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if old := c.sess.Load(); old != nil {
		if old.isLeaving() { // ends within unbindGrace
			select {
			case <-old.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if !old.isEnded() {
			return fmt.Errorf("already bound")
		}
		// The session ended by itself: its goroutines are gone before the next
		// one starts. A deliver handler can still be running.
		if err := old.stopped(ctx); err != nil {
			return fmt.Errorf("a deliver handler of the last session is still running: %w", err)
		}
		c.sess.Store(nil)
	}

	addr := fmt.Sprintf("%s:%d", c.config.Host, c.config.Port)
	c.logger.Info("connecting to SMSC", zap.String("addr", addr))

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var conn net.Conn
	var err error
	if c.config.TLSEnabled {
		td := &tls.Dialer{NetDialer: dialer, Config: &tls.Config{
			InsecureSkipVerify: c.config.TLSInsecureSkipVerify,
			ServerName:         c.config.Host,
		}}
		conn, err = td.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("dial SMSC at %s: %w", addr, err)
	}

	s := c.startSession(conn)
	smscID, err := s.bind(ctx)
	if err != nil {
		s.end(err)
		s.wg.Wait()
		return err
	}
	c.logger.Info("SMPP bind successful",
		zap.String("system_id", c.config.SystemID),
		zap.String("smsc_system_id", smscID),
		zap.String("bind_mode", CommandName(bindCommandID(c.config.BindMode))),
		zap.Uint32("negotiated_version", c.negotiatedVersion.Load()),
	)
	s.wg.Add(1)
	go s.enquireLinkLoop()
	c.sess.Store(s)
	return nil
}

// Close unbinds from the SMSC, ends the session and waits for its goroutines.
// Requests still waiting for a response get a ConnectionLost error. A deliver
// handler that is running finishes first, so that none runs after Close.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	s := c.sess.Swap(nil)
	if s == nil {
		return nil
	}
	if !s.isEnded() {
		c.logger.Info("unbinding from SMSC")
		// Best effort; the response is not awaited.
		_ = s.write(&PDU{CommandID: CmdUnbind, CommandStatus: StatusOK, SequenceNumber: c.nextSeq()})
	}
	s.end(errClosed)
	s.wg.Wait()
	return nil
}

// errClosed ends a session on Close.
var errClosed = errors.New("closed")

// IsBound returns whether the client is currently bound to the SMSC.
func (c *Client) IsBound() bool {
	s := c.sess.Load()
	return s != nil && !s.isEnded() && !s.isLeaving()
}

// NegotiatedVersion returns the SMPP interface version negotiated during bind.
// Returns 0 if the client has not yet bound.
func (c *Client) NegotiatedVersion() byte {
	return byte(c.negotiatedVersion.Load())
}

// call sends a request on the bound session and waits for its response:
// the matching *_resp, a generic_nack, or connectionLost when the session
// ends first. ErrNotBound and write errors mean that the request was not sent.
func (c *Client) call(commandID uint32, body []byte, tlvs TLVSet, timeout time.Duration) (*PDU, error) {
	s := c.sess.Load()
	if s == nil {
		return nil, ErrNotBound
	}
	return s.call(&PDU{CommandID: commandID, CommandStatus: StatusOK, SequenceNumber: c.nextSeq(), Body: body, TLVs: tlvs}, timeout, nil)
}

// Submit sends an SMS via SMPP submit_sm and waits for the response.
func (c *Client) Submit(req *SubmitRequest) (*SubmitResponse, error) {
	var registeredDelivery byte
	if req.RegisterDLR {
		registeredDelivery = 0x01
	}
	body := EncodeSubmitSM(
		c.config.SourceAddr,
		c.config.SourceAddrTON,
		c.config.SourceAddrNPI,
		req.MSISDN,
		req.DestTON,
		req.DestNPI,
		req.ESMClass,
		req.ProtocolID,
		req.DataCoding,
		registeredDelivery,
		req.Payload,
	)
	return c.submit(body)
}

// SubmitRaw sends a pre-built submit_sm body as-is and waits for the response.
// Unlike Submit, this does not encode the body — it forwards the raw PDU body
// byte-for-byte. Used by the SMSC Gateway to transparently proxy submit_sm
// without parsing/rebuilding the PDU.
func (c *Client) SubmitRaw(body []byte) (*SubmitResponse, error) {
	return c.submit(body)
}

// submit sends a submit_sm body. A response, a generic_nack or the end of
// the session after the request was sent is a SubmitResponse; an error means
// that the request was not sent (ErrNotBound), or ErrResponseTimeout.
func (c *Client) submit(body []byte) (*SubmitResponse, error) {
	resp, err := c.call(CmdSubmitSM, body, nil, c.config.ResponseTimeout)
	switch {
	case errors.Is(err, errTimeout):
		return nil, ErrResponseTimeout
	case errors.Is(err, ErrNotBound):
		return nil, fmt.Errorf("send submit_sm: %w", err)
	case err != nil: // the write failed: the SMSC cannot use the part it may have
		return nil, fmt.Errorf("send submit_sm: %w: %w", ErrNotBound, err)
	case resp == connectionLost:
		return &SubmitResponse{
			Error: &StatusError{Command: "submit_sm", Status: StatusSysErr, ConnectionLost: true},
		}, nil
	case resp.CommandStatus != StatusOK:
		return &SubmitResponse{
			Error: &StatusError{Command: "submit_sm", Status: resp.CommandStatus, TLVs: parseSubmitRespTLVs(resp.Body)},
		}, nil
	}
	return &SubmitResponse{MessageID: ParseSubmitSMResp(resp.Body)}, nil
}

// operation sends a request other than submit_sm and returns its response
// body, or an error for a negative response, a lost connection or a timeout.
func (c *Client) operation(commandID uint32, body []byte, tlvs TLVSet) (*PDU, error) {
	name := CommandName(commandID)
	resp, err := c.call(commandID, body, tlvs, operationTimeout)
	switch {
	case errors.Is(err, errTimeout):
		return nil, fmt.Errorf("%s response timeout", name)
	case err != nil:
		return nil, fmt.Errorf("send %s: %w", name, err)
	case resp == connectionLost:
		return nil, &StatusError{Command: name, Status: StatusSysErr, ConnectionLost: true}
	case resp.CommandStatus != StatusOK:
		return nil, &StatusError{Command: name, Status: resp.CommandStatus}
	}
	return resp, nil
}

// QuerySM sends a query_sm PDU and waits for the response.
func (c *Client) QuerySM(messageID, sourceAddr string, sourceTON, sourceNPI byte) (*QuerySMResponse, error) {
	resp, err := c.operation(CmdQuerySM, EncodeQuerySM(messageID, sourceAddr, sourceTON, sourceNPI), nil)
	if err != nil {
		return nil, err
	}
	msgID, finalDate, msgState, errCode := ParseQuerySMResp(resp.Body)
	return &QuerySMResponse{
		MessageID:    msgID,
		FinalDate:    finalDate,
		MessageState: msgState,
		ErrorCode:    errCode,
		TLVs:         queryRespTLVs(resp.Body),
	}, nil
}

// CancelSM sends a cancel_sm PDU and waits for the response.
func (c *Client) CancelSM(serviceType, messageID, sourceAddr string, sourceTON, sourceNPI byte, destAddr string, destTON, destNPI byte) error {
	_, err := c.operation(CmdCancelSM, EncodeCancelSM(serviceType, messageID, sourceAddr, sourceTON, sourceNPI, destAddr, destTON, destNPI), nil)
	return err
}

// ReplaceSM sends a replace_sm PDU and waits for the response.
func (c *Client) ReplaceSM(messageID, sourceAddr string, sourceTON, sourceNPI byte,
	scheduleDeliveryTime, validityPeriod string,
	registeredDelivery, dataCoding byte, shortMessage []byte) error {

	smLength := byte(len(shortMessage))
	body := EncodeReplaceSM(messageID, sourceAddr, sourceTON, sourceNPI,
		scheduleDeliveryTime, validityPeriod,
		registeredDelivery, dataCoding, smLength, shortMessage)
	_, err := c.operation(CmdReplaceSM, body, nil)
	return err
}

// BroadcastSMResponse contains the SMSC's response to a broadcast_sm.
type BroadcastSMResponse struct {
	MessageID string
}

// BroadcastSM sends a broadcast_sm PDU and waits for the response.
// The caller must populate the tlvs parameter with required TLVs
// (broadcast_area_identifier, broadcast_content_type, broadcast_rep_num,
// broadcast_frequency_interval).
func (c *Client) BroadcastSM(serviceType string, sourceTON, sourceNPI byte,
	sourceAddr, messageID string, priorityFlag byte,
	scheduleDeliveryTime, validityPeriod string,
	replaceIfPresent, dataCoding, smDefaultMsgID byte,
	tlvs TLVSet) (*BroadcastSMResponse, error) {

	body := EncodeBroadcastSM(serviceType, sourceTON, sourceNPI,
		sourceAddr, messageID, priorityFlag,
		scheduleDeliveryTime, validityPeriod,
		replaceIfPresent, dataCoding, smDefaultMsgID)
	resp, err := c.operation(CmdBroadcastSM, body, tlvs)
	if err != nil {
		return nil, err
	}
	return &BroadcastSMResponse{MessageID: ParseBroadcastSMResp(resp.Body)}, nil
}

// QueryBroadcastSMResponse contains the SMSC's response to a query_broadcast_sm.
type QueryBroadcastSMResponse struct {
	MessageID    string
	MessageState byte
}

// QueryBroadcastSM sends a query_broadcast_sm PDU and waits for the response.
func (c *Client) QueryBroadcastSM(messageID string, sourceTON, sourceNPI byte, sourceAddr string) (*QueryBroadcastSMResponse, error) {
	resp, err := c.operation(CmdQueryBroadcastSM, EncodeQueryBroadcastSM(messageID, sourceTON, sourceNPI, sourceAddr), nil)
	if err != nil {
		return nil, err
	}
	msgID, msgState := ParseQueryBroadcastSMResp(resp.Body)
	return &QueryBroadcastSMResponse{
		MessageID:    msgID,
		MessageState: msgState,
	}, nil
}

// CancelBroadcastSM sends a cancel_broadcast_sm PDU and waits for the response.
func (c *Client) CancelBroadcastSM(serviceType, messageID string, sourceTON, sourceNPI byte, sourceAddr string) error {
	_, err := c.operation(CmdCancelBroadcastSM, EncodeCancelBroadcastSM(serviceType, messageID, sourceTON, sourceNPI, sourceAddr), nil)
	return err
}

// session is one TCP connection to the SMSC and everything that serves it.
// end stops it; wg counts its goroutines.
type session struct {
	congestion atomic.Pointer[congestion] // of the last response that had it

	c    *Client
	conn net.Conn
	log  *zap.Logger

	writeMu sync.Mutex

	done    chan struct{} // closed by end
	endOnce sync.Once
	wg      sync.WaitGroup
	gone    chan struct{} // closed when wg is done; made by stopped

	pendingMu sync.Mutex
	pending   map[uint32]chan *PDU
	ended     bool // under pendingMu: no new requests
	leaving   bool // under pendingMu: the SMSC unbinds; no new requests, the sent ones may still be answered

	deliverQ      chan deliverMessage
	backpressured atomic.Bool // the reader waits for room in deliverQ
}

// startSession starts the reader and the deliver workers on conn.
func (c *Client) startSession(conn net.Conn) *session {
	s := &session{
		c:        c,
		conn:     conn,
		log:      c.logger,
		done:     make(chan struct{}),
		pending:  make(map[uint32]chan *PDU),
		deliverQ: make(chan deliverMessage, c.deliverQueueSize),
	}
	s.wg.Add(1 + c.deliverWorkers)
	go s.readLoop()
	for range c.deliverWorkers {
		go s.deliverWorker()
	}
	return s
}

// bind sends the bind request and waits for a positive response.
func (s *session) bind(ctx context.Context) (string, error) {
	cfg := s.c.config
	cmdID := bindCommandID(cfg.BindMode)
	name := CommandName(cmdID)
	body := EncodeBind(cfg.BindMode, cfg.SystemID, cfg.Password, cfg.SystemType, cfg.InterfaceVersion)
	resp, err := s.call(&PDU{CommandID: cmdID, CommandStatus: StatusOK, SequenceNumber: s.c.nextSeq(), Body: body}, bindTimeout, ctx.Done())
	switch {
	case errors.Is(err, errTimeout):
		return "", fmt.Errorf("%s response timeout", name)
	case errors.Is(err, errCanceled):
		return "", ctx.Err()
	case err != nil:
		return "", fmt.Errorf("send %s: %w", name, err)
	case resp == connectionLost:
		return "", fmt.Errorf("%s: connection lost", name)
	case resp.CommandStatus != StatusOK:
		return "", fmt.Errorf("%s failed with status 0x%08X", name, resp.CommandStatus)
	}
	smscID, tlvs := ParseBindResp(bindRespCommandID(cfg.BindMode), resp.Body)
	version := cfg.InterfaceVersion
	if tlvs != nil {
		if v, ok := tlvs.GetUint8(TagSCInterfaceVersion); ok {
			version = v
		}
	}
	s.c.negotiatedVersion.Store(uint32(version))
	return smscID, nil
}

// call sends req and waits up to timeout for its response. cancel (may be
// nil) aborts the wait.
func (s *session) call(req *PDU, timeout time.Duration, cancel <-chan struct{}) (*PDU, error) {
	ch, ok := s.register(req.SequenceNumber)
	if !ok {
		return nil, ErrNotBound
	}
	if err := s.write(req); err != nil {
		s.unregister(req.SequenceNumber)
		return nil, err
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case resp := <-ch:
		return resp, nil
	case <-t.C:
		s.unregister(req.SequenceNumber)
		return nil, errTimeout
	case <-cancel:
		s.unregister(req.SequenceNumber)
		return nil, errCanceled
	}
}

// register adds a pending request; false once the session has ended.
func (s *session) register(seq uint32) (chan *PDU, bool) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.ended || s.leaving {
		return nil, false
	}
	ch := make(chan *PDU, 1)
	s.pending[seq] = ch
	return ch, true
}

func (s *session) unregister(seq uint32) chan *PDU {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	ch := s.pending[seq]
	delete(s.pending, seq)
	return ch
}

// stopped waits until the goroutines of an ended session have returned, or
// for ctx. The caller holds the client's mu.
func (s *session) stopped(ctx context.Context) error {
	if s.gone == nil {
		s.gone = make(chan struct{})
		go func() {
			s.wg.Wait()
			close(s.gone)
		}()
	}
	select {
	case <-s.gone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// leave answers an unbind from the SMSC and ends the session. A request that
// crossed the unbind can still get its answer, so it waits for those first:
// without one nobody knows whether the SMSC took the message.
func (s *session) leave(seq uint32) {
	defer s.wg.Done()
	deadline := time.NewTimer(unbindGrace)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for waiting := true; waiting && s.waiting() > 0; {
		select {
		case <-tick.C:
		case <-deadline.C:
			waiting = false
		case <-s.done:
			return
		}
	}
	_ = s.write(&PDU{CommandID: CmdUnbindResp, CommandStatus: StatusOK, SequenceNumber: seq})
	s.end(errors.New("unbound by the SMSC"))
}

// waiting returns the number of requests without a response.
func (s *session) waiting() int {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	return len(s.pending)
}

// isLeaving reports whether the SMSC has unbound the session.
func (s *session) isLeaving() bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	return s.leaving
}

// isEnded reports whether end was called.
func (s *session) isEnded() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// end stops the session: the goroutines return, the connection is closed and
// every pending request gets connectionLost. It does not wait; the owner
// waits on wg. Only the first reason is logged.
func (s *session) end(reason error) {
	s.endOnce.Do(func() {
		if reason != errClosed {
			s.log.Warn("SMPP session ended", zap.Error(reason))
		}
		close(s.done)
		_ = s.conn.Close()
		s.pendingMu.Lock()
		s.ended = true
		for seq, ch := range s.pending {
			ch <- connectionLost
			delete(s.pending, seq)
		}
		s.pendingMu.Unlock()
	})
}

// write sends one PDU within the write timeout. A failed write ends the
// session: part of the PDU may be on the wire.
func (s *session) write(pdu *PDU) error {
	data := EncodePDU(pdu)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.isEnded() {
		return ErrNotBound
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(s.c.config.WriteTimeout))
	if _, err := s.conn.Write(data); err != nil {
		s.end(fmt.Errorf("write %s: %w", CommandName(pdu.CommandID), err))
		return err
	}
	return nil
}

// readLoop reads PDUs until the connection fails or the session ends.
func (s *session) readLoop() {
	defer s.wg.Done()
	header := make([]byte, pduHeaderLen)
	for {
		if _, err := io.ReadFull(s.conn, header); err != nil {
			s.end(fmt.Errorf("read: %w", err))
			return
		}
		cmdLen := binary.BigEndian.Uint32(header[0:4])
		if cmdLen < pduHeaderLen || cmdLen > MaxPDULength {
			s.end(fmt.Errorf("invalid command_length %d", cmdLen))
			return
		}
		full := make([]byte, cmdLen)
		copy(full, header)
		if _, err := io.ReadFull(s.conn, full[pduHeaderLen:]); err != nil {
			s.end(fmt.Errorf("read: %w", err))
			return
		}
		pdu, err := DecodePDU(full)
		if err != nil {
			s.log.Error("failed to decode PDU", zap.Error(err))
			continue
		}
		s.dispatch(pdu)
	}
}

// dispatch handles one PDU from the SMSC.
func (s *session) dispatch(pdu *PDU) {
	switch pdu.CommandID {
	case CmdBindTransceiverResp, CmdBindTransmitterResp, CmdBindReceiverResp,
		CmdSubmitSMResp, CmdUnbindResp, CmdEnquireLinkResp,
		CmdQuerySMResp, CmdCancelSMResp, CmdReplaceSMResp,
		CmdDataSMResp, CmdSubmitMultiResp,
		CmdBroadcastSMResp, CmdQueryBroadcastSMResp, CmdCancelBroadcastSMResp,
		CmdGenericNack:
		// The response to a request: a generic_nack answers the request
		// with its sequence number, like a negative *_resp.
		s.noteCongestion(pdu)
		if ch := s.unregister(pdu.SequenceNumber); ch != nil {
			if pdu.CommandID == CmdGenericNack && pdu.CommandStatus == StatusOK {
				pdu.CommandStatus = StatusSysErr // a generic_nack is never a success
			}
			ch <- pdu
		} else if pdu.CommandID != CmdUnbindResp {
			s.log.Warn("received response for unknown sequence",
				zap.String("command", CommandName(pdu.CommandID)),
				zap.Uint32("sequence", pdu.SequenceNumber),
				zap.Uint32("status", pdu.CommandStatus),
			)
		}

	case CmdDeliverSM:
		// Queued for the handler. The deliver_sm_resp is sent after the
		// handler returned, so what it stored is durable before the ACK.
		d, err := ParseDeliver(append([]byte(nil), pdu.Body...))
		if err != nil {
			s.log.Warn("malformed deliver_sm, NACKing", zap.Uint32("seq", pdu.SequenceNumber), zap.Error(err))
			_ = s.write(EncodeDeliverSMRespWithStatus(pdu.SequenceNumber, StatusSysErr))
			return
		}
		s.enqueueDeliver(deliverMessage{deliver: d, seqNum: pdu.SequenceNumber})

	case CmdAlertNotification:
		a, err := ParseAlert(pdu.Body)
		if err != nil {
			s.log.Warn("malformed alert_notification", zap.Error(err))
			return
		}
		if s.c.config.OnAlert != nil {
			s.c.config.OnAlert(a)
		}

	case CmdEnquireLink:
		_ = s.write(&PDU{CommandID: CmdEnquireLinkResp, CommandStatus: StatusOK, SequenceNumber: pdu.SequenceNumber})

	case CmdUnbind:
		s.pendingMu.Lock()
		again := s.leaving
		s.leaving = true
		s.pendingMu.Unlock()
		if !again {
			s.wg.Add(1)
			go s.leave(pdu.SequenceNumber)
		}

	default:
		if pdu.CommandID&CmdGenericNack != 0 {
			s.log.Warn("unhandled response",
				zap.Uint32("command_id", pdu.CommandID),
				zap.Uint32("sequence", pdu.SequenceNumber),
			)
			return
		}
		// An unknown or unsupported request: SMPP 3.4 section 3.3.
		s.log.Warn("unsupported request, answering with generic_nack",
			zap.Uint32("command_id", pdu.CommandID),
			zap.Uint32("sequence", pdu.SequenceNumber),
		)
		_ = s.write(&PDU{CommandID: CmdGenericNack, CommandStatus: StatusInvCmdID, SequenceNumber: pdu.SequenceNumber})
	}
}

// NoCongestionState: the SMSC does not say how full it is.
const NoCongestionState = -1

// congestion is what the SMSC last said about its load.
type congestion struct {
	state int
	at    time.Time
}

// noteCongestion keeps the congestion_state of a response. An SMSC that leaves it
// out of an enquire_link_resp cannot be asked, so for the rest of the session it
// counts as one that does not report it: who stops sending at a high value would
// never learn that it is over.
func (s *session) noteCongestion(pdu *PDU) {
	if last := s.congestion.Load(); last != nil && last.state == NoCongestionState {
		return
	}
	if pdu.CommandID == CmdEnquireLinkResp && pdu.CommandStatus != StatusOK {
		return
	}
	state := NoCongestionState
	switch pdu.CommandID {
	case CmdSubmitSMResp:
		if state = parseSubmitRespTLVs(pdu.Body).CongestionState(); state < 0 {
			return
		}
	case CmdEnquireLinkResp:
		if t, err := DecodeTLVs(pdu.Body); err == nil {
			state = t.CongestionState()
		}
	default:
		return
	}
	s.congestion.Store(&congestion{state: state, at: time.Now()})
}

// Congestion returns the last congestion_state of the SMSC, 0 to 100 and
// 90 for nearly congested, and when it came. It is NoCongestionState if the SMSC
// does not report it in answers to enquire_link, and the time is zero as long as nothing is known.
func (c *Client) Congestion() (state int, at time.Time) {
	if s := c.sess.Load(); s != nil {
		if g := s.congestion.Load(); g != nil {
			return g.state, g.at
		}
	}
	return NoCongestionState, time.Time{}
}

// EnquireLink sends an enquire_link and waits for the answer, which also brings
// the congestion_state. timeout is for the answer: a link that takes no data
// holds it up longer, until WriteTimeout.
func (c *Client) EnquireLink(timeout time.Duration) error {
	resp, err := c.call(CmdEnquireLink, nil, nil, timeout)
	switch {
	case err != nil:
		return err
	case resp == connectionLost:
		return ErrNotBound
	case resp.CommandStatus != StatusOK:
		return &StatusError{Command: "enquire_link", Status: resp.CommandStatus}
	}
	return nil
}

// enquireLinkLoop sends an enquire_link every EnquireLinkSec. Without a
// response within EnquireLinkTimeout the link is dead and the session ends,
// unless this side stopped reading because its deliver queue is full.
func (s *session) enquireLinkLoop() {
	defer s.wg.Done()
	cfg := s.c.config
	ticker := time.NewTicker(time.Duration(cfg.EnquireLinkSec) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
		_, err := s.call(&PDU{CommandID: CmdEnquireLink, CommandStatus: StatusOK, SequenceNumber: s.c.nextSeq()},
			cfg.EnquireLinkTimeout, s.done)
		switch {
		case errors.Is(err, errTimeout):
			if s.backpressured.Load() {
				continue
			}
			s.end(fmt.Errorf("no enquire_link_resp within %s", cfg.EnquireLinkTimeout))
			return
		case err != nil:
			return // the session ended
		}
	}
}

// deliverWorker runs the handler for queued deliver_sm and answers each.
func (s *session) deliverWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.done:
			return
		case msg := <-s.deliverQ:
			var handlerErr error
			if s.c.handler != nil {
				handlerErr = s.c.handler(msg.deliver)
			}
			status := StatusOK
			if handlerErr != nil {
				status = StatusSysErr
				s.log.Warn("deliver handler failed, NACKing SMSC",
					zap.Uint32("seq", msg.seqNum),
					zap.Error(handlerErr),
				)
			}
			_ = s.write(EncodeDeliverSMRespWithStatus(msg.seqNum, status))
		}
	}
}

// enqueueDeliver queues a deliver_sm for the workers. When the queue is full
// the reader waits: TCP backpressure makes the SMSC slow down, and nothing
// is dropped. A deliver_sm not answered when the session ends is sent again
// by the SMSC.
func (s *session) enqueueDeliver(msg deliverMessage) {
	select {
	case <-s.done:
		return
	case s.deliverQ <- msg:
		return
	default:
	}

	if s.c.deliverBackpressure != nil {
		s.c.deliverBackpressure.Add(context.Background(), 1)
	}
	s.log.Warn("deliver queue full, blocking until space available",
		zap.Int("queue_len", len(s.deliverQ)),
		zap.Int("queue_cap", cap(s.deliverQ)),
	)
	s.backpressured.Store(true)
	defer s.backpressured.Store(false)
	select {
	case <-s.done:
	case s.deliverQ <- msg:
	}
}
