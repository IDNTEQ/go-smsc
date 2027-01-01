package gateway

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/coder/websocket"
	"go.uber.org/zap"
)

// Close codes of the device protocol.
const (
	closeProtocol  = websocket.StatusCode(4400)
	closeIdentity  = websocket.StatusCode(4403)
	closeNoHello   = websocket.StatusCode(4408)
	closeReplaced  = websocket.StatusCode(4409)
	closeRevoked   = websocket.StatusCode(4410)
	closeTooLarge  = websocket.StatusCode(4413)
	closeRateLimit = websocket.StatusCode(4429)
)

// deviceMsg is any message from a device; fields not used by a type are empty.
type deviceMsg struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	Re       string `json:"re"`
	Protocol int    `json:"protocol"`
	Client   struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		OS      string `json:"os"`
	} `json:"client"`
	Card struct {
		ICCID  string `json:"iccid"`
		IMSI   string `json:"imsi"`
		MSISDN string `json:"msisdn"`
	} `json:"card"`
	Resume *struct {
		Session string `json:"session"`
	} `json:"resume"`

	Outcome string `json:"outcome"`
	Report  string `json:"report"`
	Cause   *int   `json:"cause"`
	Detail  string `json:"detail"`
	TPDU    string `json:"tpdu"`

	Channel   int    `json:"channel"`
	Transport string `json:"transport"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Data      string `json:"data"`
	Bytes     int    `json:"bytes"`
	Reason    string `json:"reason"`
}

type msgWelcome struct {
	Type       string        `json:"type"`
	Re         string        `json:"re"`
	Session    string        `json:"session"`
	Resumed    bool          `json:"resumed"`
	MSISDN     string        `json:"msisdn"`
	HeartbeatS int           `json:"heartbeat_s"`
	Limits     welcomeLimits `json:"limits"`
	BIP        welcomeBIP    `json:"bip"`
}

type welcomeLimits struct {
	MaxFrame          int   `json:"max_frame"`
	MTTimeoutMs       int64 `json:"mt_timeout_ms"`
	MTQueue           int   `json:"mt_queue"`
	MOPerMinute       int   `json:"mo_per_minute"`
	BIPChannels       int   `json:"bip_channels"`
	BIPWindow         int   `json:"bip_window"`
	BIPChunk          int   `json:"bip_chunk"`
	BIPBytesPerSecond int   `json:"bip_bytes_per_second"`
}

type welcomeBIP struct {
	Tunnel        bool     `json:"tunnel"`
	Targets       []string `json:"targets"`
	DefaultTarget string   `json:"default_target,omitempty"`
}

type msgSMSMT struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	TPDU      string `json:"tpdu"`
	SC        string `json:"sc,omitempty"`
	ExpiresMs int64  `json:"expires_ms"`
}

type msgMOResult struct {
	Type    string `json:"type"`
	Re      string `json:"re"`
	Outcome string `json:"outcome"`
	Cause   int    `json:"cause,omitempty"`
}

type msgError struct {
	Type    string `json:"type"`
	Re      string `json:"re,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// outFrame is a text frame to send, or (close set) the close frame.
type outFrame struct {
	data   []byte
	close  bool
	code   websocket.StatusCode
	reason string
}

// deviceConn is one WebSocket connection of a device.
type deviceConn struct {
	g           *DeviceGateway
	ws          *websocket.Conn
	dev         *Device // the token's device; refreshed at hello
	remote      string
	connectedAt time.Time
	claimed     time.Time      // when the device became this instance's; set before attach ends
	sess        *deviceSession // set by attach; guarded by g.mu

	out       chan outFrame
	closeOnce sync.Once
	closing   chan struct{} // closed when a close is requested
	readDone  chan struct{} // closed when the read loop ended

	// Frame rate (read loop only).
	rateWin     time.Time
	rateCount   int
	overWindows int

	tun *bipTunnel
}

func newDeviceConn(g *DeviceGateway, ws *websocket.Conn, dev *Device, remote string) *deviceConn {
	c := &deviceConn{g: g, ws: ws, dev: dev, remote: remote, connectedAt: time.Now().UTC(),
		out: make(chan outFrame, 1024), closing: make(chan struct{}), readDone: make(chan struct{})}
	c.tun = newBIPTunnel(c)
	return c
}

// run serves the connection until it closes.
func (c *deviceConn) run() {
	// The gateway reads at most MaxFrame+1 bytes of a frame itself (to close
	// with 4413); the library limit only guards against a runaway frame.
	c.ws.SetReadLimit(int64(c.g.cfg.MaxFrame) + 4096)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		c.writeLoop()
	}()
	go c.pingLoop()
	go c.tun.idleLoop()
	helloTimer := time.AfterFunc(c.g.cfg.HelloTimeout, func() {
		if c.sessionOrNil() == nil {
			c.close(closeNoHello, "no hello within the time limit")
		}
	})

	c.readLoop()
	helloTimer.Stop()
	close(c.readDone)
	c.g.detach(c)
	c.tun.closeAll()
	select {
	case <-c.closing: // our close: let the writer finish the handshake
	default:
		_ = c.ws.CloseNow()
	}
	<-writerDone
	c.g.updateConnectedGauge()
}

func (c *deviceConn) sessionOrNil() *deviceSession {
	c.g.mu.Lock()
	defer c.g.mu.Unlock()
	return c.sess
}

// send queues a message. It never blocks: a peer that does not read is closed.
func (c *deviceConn) send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		c.g.logger.Error("device message encoding", zap.Error(err))
		return
	}
	select {
	case <-c.closing:
		return
	default:
	}
	select {
	case c.out <- outFrame{data: data}:
	default:
		c.g.logger.Warn("device connection not reading, closing", zap.String("remote", c.remote))
		go func() { _ = c.ws.CloseNow() }()
	}
}

