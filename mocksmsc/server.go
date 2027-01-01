package mocksmsc

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// Config holds settings for the mock SMSC server.
type Config struct {
	Host           string // listen address, empty = all
	Port           int
	RespDelayMs    int     // above 0: answer submit_sm after this time, as an SMSC that delivers first; the receipt follows at once
	DLRDelayMs     int     // delay before sending DLR (default 1000)
	DLRSuccessRate float64 // 0.0-1.0, probability of DELIVRD (default 0.95)
	EnableMO       bool    // whether to echo back MO responses
	MODelayMs      int     // delay before sending MO after successful DLR
	MOPayload      []byte  // payload sent as MO/PoR when enabled
}

// noCongestion is the congestion_state 0: the mock SMSC takes what comes.
var noCongestion = smpp.TLVSet{smpp.TagCongestionState: {0}}.Encode()

// Server is a mock SMSC that accepts SMPP connections and simulates DLR responses.
type Server struct {
	config   Config
	listener net.Listener
	clients  map[net.Conn]*sync.Mutex
	store    *MessageStore
	mu       sync.Mutex
	logger   *zap.Logger
	done     chan struct{}
	wg       sync.WaitGroup // accept loop, connection handlers and DLR/MO senders
	seqNum   uint32
}

// NewServer creates a new mock SMSC server with the given configuration.
func NewServer(config Config, logger *zap.Logger) *Server {
	if config.DLRDelayMs <= 0 {
		config.DLRDelayMs = 1000
	}
	if config.DLRSuccessRate <= 0 {
		config.DLRSuccessRate = 0.95
	}
	if config.MODelayMs <= 0 {
		config.MODelayMs = 100
	}
	return &Server{
		config:  config,
		clients: make(map[net.Conn]*sync.Mutex),
		store:   NewMessageStore(),
		logger:  logger,
		done:    make(chan struct{}),
	}
}

// Start begins listening for SMPP connections on the configured port.
func (s *Server) Start() error {
	addr := net.JoinHostPort(s.config.Host, strconv.Itoa(s.config.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	s.listener = listener
	s.logger.Info("mock SMSC listening", zap.String("addr", listener.Addr().String()))

	s.wg.Add(1)
	go s.acceptLoop()
	return nil
}

// Store returns the messages received.
func (s *Server) Store() *MessageStore { return s.store }

// Port returns the TCP port the server is listening on.
// Useful when Config.Port is 0 (auto-assign).
func (s *Server) Port() int {
	if s.listener == nil {
		return 0
	}
	return s.listener.Addr().(*net.TCPAddr).Port
}

// Stop gracefully shuts down the server, closing all client connections.
func (s *Server) Stop() {
	s.logger.Info("stopping mock SMSC server")
	close(s.done)

	if s.listener != nil {
		_ = s.listener.Close()
	}

	s.mu.Lock()
	for conn := range s.clients {
		_ = conn.Close()
	}
	s.clients = make(map[net.Conn]*sync.Mutex)
	s.mu.Unlock()

	// Wait for every goroutine the server started, so none of them logs or
	// writes after Stop returns (a test logger must not be used after its test ends).
	s.wg.Wait()

	s.logger.Info("mock SMSC server stopped")
}

// acceptLoop accepts new TCP connections and spawns goroutines to handle them.
func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			select {
			case <-s.done:
				return
			default:
			}
			s.logger.Error("accept error", zap.Error(err))
			continue
		}

		s.mu.Lock()
		s.clients[conn] = &sync.Mutex{}
		s.mu.Unlock()

		s.logger.Info("new SMPP client connected",
			zap.String("remote_addr", conn.RemoteAddr().String()),
		)

		s.wg.Add(1)
		go s.handleConnection(conn)
	}
}

