package gateway

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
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
	writeMu   sync.Mutex
	bound     bool
	seqNum    atomic.Uint32
	createdAt time.Time
	logger    *zap.Logger

	// pendingDelivers tracks outstanding deliver_sm sent to this engine,
	// keyed by sequence number. The channel is signalled when deliver_sm_resp
	// is received.
	pendingDelivers sync.Map // uint32 → chan uint32 (status code)

	// Activity tracking for stale connection detection.
	lastActivity atomic.Int64 // Unix nanoseconds of last PDU received

	// Per-connection throughput tracking.
	submitCount atomic.Uint64 // total submits from this connection
	tpsWindow   atomic.Int64  // start of current 1-second window (Unix seconds)
	tpsCount    atomic.Uint64 // submits in current window

	// In-flight tracking for graceful shutdown.
	inFlight atomic.Int32

	// Per-connection config (nil if using global auth).
	connConfig *ConnectionConfig
}

// SubmitHandler is called when the engine sends a submit_sm.
type SubmitHandler func(connID string, seqNum uint32, body []byte)

// DeliverRespHandler is called when the engine sends a deliver_sm_resp.
type DeliverRespHandler func(connID string, seqNum uint32, status uint32)

// BindHandler is called when an engine completes bind_transceiver.
// The server uses this to assign the stable connection ID (system_id).
type BindHandler func(c *Connection, systemID string)

// NewConnection creates a connection wrapper.
func NewConnection(id string, conn net.Conn, logger *zap.Logger) *Connection {
	c := &Connection{
		ID:        id,
		conn:      conn,
		createdAt: time.Now(),
		logger:    logger.With(zap.String("conn_id", id)),
	}
	c.lastActivity.Store(time.Now().UnixNano())
	return c
}

// BindConfig holds bind-time validation parameters passed from the server.
type BindConfig struct {
	Password        string                 // required password (empty = accept any)
	AllowedEngines  []string               // system_id whitelist (empty = allow all)
	ServerSystemID  string                 // system_id to present in bind_resp
	SMPPVersion     string                 // "3.4" or "5.0" — when "5.0", include sc_interface_version TLV in bind_resp
	ConnConfigStore *ConnectionConfigStore // per-connection config store (nil = disabled)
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
			if !c.bound {
				_ = c.sendResponse(smpp.CmdSubmitSMResp, smpp.StatusInvBnd, pdu.SequenceNumber, []byte{0x00})
				continue
			}
			onSubmit(c.ID, pdu.SequenceNumber, pdu.Body)

		case smpp.CmdEnquireLink:
			_ = c.sendResponse(smpp.CmdEnquireLinkResp, smpp.StatusOK, pdu.SequenceNumber, nil)

		case smpp.CmdEnquireLinkResp, smpp.CmdGenericNack:
			// Answers to our own keepalives (RunEnquireLink). Activity is already
			// recorded above; a response PDU must never be answered.

		case smpp.CmdDeliverSMResp:
			onDeliverResp(c.ID, pdu.SequenceNumber, pdu.CommandStatus)

		case smpp.CmdUnbind:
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
	password, _ := readCString(pdu.Body, offset)

	respCmdID := bindRespCommandID(pdu.CommandID)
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

	// Authenticate via per-connection config store (production path).
	if cfg.ConnConfigStore != nil {
		connCfg, err := cfg.ConnConfigStore.Authenticate(systemID, password)
		if connCfg != nil {
			// Found and authenticated — check additional restrictions.

			// IP whitelist.
			if len(connCfg.AllowedIPs) > 0 {
				remoteIP := extractIP(c.conn.RemoteAddr().String())
				allowed := false
				for _, ip := range connCfg.AllowedIPs {
					if ip == remoteIP {
						allowed = true
						break
					}
				}
				if !allowed {
					c.logger.Warn("bind rejected: IP not in whitelist",
						zap.String("remote_ip", remoteIP),
					)
					return refuse(smpp.StatusInvBnd, "address "+remoteIP+" not allowed")
				}
			}

			// Bind mode check.
			if len(connCfg.AllowedBindModes) > 0 {
				modeName := bindModeName(c.BindMode)
				allowed := false
				for _, m := range connCfg.AllowedBindModes {
					if m == modeName {
						allowed = true
						break
					}
				}
				if !allowed {
					c.logger.Warn("bind rejected: bind mode not allowed",
						zap.String("bind_mode", modeName),
					)
					return refuse(smpp.StatusInvBnd, "bind mode "+modeName+" not allowed")
				}
			}

			c.connConfig = connCfg
			// Per-connection auth succeeded — proceed to bind response.
		} else if err != nil {
			// Found but auth failed (wrong password or disabled).
			c.logger.Warn("bind rejected: authentication failed", zap.Error(err))
			return authFailed(smpp.StatusInvPaswd, err.Error())
		} else {
			// Not found — reject with clear message (no fallback to global).
			c.logger.Warn("bind rejected: no client config for system_id",
				zap.String("system_id", systemID),
			)
			return authFailed(smpp.StatusInvBnd, "no such account")
		}
	} else {
		// ConnConfigStore is nil — test/legacy path only.
		// Fall back to global password check.
		if cfg.Password != "" && password != cfg.Password {
			c.logger.Warn("bind rejected: invalid password")
			return authFailed(smpp.StatusInvBnd, "invalid password")
		}

		// Check system_id whitelist if configured.
		if len(cfg.AllowedEngines) > 0 {
			allowed := false
			for _, a := range cfg.AllowedEngines {
				if a == systemID {
					allowed = true
					break
				}
			}
			if !allowed {
				c.logger.Warn("bind rejected: system_id not in allowed list")
				return authFailed(smpp.StatusInvBnd, "system_id not allowed")
			}
		}
	}

	// Build bind response body: system_id C-string + optional TLVs.
	serverID := cfg.ServerSystemID
	if serverID == "" {
		serverID = "SMSCGW"
	}
	respBody := writeCStringBytes(serverID)

	// When configured for SMPP 5.0, include sc_interface_version TLV (0x0210)
	// in the bind response to advertise 5.0 support.
	if cfg.SMPPVersion == "5.0" {
		tlvs := make(smpp.TLVSet)
		tlvs.SetUint8(smpp.TagSCInterfaceVersion, 0x50)
		respBody = append(respBody, tlvs.Encode()...)
	}

	_ = c.sendResponse(respCmdID, smpp.StatusOK, pdu.SequenceNumber, respBody)
	c.bound = true
	return true
}

