package gateway

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// Connection represents a single northbound SMPP session from an OTA Engine.
type Connection struct {
	ID        string
	SystemID  string
	BindMode  smpp.BindMode // bind mode negotiated during bind
	conn      net.Conn
	writeMu   sync.Mutex    // one write at a time
	writeWait time.Duration // how long a write may take
	nextMu    sync.Mutex
	next      *writeGroup // PDUs for the next write, nil for none
	bound     atomic.Bool
	seqNum    atomic.Uint32
	createdAt time.Time
	logger    *zap.Logger

	submitAnswers submitAnswers // stored submits to be answered (accept.go)
	unanswered    unanswered    // deliver_sm without an answer (deliver.go)

	// Activity tracking for stale connection detection.
	lastActivity atomic.Int64 // Unix nanoseconds of last PDU received

	// Per-connection throughput tracking.
	submitCount atomic.Uint64 // total submits from this connection
	tpsWindow   atomic.Int64  // start of current 1-second window (Unix seconds)
	tpsCount    atomic.Uint64 // submits in current window

	// In-flight tracking for graceful shutdown.
	inFlight atomic.Int32

	// The load signal (load_signal.go).
	smpp50   atomic.Bool   // bound with interface_version 5.0 or higher
	queries  querySlots    // query_sm in progress
	onQuery  SubmitHandler // answers a query_sm
	loadTLVs func() []byte // for an enquire_link_resp

	// Per-connection config (nil if using global auth).
	connConfig *ConnectionConfig

	lease    int64     // its place among the sessions of the client at all instances, 0 without a store
	admitted time.Time // when it was one of them (Server.admit)
}

// SubmitHandler is called when the engine sends a submit_sm.
type SubmitHandler func(c *Connection, seqNum uint32, body []byte)

// DeliverRespHandler is called when the engine sends a deliver_sm_resp.
type DeliverRespHandler func(c *Connection, seqNum uint32, status uint32)

// BindHandler is called when an engine completes bind_transceiver.
// The server uses this to assign the stable connection ID (system_id).
type BindHandler func(c *Connection, systemID string)

// NewConnection creates a connection wrapper.
func NewConnection(id string, conn net.Conn, logger *zap.Logger) *Connection {
	c := &Connection{
		ID:        id,
		conn:      conn,
		writeWait: 10 * time.Second,
		createdAt: time.Now(),
		logger:    logger.With(zap.String("conn_id", id)),
	}
	c.lastActivity.Store(time.Now().UnixNano())
	return c
}

// BindConfig holds bind-time validation parameters passed from the server.
type BindConfig struct {
	ServerSystemID string                 // system_id to present in bind_resp
	Accounts       *ConnectionConfigStore // the clients that may bind
	// OnRefused is told about every refused bind, with the reason.
	OnRefused func(c *Connection, reason string)

	// limiter counts failed authentications per source address. An address
	// at the limit gets ESME_RBINDFAIL and its connection is closed, without
	// a check of the credentials it sent.
	limiter *authLimiter
	// onLimited is told about a bind the limiter refused.
	onLimited func(c *Connection)
	// onAuthFailed is told about a failed authentication; reached is true
	// when the address has just reached the limit with it.
	onAuthFailed func(c *Connection, reached bool)
	// admit adds the session to those of its client; errTooManyBinds when the
	// client has max_binds of them already.
	admit func(c *Connection) error
}