// handleConnection handles a single SMPP client connection.
// It reads bind_transceiver, validates it, and then loops reading PDUs
// (submit_sm, enquire_link, unbind).
func (s *Server) handleConnection(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.clients, conn)
		s.mu.Unlock()
		_ = conn.Close()
		s.logger.Info("SMPP client disconnected",
			zap.String("remote_addr", conn.RemoteAddr().String()),
		)
	}()

	bound := false
	headerBuf := make([]byte, 16) // PDU header is 16 bytes

	for {
		select {
		case <-s.done:
			return
		default:
		}

		// Read PDU header.
		_, err := io.ReadFull(conn, headerBuf)
		if err != nil {
			if err != io.EOF {
				select {
				case <-s.done:
					return
				default:
				}
				s.logger.Debug("read error from client", zap.Error(err))
			}
			return
		}

		cmdLen := binary.BigEndian.Uint32(headerBuf[0:4])
		if cmdLen < 16 || cmdLen > smpp.MaxPDULength {
			s.logger.Error("invalid PDU command_length", zap.Uint32("length", cmdLen))
			return
		}

		// Read the full PDU.
		fullPDU := make([]byte, cmdLen)
		copy(fullPDU, headerBuf)
		if cmdLen > 16 {
			_, err := io.ReadFull(conn, fullPDU[16:])
			if err != nil {
				s.logger.Error("failed to read PDU body", zap.Error(err))
				return
			}
		}

		pdu, err := smpp.DecodePDU(fullPDU)
		if err != nil {
			s.logger.Error("failed to decode PDU", zap.Error(err))
			return
		}

		switch pdu.CommandID {
		case smpp.CmdBindTransceiver, smpp.CmdBindTransmitter, smpp.CmdBindReceiver:
			// Parse bind fields for logging. The body contains C-strings:
			// system_id, password, system_type, then interface_version, addr_ton, addr_npi, address_range
			systemID, _ := smpp.ReadCString(pdu.Body, 0)
			cmdName := smpp.CommandName(pdu.CommandID)
			s.logger.Info("bind received",
				zap.String("type", cmdName),
				zap.String("system_id", systemID),
			)

			// Determine the appropriate response command ID.
			var respCmdID uint32
			switch pdu.CommandID {
			case smpp.CmdBindTransmitter:
				respCmdID = smpp.CmdBindTransmitterResp
			case smpp.CmdBindReceiver:
				respCmdID = smpp.CmdBindReceiverResp
			default:
				respCmdID = smpp.CmdBindTransceiverResp
			}

			// Build bind response body: system_id C-string + sc_interface_version TLV.
			respBody := smpp.WriteCStringBytes("MOCKSMSC")
			tlvs := make(smpp.TLVSet)
			tlvs.SetUint8(smpp.TagSCInterfaceVersion, 0x50)
			respBody = append(respBody, tlvs.Encode()...)

			resp := &smpp.PDU{
				CommandID:      respCmdID,
				CommandStatus:  smpp.StatusOK,
				SequenceNumber: pdu.SequenceNumber,
				Body:           respBody,
			}
			if err := s.writePDU(conn, resp); err != nil {
				s.logger.Error("failed to send bind response", zap.Error(err))
				return
			}
			bound = true
			s.logger.Info("client bound", zap.String("type", cmdName), zap.String("system_id", systemID))

		case smpp.CmdSubmitSM:
			if !bound {
				s.logger.Warn("submit_sm received before bind")
				resp := &smpp.PDU{
					CommandID:      smpp.CmdSubmitSMResp,
					CommandStatus:  smpp.StatusInvBnd,
					SequenceNumber: pdu.SequenceNumber,
					Body:           []byte{0x00},
				}
				_ = s.writePDU(conn, resp)
				continue
			}

			sourceAddr, destAddr, _, shortMessage := smpp.ParseDeliverSM(pdu.Body)
			var sourceTON, sourceNPI byte
			if _, off := smpp.ReadCString(pdu.Body, 0); off+1 < len(pdu.Body) {
				sourceTON, sourceNPI = pdu.Body[off], pdu.Body[off+1]
			}

			// Generate a unique message ID.
			s.mu.Lock()
			s.seqNum++
			seq := s.seqNum
			s.mu.Unlock()
			messageID := fmt.Sprintf("MOCK-%d", seq)

			// Store the message.
			storedMsg := &StoredMessage{
				MessageID:  messageID,
				SourceAddr: sourceAddr,
				SourceTON:  sourceTON,
				SourceNPI:  sourceNPI,
				DestAddr:   destAddr,
				Payload:    shortMessage,
				ReceivedAt: time.Now(),
			}
			s.store.Add(storedMsg)

			// Log the decoded payload.
			s.logger.Info("submit_sm received",
				zap.String("message_id", messageID),
				zap.String("source", sourceAddr),
				zap.String("dest", destAddr),
				zap.Int("payload_len", len(shortMessage)),
				zap.String("payload_hex", hex.EncodeToString(shortMessage)),
			)

			// Send submit_sm_resp with the message ID.
			respBody := smpp.WriteCStringBytes(messageID)
			resp := &smpp.PDU{
				CommandID:      smpp.CmdSubmitSMResp,
				CommandStatus:  smpp.StatusOK,
				SequenceNumber: pdu.SequenceNumber,
				Body:           append(respBody, noCongestion...),
			}
			success := rand.Float64() < s.config.DLRSuccessRate
			if s.config.RespDelayMs > 0 {
				s.wg.Add(1)
				go func() {
					defer s.wg.Done()
					select {
					case <-s.done:
						return
					case <-time.After(time.Duration(s.config.RespDelayMs) * time.Millisecond):
					}
					if err := s.writePDU(conn, resp); err == nil {
						s.sendDLR(conn, messageID, destAddr, success)
						s.answerMO(conn, messageID, sourceAddr, destAddr, success)
					}
				}()
				continue
			}
			if err := s.writePDU(conn, resp); err != nil {
				s.logger.Error("failed to send submit_sm_resp", zap.Error(err))
				return
			}

			// Schedule DLR delivery after the configured delay.
			s.wg.Add(1)
			go func(c net.Conn, mid string, src string, dest string, ok bool) {
				defer s.wg.Done()
				// Add random jitter (0–100% of base delay) to prevent
				// thundering herd when many submit_sm arrive in a burst.
				jitter := time.Duration(rand.Int63n(int64(s.config.DLRDelayMs)+1)) * time.Millisecond
				select {
				case <-s.done:
					return
				case <-time.After(time.Duration(s.config.DLRDelayMs)*time.Millisecond + jitter):
				}
				s.sendDLR(c, mid, dest, ok)
				s.answerMO(c, mid, src, dest, ok)
			}(conn, messageID, sourceAddr, destAddr, success)

		case smpp.CmdEnquireLink:
			resp := &smpp.PDU{
				CommandID:      smpp.CmdEnquireLinkResp,
				CommandStatus:  smpp.StatusOK,
				SequenceNumber: pdu.SequenceNumber,
				Body:           noCongestion,
			}
			if err := s.writePDU(conn, resp); err != nil {
				s.logger.Error("failed to send enquire_link_resp", zap.Error(err))
				return
			}
			s.logger.Debug("enquire_link_resp sent")

		case smpp.CmdDeliverSMResp:
			// The client acknowledges previously delivered DLR/MO PDUs with
			// deliver_sm_resp. This is expected protocol traffic and requires no
			// further action from the mock SMSC.
			s.logger.Debug("deliver_sm_resp received", zap.Uint32("sequence", pdu.SequenceNumber))

		case smpp.CmdUnbind:
			resp := &smpp.PDU{
				CommandID:      smpp.CmdUnbindResp,
				CommandStatus:  smpp.StatusOK,
				SequenceNumber: pdu.SequenceNumber,
			}
			_ = s.writePDU(conn, resp)
			s.logger.Info("client unbound")
			return

		case smpp.CmdQuerySM:
			if !bound {
				resp := &smpp.PDU{
					CommandID:      smpp.CmdQuerySMResp,
					CommandStatus:  smpp.StatusInvBnd,
					SequenceNumber: pdu.SequenceNumber,
					Body:           []byte{0x00},
				}
				_ = s.writePDU(conn, resp)
				continue
			}
			// A message the mock SMSC took is on its way until its receipt, which
			// this does not look up.
			msgID, _ := smpp.ReadCString(pdu.Body, 0)
			var qBody bytes.Buffer
			qBody.WriteString(msgID)
			qBody.WriteByte(0x00)                 // null terminator for message_id
			qBody.WriteByte(0x00)                 // final_date (empty C-string)
			qBody.WriteByte(smpp.MsgStateEnRoute) // message_state
			qBody.WriteByte(0x00)                 // error_code
			resp := &smpp.PDU{
				CommandID:      smpp.CmdQuerySMResp,
				CommandStatus:  smpp.StatusOK,
				SequenceNumber: pdu.SequenceNumber,
				Body:           qBody.Bytes(),
			}
			_ = s.writePDU(conn, resp)
			s.logger.Debug("query_sm_resp sent", zap.String("message_id", msgID))

		case smpp.CmdCancelSM:
			if !bound {
				resp := &smpp.PDU{
					CommandID:      smpp.CmdCancelSMResp,
					CommandStatus:  smpp.StatusInvBnd,
					SequenceNumber: pdu.SequenceNumber,
				}
				_ = s.writePDU(conn, resp)
				continue
			}
			// Return a canned OK response (cancel_sm_resp has no body).
			resp := &smpp.PDU{
				CommandID:      smpp.CmdCancelSMResp,
				CommandStatus:  smpp.StatusOK,
				SequenceNumber: pdu.SequenceNumber,
			}
			_ = s.writePDU(conn, resp)
			s.logger.Debug("cancel_sm_resp sent")

		default:
			s.logger.Warn("unhandled PDU command from client",
				zap.Uint32("command_id", pdu.CommandID),
				zap.Uint32("sequence", pdu.SequenceNumber),
			)
			// Send generic_nack.
			resp := &smpp.PDU{
				CommandID:      smpp.CmdGenericNack,
				CommandStatus:  smpp.StatusInvCmdID,
				SequenceNumber: pdu.SequenceNumber,
			}
			_ = s.writePDU(conn, resp)
		}
	}
}

