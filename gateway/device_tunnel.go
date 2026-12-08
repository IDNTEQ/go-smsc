package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// BIP tunnel: a channel the card opened (OPEN CHANNEL, TCP or UDP client)
// carried over the device WebSocket to a target the gateway allows. Each
// direction has a credit window per channel: at most BIPWindow bytes sent and
// not yet acknowledged. The gateway acknowledges device data once written to
// the socket, and stops reading the socket while the device has not
// acknowledged a full window, so TCP pushes back on the server.

type msgBIPOpened struct {
	Type    string `json:"type"`
	Re      string `json:"re"`
	Channel int    `json:"channel"`
	Target  string `json:"target"`
}

type msgBIPError struct {
	Type    string `json:"type"`
	Re      string `json:"re"`
	Channel int    `json:"channel"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type msgBIPData struct {
	Type    string `json:"type"`
	Channel int    `json:"channel"`
	Data    string `json:"data"`
}

type msgBIPAck struct {
	Type    string `json:"type"`
	Channel int    `json:"channel"`
	Bytes   int    `json:"bytes"`
}

type msgBIPClose struct {
	Type    string `json:"type"`
	Channel int    `json:"channel"`
	Reason  string `json:"reason"`
}

// bipDrainTimeout bounds how long a channel the device closed may take to
// write its pending data before the socket is closed anyway.
const bipDrainTimeout = 10 * time.Second

// bipTunnel holds the tunnel channels of one connection.
type bipTunnel struct {
	c        *deviceConn
	rate     *byteRate
	mu       sync.Mutex
	chans    map[int]*bipChannel      // open or being opened
	draining map[*bipChannel]struct{} // closed by the device, still writing
	closed   bool                     // the connection is gone: no new channels

	// Dropped oversize UDP datagrams, logged at most every dropLogEvery.
	dropped     int
	lastDropLog time.Time
}

const dropLogEvery = 10 * time.Second

type bipChannel struct {
	t         *bipTunnel
	id        int
	transport string
	target    string

	mu          sync.Mutex
	cond        *sync.Cond
	sock        net.Conn // nil while dialling
	sentUnacked int      // gateway -> device, not yet acknowledged
	recvUnacked int      // device -> gateway, not yet written and acknowledged
	pending     [][]byte // device data to write (one datagram each for UDP)
	closeReq    bool     // the device closed the channel: flush, then close
	shut        bool

	wake       chan struct{}
	done       chan struct{}
	lastActive atomic.Int64
}

func newBIPTunnel(c *deviceConn) *bipTunnel {
	burst := max(c.g.cfg.BIPChunk, c.g.cfg.BIPBytesPerSecond/4)
	return &bipTunnel{c: c, chans: map[int]*bipChannel{}, draining: map[*bipChannel]struct{}{},
		rate: newByteRate(c.g.cfg.BIPBytesPerSecond, burst)}
}

// channelCount counts open channels and channels still draining: both hold a
// socket, so both count against bip_channels.
func (c *deviceConn) channelCount() int {
	c.tun.mu.Lock()
	defer c.tun.mu.Unlock()
	return len(c.tun.chans) + len(c.tun.draining)
}

func (t *bipTunnel) bipError(re string, ch int, code, msg string) {
	t.c.send(msgBIPError{Type: "bip.error", Re: re, Channel: ch, Code: code, Message: msg})
}

func (t *bipTunnel) countBytes(dir string, n int) {
	if m := t.c.g.metrics; m != nil && m.DeviceBIPBytes != nil {
		m.DeviceBIPBytes.WithLabelValues(dir).Add(float64(n))
	}
}

// open handles bip.open.
func (t *bipTunnel) open(m *deviceMsg) {
	g := t.c.g
	switch {
	case m.ID == "":
		t.c.sendError("", "bad_message", "bip.open needs an id")
		return
	case m.Channel < 1 || m.Channel > 7:
		t.c.sendError(m.ID, "bad_message", "channel must be 1 to 7")
		return
	case m.Transport != "tcp" && m.Transport != "udp":
		t.c.sendError(m.ID, "bad_message", "transport must be tcp or udp")
		return
	case m.Port < 0 || m.Port > 65535 || len(m.Host) > 255 || (m.Host != "" && m.Port == 0):
		t.c.sendError(m.ID, "bad_message", "bad host or port")
		return
	}
	if !g.tunnelEnabled(t.c.dev) {
		t.bipError(m.ID, m.Channel, "disabled", "the tunnel is off for this device")
		return
	}
	target, ok := g.pickTarget(m.Host, m.Port)
	if !ok {
		t.bipError(m.ID, m.Channel, "not_allowed", "target not allowed")
		return
	}
	ch := &bipChannel{t: t, id: m.Channel, transport: m.Transport, target: target,
		wake: make(chan struct{}, 1), done: make(chan struct{})}
	ch.cond = sync.NewCond(&ch.mu)
	t.mu.Lock()
	switch {
	case t.closed:
		t.mu.Unlock()
		return
	case t.chans[m.Channel] != nil:
		t.mu.Unlock()
		t.bipError(m.ID, m.Channel, "busy", "channel already open")
		return
	case len(t.chans)+len(t.draining) >= g.cfg.BIPChannels:
		t.mu.Unlock()
		t.bipError(m.ID, m.Channel, "limit", "too many channels")
		return
	}
	t.chans[m.Channel] = ch
	t.mu.Unlock()

	go func() {
		d := net.Dialer{Timeout: g.cfg.DialTimeout}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-ch.done:
				cancel()
			case <-ctx.Done():
			}
		}()
		sock, err := d.DialContext(ctx, m.Transport, target)
		if err != nil {
			if t.remove(ch) {
				g.logger.Info("device tunnel dial failed", zap.String("device", t.c.dev.String()),
					zap.String("target", target), zap.Error(err))
				t.bipError(m.ID, m.Channel, "unreachable", "target unreachable")
			}
			ch.shutdown("", false)
			return
		}
		ch.mu.Lock()
		if ch.shut || ch.closeReq {
			ch.mu.Unlock()
			_ = sock.Close()
			ch.shutdown("", false)
			return
		}
		ch.sock = sock
		ch.mu.Unlock()
		ch.touch()
		t.c.send(msgBIPOpened{Type: "bip.opened", Re: m.ID, Channel: m.Channel, Target: target})
		g.logger.Info("device tunnel channel open", zap.String("device", t.c.dev.String()),
			zap.Int("channel", m.Channel), zap.String("transport", m.Transport), zap.String("target", target))
		go ch.readLoop()
		go ch.writeLoop()
	}()
}

// get returns an open channel.
func (t *bipTunnel) get(id int) *bipChannel {
	t.mu.Lock()
	ch := t.chans[id]
	t.mu.Unlock()
	if ch == nil {
		return nil
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.sock == nil {
		return nil
	}
	return ch
}

// remove takes a channel out of the tables; false if it was not open (it
// may have been draining).
func (t *bipTunnel) remove(ch *bipChannel) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.draining, ch)
	if t.chans[ch.id] == ch {
		delete(t.chans, ch.id)
		return true
	}
	return false
}

// data handles bip.data; false ends the connection.
func (t *bipTunnel) data(m *deviceMsg) bool {
	chunk := t.c.g.cfg.BIPChunk
	if len(m.Data) > base64.StdEncoding.EncodedLen(chunk) {
		t.c.sendError("", "too_large", "bip.data larger than bip_chunk")
		return true
	}
	buf, err := base64.StdEncoding.DecodeString(m.Data)
	if err != nil {
		t.c.sendError("", "bad_message", "data is not base64")
		return true
	}
	if len(buf) > chunk {
		t.c.sendError("", "too_large", "bip.data larger than bip_chunk")
		return true
	}
	ch := t.get(m.Channel)
	if ch == nil {
		t.c.sendError("", "bad_message", "channel not open")
		return true
	}
	if len(buf) == 0 {
		return true
	}
	ch.mu.Lock()
	if ch.shut || ch.closeReq {
		ch.mu.Unlock()
		return true
	}
	ch.recvUnacked += len(buf)
	if ch.recvUnacked > t.c.g.cfg.BIPWindow {
		ch.mu.Unlock()
		t.c.sendError("", "bad_message", "flow control window exceeded")
		t.c.close(closeProtocol, "flow control window exceeded")
		return false
	}
	ch.pending = append(ch.pending, buf)
	ch.mu.Unlock()
	ch.signal()
	return true
}

// ack handles bip.ack; false ends the connection.
func (t *bipTunnel) ack(m *deviceMsg) bool {
	ch := t.get(m.Channel)
	if ch == nil {
		return true // late ack for a closed channel
	}
	ch.mu.Lock()
	if m.Bytes <= 0 || m.Bytes > ch.sentUnacked {
		ch.mu.Unlock()
		t.c.sendError("", "bad_message", "bip.ack for bytes not sent")
		t.c.close(closeProtocol, "flow control broken")
		return false
	}
	ch.sentUnacked -= m.Bytes
	ch.cond.Broadcast()
	ch.mu.Unlock()
	return true
}

// closeFromDevice handles bip.close: pending data is written, then the
// socket is closed. No answer. The channel id is free at once; until the
// socket is closed (at most bipDrainTimeout) the channel still counts
// against bip_channels.
func (t *bipTunnel) closeFromDevice(m *deviceMsg) {
	t.mu.Lock()
	ch := t.chans[m.Channel]
	if ch != nil {
		delete(t.chans, m.Channel)
		t.draining[ch] = struct{}{}
	}
	t.mu.Unlock()
	if ch == nil {
		return
	}
	ch.mu.Lock()
	ch.closeReq = true
	open := ch.sock != nil
	ch.mu.Unlock()
	if !open {
		ch.shutdown("", false) // still dialling
		return
	}
	time.AfterFunc(bipDrainTimeout, func() { ch.shutdown("", false) })
	ch.signal()
}

// closeAll closes every channel, open or draining, without notice: the
// connection is gone or no longer authorized. No channel opens afterwards.
func (t *bipTunnel) closeAll() {
	t.mu.Lock()
	t.closed = true
	all := make([]*bipChannel, 0, len(t.chans)+len(t.draining))
	for _, ch := range t.chans {
		all = append(all, ch)
	}
	for ch := range t.draining {
		all = append(all, ch)
	}
	t.chans = map[int]*bipChannel{}
	t.draining = map[*bipChannel]struct{}{}
	t.mu.Unlock()
	for _, ch := range all {
		ch.shutdown("", false)
	}
}

// droppedDatagram counts an oversize UDP datagram and logs the drops at most
// every dropLogEvery.
func (t *bipTunnel) droppedDatagram(n int) {
	t.mu.Lock()
	t.dropped++
	now := time.Now()
	if now.Sub(t.lastDropLog) < dropLogEvery {
		t.mu.Unlock()
		return
	}
	count := t.dropped
	t.dropped, t.lastDropLog = 0, now
	t.mu.Unlock()
	t.c.g.logger.Info("device tunnel: UDP datagrams larger than bip_chunk dropped",
		zap.String("device", t.c.dev.String()), zap.Int("count", count), zap.Int("last_len", n))
}

// idleLoop closes channels without traffic for BIPIdle.
func (t *bipTunnel) idleLoop() {
	idle := t.c.g.cfg.BIPIdle
	tick := min(max(idle/4, 10*time.Millisecond), 30*time.Second)
	tk := time.NewTicker(tick)
	defer tk.Stop()
	for {
		select {
		case <-t.c.readDone:
			return
		case <-tk.C:
			cut := time.Now().Add(-idle).UnixNano()
			t.mu.Lock()
			var stale []*bipChannel
			for _, ch := range t.chans {
				if ch.lastActive.Load() != 0 && ch.lastActive.Load() < cut {
					stale = append(stale, ch)
				}
			}
			t.mu.Unlock()
			for _, ch := range stale {
				ch.shutdown("idle", true)
			}
		}
	}
}

func (ch *bipChannel) touch() { ch.lastActive.Store(time.Now().UnixNano()) }

func (ch *bipChannel) signal() {
	select {
	case ch.wake <- struct{}{}:
	default:
	}
}

// shutdown closes the channel once; with notify the device gets bip.close.
// The channel id is free again before bip.close goes out, and nothing more
// is sent for the channel after it (data and acks are sent under ch.mu while
// the channel is not shut).
func (ch *bipChannel) shutdown(reason string, notify bool) {
	ch.t.remove(ch)
	ch.mu.Lock()
	if ch.shut {
		ch.mu.Unlock()
		return
	}
	ch.shut = true
	ch.cond.Broadcast()
	sock := ch.sock
	if notify && !ch.closeReq { // never for a channel the device closed
		ch.t.c.send(msgBIPClose{Type: "bip.close", Channel: ch.id, Reason: reason})
	}
	ch.mu.Unlock()
	close(ch.done)
	if sock != nil {
		_ = sock.Close()
	}
}

// writeLoop writes device data to the socket and acknowledges it.
func (ch *bipChannel) writeLoop() {
	for {
		select {
		case <-ch.wake:
		case <-ch.done:
			return
		}
		for {
			ch.mu.Lock()
			items := ch.pending
			ch.pending = nil
			closeReq := ch.closeReq
			ch.mu.Unlock()
			for _, b := range items {
				if !ch.t.rate.wait(len(b), ch.done) {
					return
				}
				_ = ch.sock.SetWriteDeadline(time.Now().Add(30 * time.Second))
				if _, err := ch.sock.Write(b); err != nil {
					ch.shutdown("error", !closeReq)
					return
				}
				ch.t.countBytes("up", len(b))
				ch.touch()
				ch.mu.Lock()
				ch.recvUnacked -= len(b)
				if !ch.closeReq && !ch.shut {
					ch.t.c.send(msgBIPAck{Type: "bip.ack", Channel: ch.id, Bytes: len(b)})
				}
				ch.mu.Unlock()
			}
			if closeReq {
				ch.shutdown("", false)
				return
			}
			if len(items) == 0 {
				break
			}
		}
	}
}

// readLoop sends socket data to the device within the credit window.
func (ch *bipChannel) readLoop() {
	cfg := ch.t.c.g.cfg
	udp := ch.transport == "udp"
	size := cfg.BIPChunk
	if udp {
		size = 65536
	}
	buf := make([]byte, size)
	for {
		need := 1
		if udp {
			need = cfg.BIPChunk
		}
		ch.mu.Lock()
		for !ch.shut && cfg.BIPWindow-ch.sentUnacked < need {
			ch.cond.Wait()
		}
		if ch.shut {
			ch.mu.Unlock()
			return
		}
		avail := cfg.BIPWindow - ch.sentUnacked
		ch.mu.Unlock()

		var n int
		var err error
		if udp {
			n, err = ch.sock.Read(buf)
		} else {
			n, err = ch.sock.Read(buf[:min(cfg.BIPChunk, avail)])
		}
		if n > 0 {
			// Every byte received counts against the rate, dropped or not.
			if !ch.t.rate.wait(n, ch.done) {
				return
			}
			if udp && n > cfg.BIPChunk {
				ch.t.droppedDatagram(n)
			} else {
				ch.mu.Lock()
				if ch.shut {
					ch.mu.Unlock()
					return
				}
				if !ch.closeReq { // after the device closed the channel: discard
					ch.sentUnacked += n
					ch.t.c.send(msgBIPData{Type: "bip.data", Channel: ch.id, Data: base64.StdEncoding.EncodeToString(buf[:n])})
				}
				ch.mu.Unlock()
				ch.t.countBytes("down", n)
				ch.touch()
			}
		}
		if err != nil {
			reason := "error"
			if errors.Is(err, io.EOF) {
				reason = "remote"
			}
			ch.shutdown(reason, true)
			return
		}
	}
}

// byteRate is a token bucket in bytes per second.
type byteRate struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newByteRate(perSecond, burst int) *byteRate {
	return &byteRate{rate: float64(perSecond), burst: float64(burst), tokens: float64(burst), last: time.Now()}
}

// wait takes n bytes, sleeping while the bucket is empty; false if done closed.
func (b *byteRate) wait(n int, done <-chan struct{}) bool {
	for {
		b.mu.Lock()
		now := time.Now()
		b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
		b.last = now
		need := min(float64(n), b.burst)
		if b.tokens >= need {
			b.tokens -= float64(n)
			b.mu.Unlock()
			return true
		}
		d := time.Duration((need - b.tokens) / b.rate * float64(time.Second))
		b.mu.Unlock()
		select {
		case <-time.After(d):
		case <-done:
			return false
		}
	}
}