func (c *deviceConn) sendError(re, code, message string) {
	c.send(msgError{Type: "error", Re: re, Code: code, Message: message})
}

// close sends a close frame after the frames already queued.
func (c *deviceConn) close(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		close(c.closing)
		select {
		case c.out <- outFrame{close: true, code: code, reason: reason}:
		default:
			go func() { _ = c.ws.CloseNow() }()
		}
	})
}

// terminate takes a connection's authority away at once (replaced, revoked,
// gateway stopping): messages it still sends are ignored, its tunnel sockets
// are closed now, and a close frame is queued.
func (c *deviceConn) terminate(code websocket.StatusCode, reason string) {
	c.close(code, reason)
	c.tun.closeAll()
}

func (c *deviceConn) writeLoop() {
	for {
		var f outFrame
		select {
		case f = <-c.out:
		case <-c.readDone:
			select {
			case <-c.closing:
				// A close is queued: write what is before it, then close.
				select {
				case f = <-c.out:
				case <-time.After(15 * time.Second):
					_ = c.ws.CloseNow()
					return
				}
			default:
				return
			}
		}
		if f.close {
			_ = c.ws.Close(f.code, f.reason)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := c.ws.Write(ctx, websocket.MessageText, f.data)
		cancel()
		if err != nil {
			_ = c.ws.CloseNow()
			return
		}
	}
}

// pingLoop pings every heartbeat and closes after two missed pongs.
func (c *deviceConn) pingLoop() {
	t := time.NewTicker(c.g.cfg.Heartbeat)
	defer t.Stop()
	missed := 0
	for {
		select {
		case <-c.readDone:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), c.g.cfg.Heartbeat)
			err := c.ws.Ping(ctx)
			cancel()
			if err == nil {
				missed = 0
				continue
			}
			select {
			case <-c.readDone:
				return
			default:
			}
			if missed++; missed >= 2 {
				c.g.logger.Info("device missed two pongs, closing", zap.String("remote", c.remote))
				c.close(websocket.StatusGoingAway, "missed pongs")
				_ = c.ws.CloseNow()
				return
			}
		}
	}
}

// frameAllowed counts a frame against FramesPerSecond: exceeding it for
// FrameRateGrace in a row is a violation.
func (c *deviceConn) frameAllowed(now time.Time) bool {
	limit := c.g.cfg.FramesPerSecond
	grace := max(1, int(c.g.cfg.FrameRateGrace/time.Second))
	if el := now.Sub(c.rateWin); el >= time.Second {
		if el < 2*time.Second && c.rateCount > limit {
			c.overWindows++
		} else {
			c.overWindows = 0
		}
		c.rateWin, c.rateCount = now, 0
	}
	c.rateCount++
	return c.rateCount <= limit || c.overWindows+1 < grace
}

func (c *deviceConn) readLoop() {
	maxFrame := c.g.cfg.MaxFrame
	for {
		typ, r, err := c.ws.Reader(context.Background())
		if err != nil {
			return
		}
		data, err := io.ReadAll(io.LimitReader(r, int64(maxFrame)+1))
		if err != nil {
			return
		}
		if len(data) > maxFrame {
			c.close(closeTooLarge, "frame larger than max_frame")
			return
		}
		if typ != websocket.MessageText {
			c.close(websocket.StatusUnsupportedData, "binary frames are not supported")
			return
		}
		if !c.frameAllowed(time.Now()) {
			c.close(closeRateLimit, "too many frames")
			return
		}
		if !c.handle(data) {
			return
		}
	}
}

// handle processes one message; false ends the connection. Once a close is
// requested the connection reads on (for the peer's close frame) but acts on
// nothing.
func (c *deviceConn) handle(data []byte) bool {
	select {
	case <-c.closing:
		return true
	default:
	}
	var m deviceMsg
	err := json.Unmarshal(data, &m)
	hello := c.sessionOrNil() == nil
	if hello {
		if err != nil || m.Type != "hello" {
			c.sendError(m.ID, "bad_message", "the first message must be hello")
			c.close(closeProtocol, "the first message must be hello")
			return false
		}
		return c.hello(&m)
	}
	if err != nil {
		c.sendError("", "bad_message", "not a JSON object")
		return true
	}
	if len(m.ID) > 64 || len(m.Re) > 64 {
		c.sendError("", "bad_message", "id longer than 64 characters")
		return true
	}
	switch m.Type {
	case "sms.mt.result":
		c.g.mtResult(c, &m)
	case "sms.mo":
		c.g.mo(c, &m)
	case "bip.open":
		c.tun.open(&m)
	case "bip.data":
		return c.tun.data(&m)
	case "bip.ack":
		return c.tun.ack(&m)
	case "bip.close":
		c.tun.closeFromDevice(&m)
	case "hello":
		c.sendError(m.ID, "bad_message", "already said hello")
	default:
		c.sendError(m.ID, "unknown_type", "unknown message type")
	}
	return true
}

func (c *deviceConn) hello(m *deviceMsg) bool {
	if m.Protocol != 1 || m.ID == "" || len(m.ID) > 64 {
		c.sendError(m.ID, "bad_message", "hello needs an id and protocol 1")
		c.close(closeProtocol, "bad hello")
		return false
	}
	if msg := identityMismatch(c.dev, m); msg != "" {
		c.g.logger.Info("device identity mismatch", zap.String("device", c.dev.String()), zap.String("reason", msg))
		c.sendError(m.ID, "identity_mismatch", msg)
		c.close(closeIdentity, "identity mismatch")
		return false
	}
	if code, reason := c.g.attach(c, m); code != 0 {
		c.close(code, reason)
		return false
	}
	c.g.updateConnectedGauge()
	return true
}