// sendDLR sends a simulated delivery report to the client as a deliver_sm PDU.
func (s *Server) sendDLR(conn net.Conn, messageID string, destAddr string, success bool) {
	status := "DELIVRD"
	errCode := "000"
	dlvrd := "001"
	if !success {
		status = "UNDELIV"
		errCode = "069"
		dlvrd = "000"
	}

	s.store.MarkDLRSent(messageID, status)

	now := time.Now()
	dateStr := now.Format("0601021504") // YYMMDDhhmm

	// Build the DLR receipt text.
	receiptText := fmt.Sprintf(
		"id:%s sub:001 dlvrd:%s submit date:%s done date:%s stat:%s err:%s text:...",
		messageID, dlvrd, dateStr, dateStr, status, errCode,
	)

	// Build deliver_sm body.
	body := s.buildDeliverSMBody("", destAddr, 0x04, []byte(receiptText))

	s.mu.Lock()
	s.seqNum++
	seq := s.seqNum
	s.mu.Unlock()

	pdu := &smpp.PDU{
		CommandID:      smpp.CmdDeliverSM,
		CommandStatus:  smpp.StatusOK,
		SequenceNumber: seq,
		Body:           body,
	}

	if err := s.writePDU(conn, pdu); err != nil {
		s.logger.Error("failed to send DLR deliver_sm",
			zap.String("message_id", messageID),
			zap.Error(err),
		)
		return
	}

	s.logger.Info("DLR sent",
		zap.String("message_id", messageID),
		zap.String("dest", destAddr),
		zap.String("status", status),
	)
}