// ReadLoop reads PDUs from the engine and dispatches them. It blocks until
// the connection is closed or an error occurs.
func (c *Connection) ReadLoop(
	done <-chan struct{},
	bindCfg BindConfig,
	onSubmit SubmitHandler,
	onDeliverResp DeliverRespHandler,
	onBind BindHandler,
) {
	headerBuf := make([]byte, 16)
	for {
		select {
		case <-done:
			return
		default:
		}

		_, err := io.ReadFull(c.conn, headerBuf)
		if err != nil {
			if err != io.EOF {
				select {
				case <-done:
					return
				default:
				}
				c.logger.Debug("read error", zap.Error(err))
			}
			return
		}

		cmdLen := binary.BigEndian.Uint32(headerBuf[0:4])
		if cmdLen < 16 || cmdLen > smpp.MaxPDULength {
			c.logger.Error("invalid PDU command_length", zap.Uint32("length", cmdLen))
			return
		}

		fullPDU := make([]byte, cmdLen)
		copy(fullPDU, headerBuf)
		if cmdLen > 16 {
			if _, err := io.ReadFull(c.conn, fullPDU[16:]); err != nil {
				c.logger.Error("failed to read PDU body", zap.Error(err))
				return
			}
		}

		pdu, err := smpp.DecodePDU(fullPDU)
		if err != nil {
			c.logger.Error("failed to decode PDU", zap.Error(err))
			return
		}

		// Track activity for stale detection and keepalive.
		c.lastActivity.Store(time.Now().UnixNano())

		switch pdu.CommandID {
		case smpp.CmdBindTransceiver, smpp.CmdBindTransmitter, smpp.CmdBindReceiver:
			if c.handleBind(pdu, bindCfg) && onBind != nil {
				onBind(c, c.SystemID)
			}

		case smpp.CmdSubmitSM:
			if !c.bound.Load() {
				_ = c.sendResponse(smpp.CmdSubmitSMResp, smpp.StatusInvBnd, pdu.SequenceNumber, []byte{0x00})
				continue
			}
			onSubmit(c, pdu.SequenceNumber, pdu.Body)

		case smpp.CmdEnquireLink:
			var load []byte
			if c.bound.Load() && c.loadTLVs != nil {
				load = c.loadTLVs()
			}
			_ = c.sendResponse(smpp.CmdEnquireLinkResp, smpp.StatusOK, pdu.SequenceNumber, load)

		case smpp.CmdQuerySM:
			if !c.bound.Load() || c.onQuery == nil {
				_ = c.sendResponse(smpp.CmdQuerySMResp, smpp.StatusInvBnd, pdu.SequenceNumber, nil)
				continue
			}
			c.onQuery(c, pdu.SequenceNumber, pdu.Body)

		case smpp.CmdEnquireLinkResp, smpp.CmdGenericNack:
			// Answers to our own keepalives (RunEnquireLink). Activity is already
			// recorded above; a response PDU must never be answered.

		case smpp.CmdDeliverSMResp:
			onDeliverResp(c, pdu.SequenceNumber, pdu.CommandStatus)

		case smpp.CmdUnbind:
			c.queries.end()
			_ = c.sendResponse(smpp.CmdUnbindResp, smpp.StatusOK, pdu.SequenceNumber, nil)
			c.logger.Info("engine unbound")
			return

		default:
			c.logger.Warn("unhandled PDU", zap.Uint32("command_id", pdu.CommandID))
			_ = c.sendResponse(smpp.CmdGenericNack, smpp.StatusInvCmdID, pdu.SequenceNumber, nil)
		}
	}
}

// bindRespCommandID returns the appropriate bind response command ID for
// the given bind request command ID.
func bindRespCommandID(cmdID uint32) uint32 {
	switch cmdID {
	case smpp.CmdBindTransmitter:
		return smpp.CmdBindTransmitterResp
	case smpp.CmdBindReceiver:
		return smpp.CmdBindReceiverResp
	default:
		return smpp.CmdBindTransceiverResp
	}
}

// bindModeFromCommandID maps a bind request command ID to an smpp.BindMode.
func bindModeFromCommandID(cmdID uint32) smpp.BindMode {
	switch cmdID {
	case smpp.CmdBindTransmitter:
		return smpp.BindTransmitter
	case smpp.CmdBindReceiver:
		return smpp.BindReceiver
	default:
		return smpp.BindTransceiver
	}
}