// ConnConfig returns the per-connection config, or nil if using global auth.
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
// number used. The caller can wait for the ACK via WaitDeliverResp.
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

// RegisterDeliverWait creates a channel that will receive the deliver_sm_resp
// status for the given sequence number.
func (c *Connection) RegisterDeliverWait(seqNum uint32) chan uint32 {
	ch := make(chan uint32, 1)
	c.pendingDelivers.Store(seqNum, ch)
	return ch
}

// ResolveDeliverResp signals a pending deliver_sm_resp wait.
func (c *Connection) ResolveDeliverResp(seqNum uint32, status uint32) {
	if v, ok := c.pendingDelivers.LoadAndDelete(seqNum); ok {
		ch := v.(chan uint32)
		ch <- status
	}
}

// WritePDU encodes and writes a PDU to the engine, serialized via mutex.
func (c *Connection) WritePDU(pdu *smpp.PDU) error {
	data := smpp.EncodePDU(pdu)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.conn.Write(data)
	return err
}

// Close closes the underlying TCP connection.
func (c *Connection) Close() error {
	return c.conn.Close()
}

// IsBound returns whether this connection has completed bind_transceiver.
func (c *Connection) IsBound() bool {
	return c.bound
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

// ParseBindTransceiver extracts system_id and password from bind body.
func ParseBindTransceiver(body []byte) (systemID, password string) {
	systemID, offset := readCString(body, 0)
	password, _ = readCString(body, offset)
	return
}

// EncodeBindTransceiverResp builds a bind_transceiver_resp body.
func EncodeBindTransceiverResp(systemID string) []byte {
	return writeCStringBytes(systemID)
}

// EncodeSubmitSMResp builds a submit_sm_resp body with message_id.
func EncodeSubmitSMResp(messageID string) []byte {
	return writeCStringBytes(messageID)
}

// ParseSubmitSMRespBody extracts message_id from submit_sm_resp body.
func ParseSubmitSMRespBody(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	msgID, _ := readCString(body, 0)
	return msgID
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