// answerMO sends the configured MO, if any, some time after the receipt of a
// delivered message.
func (s *Server) answerMO(conn net.Conn, messageID, sourceAddr, destAddr string, delivered bool) {
	if !delivered || !s.config.EnableMO || len(s.config.MOPayload) == 0 {
		return
	}
	jitter := time.Duration(rand.Int63n(int64(s.config.MODelayMs)+1)) * time.Millisecond
	select {
	case <-s.done:
		return
	case <-time.After(time.Duration(s.config.MODelayMs)*time.Millisecond + jitter):
	}
	s.sendMO(conn, messageID, destAddr, sourceAddr, s.config.MOPayload)
}

// sendMO sends a simulated MO/PoR deliver_sm back to the client.
func (s *Server) sendMO(conn net.Conn, messageID string, sourceAddr string, destAddr string, payload []byte) {
	s.store.MarkMOSent(messageID)

	body := s.buildDeliverSMBody(sourceAddr, destAddr, 0x00, payload)

	s.mu.Lock()
	s.seqNum++
	seq := s.seqNum
	s.mu.Unlock()

	pdu := &smpp.PDU{
		CommandID:      smpp.CmdDeliverSM,
		CommandStatus:  smpp.StatusOK,
		SequenceNumber: seq,
		Body:           body,
	}

	if err := s.writePDU(conn, pdu); err != nil {
		s.logger.Error("failed to send MO deliver_sm",
			zap.String("message_id", messageID),
			zap.Error(err),
		)
		return
	}

	s.logger.Info("MO sent",
		zap.String("message_id", messageID),
		zap.String("source", sourceAddr),
		zap.String("dest", destAddr),
		zap.Int("payload_len", len(payload)),
	)
}