// handleBind processes a bind request (transceiver, transmitter, or receiver) from the engine.
// Returns true if the bind succeeded.
func (c *Connection) handleBind(pdu *smpp.PDU, cfg BindConfig) bool {
	systemID, offset := readCString(pdu.Body, 0)
	password, offset := readCString(pdu.Body, offset)
	_, offset = readCString(pdu.Body, offset) // system_type
	var version byte                          // interface_version
	if offset < len(pdu.Body) {
		version = pdu.Body[offset]
	}

	respCmdID := bindRespCommandID(pdu.CommandID)
	if c.bound.Load() {
		_ = c.sendResponse(respCmdID, smpp.StatusAlyBnd, pdu.SequenceNumber, []byte{0x00})
		return false
	}
	ip := net.ParseIP(extractIP(c.conn.RemoteAddr().String()))
	if cfg.limiter != nil && cfg.limiter.blocked(ip, time.Now()) {
		c.logger.Debug("bind refused: too many failed binds from the address", zap.String("system_id", systemID))
		_ = c.sendResponse(respCmdID, smpp.StatusBindFail, pdu.SequenceNumber, []byte{0x00})
		if cfg.onLimited != nil {
			cfg.onLimited(c)
		}
		_ = c.Close()
		return false
	}
	refuse := func(status uint32, reason string) bool {
		_ = c.sendResponse(respCmdID, status, pdu.SequenceNumber, []byte{0x00})
		if cfg.OnRefused != nil {
			cfg.OnRefused(c, reason)
		}
		return false
	}
	// authFailed refuses a bind whose credentials are wrong and counts it
	// against the address.
	authFailed := func(status uint32, reason string) bool {
		reached := cfg.limiter != nil && cfg.limiter.failed(ip, time.Now())
		if cfg.onAuthFailed != nil {
			cfg.onAuthFailed(c, reached)
		}
		return refuse(status, reason)
	}

	c.SystemID = systemID
	c.BindMode = bindModeFromCommandID(pdu.CommandID)
	c.logger = c.logger.With(zap.String("system_id", systemID))

	connCfg, err := cfg.Accounts.Authenticate(systemID, password)
	if err != nil {
		// Wrong password, disabled account, or the account cannot be read.
		c.logger.Warn("bind rejected: authentication failed", zap.Error(err))
		return authFailed(smpp.StatusInvPaswd, err.Error())
	}
	if connCfg == nil {
		c.logger.Warn("bind rejected: no account for the system_id")
		return authFailed(smpp.StatusInvBnd, "no such account")
	}
	if remoteIP := extractIP(c.conn.RemoteAddr().String()); len(connCfg.AllowedIPs) > 0 && !slices.Contains(connCfg.AllowedIPs, remoteIP) {
		c.logger.Warn("bind rejected: IP not in whitelist", zap.String("remote_ip", remoteIP))
		return refuse(smpp.StatusInvBnd, "address "+remoteIP+" not allowed")
	}
	if mode := bindModeName(c.BindMode); len(connCfg.AllowedBindModes) > 0 && !slices.Contains(connCfg.AllowedBindModes, mode) {
		c.logger.Warn("bind rejected: bind mode not allowed", zap.String("bind_mode", mode))
		return refuse(smpp.StatusInvBnd, "bind mode "+mode+" not allowed")
	}
	c.connConfig = connCfg

	// Build bind response body: system_id C-string + optional TLVs.
	serverID := cfg.ServerSystemID
	if serverID == "" {
		serverID = "SMSCGW"
	}
	respBody := writeCStringBytes(serverID)

	// A client that binds with SMPP 5.0 is told that the gateway speaks it
	// too: sc_interface_version (0x0210). Others get a plain 3.4 response.
	if version >= 0x50 {
		tlvs := make(smpp.TLVSet)
		tlvs.SetUint8(smpp.TagSCInterfaceVersion, 0x50)
		respBody = append(respBody, tlvs.Encode()...)
	}

	// Counted against max_binds before the answer, so that two binds at the
	// same time cannot both get the last place.
	if cfg.admit != nil {
		switch err := cfg.admit(c); {
		case errors.Is(err, errTooManyBinds):
			c.logger.Warn("bind rejected: max_binds reached", zap.Int("max_binds", connCfg.MaxBinds))
			return refuse(smpp.StatusBindFail, err.Error())
		case err != nil:
			c.logger.Error("bind rejected: the session cannot be counted", zap.Error(err))
			return refuse(smpp.StatusSysErr, "the database does not answer")
		}
	}
	_ = c.sendResponse(respCmdID, smpp.StatusOK, pdu.SequenceNumber, respBody)
	c.smpp50.Store(version >= 0x50)
	c.bound.Store(true)
	return true
}

// ConnConfig returns the account of the bound client, nil before the bind.
func (c *Connection) ConnConfig() *ConnectionConfig {
	return c.connConfig
}

// bindModeName returns the human-readable name for a bind mode.
func bindModeName(mode smpp.BindMode) string {
	switch mode {
	case smpp.BindTransmitter:
		return "transmitter"
	case smpp.BindReceiver:
		return "receiver"
	default:
		return "transceiver"
	}
}

// extractIP extracts the IP address from a host:port string.
func extractIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// SendSubmitSMResp sends a submit_sm_resp back to the engine.
func (c *Connection) SendSubmitSMResp(seqNum uint32, status uint32, messageID string) error {
	body := writeCStringBytes(messageID)
	return c.sendResponse(smpp.CmdSubmitSMResp, status, seqNum, body)
}

// SendDeliverSM sends a deliver_sm to the engine and returns the sequence
// number used. Nobody waits for its answer.
func (c *Connection) SendDeliverSM(body []byte) (uint32, error) {
	seq := c.seqNum.Add(1)
	pdu := &smpp.PDU{
		CommandID:      smpp.CmdDeliverSM,
		CommandStatus:  smpp.StatusOK,
		SequenceNumber: seq,
		Body:           body,
	}
	if err := c.WritePDU(pdu); err != nil {
		return 0, err
	}
	return seq, nil
}

// writeGroup is what goes out in one write.
type writeGroup struct {
	data    []byte
	written chan struct{} // closed when err is set
	err     error
}

// WritePDU sends a PDU to the engine and returns when it is written. PDUs that
// come during a write go out together in the next one, so that the reader of the
// session, which answers each submit_sm, does not queue behind every receipt.
// An engine that does not read for writeWait loses its session: part of the PDU
// may be on the wire, and the writer must not wait for it forever.
func (c *Connection) WritePDU(pdu *smpp.PDU) error { return c.write(smpp.EncodePDU(pdu)) }

// write is WritePDU for one or more encoded PDUs.
func (c *Connection) write(data []byte) error {
	c.nextMu.Lock()
	g := c.next
	first := g == nil
	if first {
		g = &writeGroup{written: make(chan struct{})}
		c.next = g
	}
	g.data = append(g.data, data...)
	c.nextMu.Unlock()
	if !first {
		<-g.written
		return g.err
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.nextMu.Lock()
	c.next = nil // complete
	c.nextMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.writeWait))
	_, g.err = c.conn.Write(g.data)
	close(g.written)
	if g.err != nil {
		_ = c.conn.Close()
	}
	return g.err
}

// Close closes the underlying TCP connection.
func (c *Connection) Close() error {
	return c.conn.Close()
}

// receives reports whether deliver_sm may go to this session: not to a
// transmitter (SMPP 3.4 2.2).
func (c *Connection) receives() bool { return c.IsBound() && c.BindMode != smpp.BindTransmitter }

// IsBound returns whether this connection has completed bind_transceiver.
func (c *Connection) IsBound() bool {
	return c.bound.Load()
}

// LastActivity returns when the last PDU was received on this connection.
func (c *Connection) LastActivity() time.Time {
	return time.Unix(0, c.lastActivity.Load())
}

// RecordSubmit increments the per-connection submit counter and TPS tracker.
func (c *Connection) RecordSubmit() {
	c.submitCount.Add(1)

	now := time.Now().Unix()
	window := c.tpsWindow.Load()
	if now != window {
		// New second window — reset counter.
		c.tpsWindow.Store(now)
		c.tpsCount.Store(1)
	} else {
		c.tpsCount.Add(1)
	}
}

// CurrentTPS returns the number of submits in the current 1-second window.
func (c *Connection) CurrentTPS() uint64 {
	now := time.Now().Unix()
	if c.tpsWindow.Load() == now {
		return c.tpsCount.Load()
	}
	return 0
}

// TotalSubmits returns the total number of submits from this connection.
func (c *Connection) TotalSubmits() uint64 {
	return c.submitCount.Load()
}

// InFlightAdd adjusts the in-flight counter. Call with +1 before processing,
// -1 after completing a submit forward.
func (c *Connection) InFlightAdd(delta int32) {
	c.inFlight.Add(delta)
}

// InFlightCount returns the number of in-flight operations.
func (c *Connection) InFlightCount() int32 {
	return c.inFlight.Load()
}

func (c *Connection) sendResponse(cmdID, status, seqNum uint32, body []byte) error {
	pdu := &smpp.PDU{
		CommandID:      cmdID,
		CommandStatus:  status,
		SequenceNumber: seqNum,
		Body:           body,
	}
	return c.WritePDU(pdu)
}

// readCString reads a null-terminated string from data starting at offset.
// Delegates to the exported smpp.ReadCString.
func readCString(data []byte, offset int) (string, int) {
	return smpp.ReadCString(data, offset)
}