// buildDeliverSMBody constructs the body of a deliver_sm PDU.
func (s *Server) buildDeliverSMBody(sourceAddr string, destAddr string, esmClass byte, shortMessage []byte) []byte {
	var buf bytes.Buffer

	// service_type (C-string, empty)
	buf.WriteByte(0x00)

	// source_addr_ton, source_addr_npi
	buf.WriteByte(0x00) // ton
	buf.WriteByte(0x00) // npi

	// source_addr (C-string)
	buf.WriteString(sourceAddr)
	buf.WriteByte(0x00)

	// dest_addr_ton, dest_addr_npi
	buf.WriteByte(0x01) // ton (international)
	buf.WriteByte(0x01) // npi (ISDN)

	// destination_addr (C-string)
	buf.WriteString(destAddr)
	buf.WriteByte(0x00)

	// esm_class
	buf.WriteByte(esmClass)

	// protocol_id
	buf.WriteByte(0x00)

	// priority_flag
	buf.WriteByte(0x00)

	// schedule_delivery_time (C-string, empty)
	buf.WriteByte(0x00)

	// validity_period (C-string, empty)
	buf.WriteByte(0x00)

	// registered_delivery
	buf.WriteByte(0x00)

	// replace_if_present_flag
	buf.WriteByte(0x00)

	// data_coding
	buf.WriteByte(0x00)

	// sm_default_msg_id
	buf.WriteByte(0x00)

	// sm_length + short_message
	if len(shortMessage) > 254 {
		buf.WriteByte(0x00)
		_ = binary.Write(&buf, binary.BigEndian, uint16(0x0424))
		_ = binary.Write(&buf, binary.BigEndian, uint16(len(shortMessage)))
		buf.Write(shortMessage)
	} else {
		buf.WriteByte(byte(len(shortMessage)))
		buf.Write(shortMessage)
	}

	return buf.Bytes()
}

// writePDU encodes and writes a PDU to the given connection.
func (s *Server) writePDU(conn net.Conn, pdu *smpp.PDU) error {
	data := smpp.EncodePDU(pdu)

	s.mu.Lock()
	connMu, ok := s.clients[conn]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("connection not registered for write")
	}

	connMu.Lock()
	defer connMu.Unlock()
	_, err := conn.Write(data)
	return err
}