// writeCStringBytes creates a byte slice containing a null-terminated string.
// Delegates to the exported smpp.WriteCStringBytes.
func writeCStringBytes(s string) []byte {
	return smpp.WriteCStringBytes(s)
}

// ParseSubmitSMAddresses extracts source and destination addresses from a
// submit_sm body. This is the minimal parsing needed for routing; the full
// body is forwarded unmodified to the downstream SMSC.
func ParseSubmitSMAddresses(body []byte) (sourceAddr, destAddr string) {
	if len(body) == 0 {
		return "", ""
	}
	offset := 0
	// service_type (C-string)
	_, offset = readCString(body, offset)
	// source_addr_ton
	if offset >= len(body) {
		return
	}
	offset++
	// source_addr_npi
	if offset >= len(body) {
		return
	}
	offset++
	// source_addr
	sourceAddr, offset = readCString(body, offset)
	// dest_addr_ton
	if offset >= len(body) {
		return
	}
	offset++
	// dest_addr_npi
	if offset >= len(body) {
		return
	}
	offset++
	// destination_addr
	destAddr, _ = readCString(body, offset)
	return sourceAddr, destAddr
}

// RewriteSubmitSMSource replaces the source address (and TON/NPI) in a
// submit_sm body, preserving all other fields byte-for-byte. Returns the
// modified body. If the body is malformed, returns it unchanged.
//
// submit_sm body layout:
//
//	service_type(C) + source_addr_ton(1) + source_addr_npi(1) + source_addr(C) + rest...
func RewriteSubmitSMSource(body []byte, newAddr string, newTON, newNPI byte) []byte {
	if len(body) == 0 {
		return body
	}
	offset := 0

	// service_type (C-string) — preserve as-is
	_, offset = readCString(body, offset)
	if offset >= len(body) {
		return body
	}
	serviceTypeEnd := offset // byte after service_type null terminator

	// Skip source_addr_ton + source_addr_npi (2 bytes)
	if offset+2 > len(body) {
		return body
	}
	offset += 2

	// source_addr (C-string) — find the end to know what to replace
	_, offset = readCString(body, offset)
	if offset > len(body) {
		return body
	}
	sourceAddrEnd := offset // byte after source_addr null terminator

	// Build new body: service_type + new TON/NPI + new source_addr + rest
	var buf []byte
	buf = append(buf, body[:serviceTypeEnd]...) // service_type (unchanged)
	buf = append(buf, newTON, newNPI)           // new TON/NPI
	buf = append(buf, []byte(newAddr)...)       // new source_addr
	buf = append(buf, 0x00)                     // null terminator
	buf = append(buf, body[sourceAddrEnd:]...)  // dest_addr_ton + rest (unchanged)
	return buf
}

// receiptBody builds the deliver_sm of a receipt for a message. Its source is
// the message's destination and its destination the message's source, each with
// its TON and NPI (SMPP 3.4, 2.11; 5.0, 4.3.5.1).
func receiptBody(p *PendingSubmit, text []byte) []byte {
	body := BuildDeliverSMBody(p.MSISDN, p.SourceAddr, 0x04, text)
	// Both bodies start with service_type, then ton, npi and address, twice.
	if types := addressTypes(p.RawBody); types != nil {
		src := addressTypes(body)
		src[0][0], src[0][1], src[1][0], src[1][1] = types[1][0], types[1][1], types[0][0], types[0][1]
	}
	return body
}

// addressTypes returns the TON and NPI of the source and the destination of a
// submit_sm or deliver_sm body, as slices of the body; nil if it is malformed.
func addressTypes(body []byte) [][]byte {
	var out [][]byte
	offset := 0
	for range 2 {
		_, offset = readCString(body, offset) // service_type, then source_addr
		if offset+2 > len(body) {
			return nil
		}
		out = append(out, body[offset:offset+2])
		offset += 2
	}
	return out
}

// BuildDeliverSMBody constructs a deliver_sm body for forwarding.
// TODO: refactor to use smpp.TLVSet for the message_payload TLV instead of raw byte
// manipulation. This would require changing the return type or approach since
// TLVs should ideally be set on the PDU's TLVs field rather than embedded in Body.
func BuildDeliverSMBody(sourceAddr, destAddr string, esmClass byte, shortMessage []byte) []byte {
	// Estimate buffer size: addresses + fixed fields + message
	size := len(sourceAddr) + len(destAddr) + 20 + len(shortMessage)
	buf := make([]byte, 0, size)

	buf = appendCString(buf, "")         // service_type
	buf = append(buf, 0x00, 0x00)        // source_addr_ton, source_addr_npi
	buf = appendCString(buf, sourceAddr) // source_addr
	buf = append(buf, 0x01, 0x01)        // dest_addr_ton (international), dest_addr_npi (ISDN)
	buf = appendCString(buf, destAddr)   // destination_addr
	buf = append(buf, esmClass)          // esm_class
	buf = append(buf, 0x00)              // protocol_id
	buf = append(buf, 0x00)              // priority_flag
	buf = appendCString(buf, "")         // schedule_delivery_time
	buf = appendCString(buf, "")         // validity_period
	buf = append(buf, 0x00)              // registered_delivery
	buf = append(buf, 0x00)              // replace_if_present_flag
	buf = append(buf, 0x00)              // data_coding
	buf = append(buf, 0x00)              // sm_default_msg_id

	if len(shortMessage) > 254 {
		buf = append(buf, 0x00) // sm_length = 0
		// message_payload TLV (tag=0x0424)
		buf = append(buf, 0x04, 0x24)
		lenBuf := make([]byte, 2)
		binary.BigEndian.PutUint16(lenBuf, uint16(len(shortMessage)))
		buf = append(buf, lenBuf...)
		buf = append(buf, shortMessage...)
	} else {
		buf = append(buf, byte(len(shortMessage)))
		buf = append(buf, shortMessage...)
	}

	return buf
}

// BuildSubmitSMBody constructs a minimal submit_sm body from source/dest
// addresses and message text. Used by the REST API to inject messages into
// the forwarding pipeline. The source TON and NPI follow the address (see
// smpp.SourceAddress).
// TODO: refactor to use smpp.TLVSet for the message_payload TLV instead of raw byte
// manipulation. This would require changing the return type or approach since
// TLVs should ideally be set on the PDU's TLVs field rather than embedded in Body.
func BuildSubmitSMBody(sourceAddr, destAddr string, message []byte) []byte {
	size := len(sourceAddr) + len(destAddr) + 20 + len(message)
	buf := make([]byte, 0, size)

	sourceAddr, ton, npi := smpp.SourceAddress(sourceAddr)
	buf = appendCString(buf, "")         // service_type
	buf = append(buf, ton, npi)          // source_addr_ton, source_addr_npi
	buf = appendCString(buf, sourceAddr) // source_addr
	buf = append(buf, 0x01, 0x01)        // dest_addr_ton (international), dest_addr_npi (ISDN)
	buf = appendCString(buf, destAddr)   // destination_addr
	buf = append(buf, 0x00)              // esm_class
	buf = append(buf, 0x00)              // protocol_id
	buf = append(buf, 0x00)              // priority_flag
	buf = appendCString(buf, "")         // schedule_delivery_time
	buf = appendCString(buf, "")         // validity_period
	buf = append(buf, 0x01)              // registered_delivery (request DLR)
	buf = append(buf, 0x00)              // replace_if_present_flag
	buf = append(buf, 0x00)              // data_coding
	buf = append(buf, 0x00)              // sm_default_msg_id

	if len(message) > 254 {
		buf = append(buf, 0x00) // sm_length = 0
		// message_payload TLV (tag=0x0424)
		buf = append(buf, 0x04, 0x24)
		lenBuf := make([]byte, 2)
		binary.BigEndian.PutUint16(lenBuf, uint16(len(message)))
		buf = append(buf, lenBuf...)
		buf = append(buf, message...)
	} else {
		buf = append(buf, byte(len(message)))
		buf = append(buf, message...)
	}

	return buf
}

func appendCString(buf []byte, s string) []byte {
	buf = append(buf, []byte(s)...)
	buf = append(buf, 0x00)
	return buf
}

// FormatError returns an SMPP error description for common status codes.
func FormatError(status uint32) string {
	switch status {
	case smpp.StatusOK:
		return "OK"
	case smpp.StatusInvBnd:
		return "invalid bind"
	case smpp.StatusSysErr:
		return "system error"
	case smpp.StatusThrottled:
		return "throttled"
	case smpp.StatusMsgQFull:
		return "message queue full"
	case smpp.StatusSubmitFail:
		return "submit failed"
	default:
		return fmt.Sprintf("status 0x%08X", status)
	}
}
