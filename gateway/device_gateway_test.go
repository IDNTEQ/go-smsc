package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
)

// wait is the ceiling for anything a test waits for; the configured
// timeouts are much shorter, this only absorbs a slow CI machine.
const wait = 5 * time.Second

const (
	devMSISDN = "99910000096"
	devICCID  = "89999010000000000996"
	devIMSI   = "001010000000096"
)

var otaPacket = []byte{0x02, 0x70, 0x00, 0x00, 0x28, 0x15, 0x06, 0x03, 0x03, 0xb0, 0x00, 0x11}

// devTest is an engine bound to the gateway over SMPP, an MT route "9991" to
// the device pool, and a device gateway on loopback.
type devTest struct {
	t      *testing.T
	gw     *DeviceGateway
	ds     *DeviceStore
	router *Router
	srv    *Server
	pm     *PoolManager
	store  *MessageStore
	engine *smpp.Client
	got    chan *smpp.Deliver
	url    string
	logs   *observer.ObservedLogs
	logger *zap.Logger

	dev   *Device
	token string
}

func newDevTest(t *testing.T, mod func(*DeviceConfig)) *devTest {
	t.Helper()
	return newDevTestAt(t, "", pgtest.URL(t), mod)
}

// newDevTestAt does that for one of several instances.
func newDevTestAt(t *testing.T, instance, url string, mod func(*DeviceConfig)) *devTest {
	t.Helper()
	obs, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(zapcore.NewTee(zaptest.NewLogger(t).Core(), obs))
	store := openStoreAs(t, url, cmp.Or(instance, "test"), logger)
	cfg := Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)), ForwardQueueSize: 100,
		ReconnectGraceSec: 5, RejectReceiptWaitMs: 100}
	router := NewRouter(store, newTestMetrics(), cfg, logger)
	pm := NewPoolManager(router.HandleDeliver, logger)
	router.SetPoolManager(pm)
	ds, err := NewDeviceStore(store)
	if err != nil {
		t.Fatal(err)
	}
	dc := DeviceConfig{Addrs: []string{"127.0.0.1:0"}, MTTimeout: 600 * time.Millisecond, Hold: time.Second,
		Heartbeat: 10 * time.Second, HelloTimeout: 3 * time.Second, ExpiryCheck: 100 * time.Millisecond}
	if mod != nil {
		mod(&dc)
	}
	gw, err := NewDeviceGateway(dc, ds, router.HandleDeliver, newTestMetrics(), logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := pm.AddSubmitter(DevicePoolName, gw.Submitter()); err != nil {
		t.Fatal(err)
	}
	router.SetMTRoutes([]*MTRoute{{Prefix: "9991", Strategy: "failover", Pools: []RoutePool{{Name: DevicePoolName}}}})
	router.StartForwardWorkers(2)
	// After the server and the device gateway stop, before the store closes
	// (the order of main): a delivery still in progress reads the store.
	t.Cleanup(router.StopDeliveries)

	srv := NewServer(cfg, testAccounts(t, store, "engine:secret"), newTestMetrics(), logger)
	srv.SetRouter(router)
	router.SetServer(srv)
	router.SetDevices(gw)
	if instance != "" {
		if err := router.RecoverDeliveries(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go router.RunRetryLoop(ctx, 200*time.Millisecond, time.Hour)
		go router.RunSubmitRetryLoop(ctx, 50*time.Millisecond)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	if err := gw.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gw.Stop)

	h := &devTest{t: t, gw: gw, ds: ds, router: router, srv: srv, pm: pm, store: store,
		got: make(chan *smpp.Deliver, 16), logs: logs, logger: logger,
		url: "ws://" + gw.Addrs()[0].String() + DevicePath}
	_, port, _ := net.SplitHostPort(cfg.ListenAddr)
	var p int
	_, _ = fmt.Sscan(port, &p)
	h.engine = smpp.NewClient(smpp.Config{Host: "127.0.0.1", Port: p, SystemID: "engine", Password: "secret",
		SourceAddr: "99900050", SourceAddrTON: 1, SourceAddrNPI: 1, EnquireLinkSec: 30},
		func(d *smpp.Deliver) error { h.got <- d; return nil }, logger)
	if err := h.engine.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.engine.Close() })

	if devs := ds.List(); len(devs) > 0 { // created at another instance
		h.dev = devs[0]
		return h
	}
	h.dev, h.token, err = ds.Create(DeviceSpec{Name: "card 96", MSISDN: devMSISDN, ICCID: devICCID, IMSI: devIMSI})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// submit sends an OTA packet from the engine and returns the gateway id.
func (h *devTest) submit(dst string) string {
	h.t.Helper()
	resp, err := h.engine.Submit(&smpp.SubmitRequest{MSISDN: dst, DestTON: 1, DestNPI: 1, ESMClass: 0x40,
		ProtocolID: 0x7f, DataCoding: 0xf6, Payload: otaPacket, RegisterDLR: true})
	if err != nil || resp.Error != nil {
		h.t.Fatalf("submit: %v %v", err, resp)
	}
	return resp.MessageID
}

// deliver waits for the next deliver_sm at the engine.
func (h *devTest) deliver() *smpp.Deliver {
	h.t.Helper()
	select {
	case d := <-h.got:
		return d
	case <-time.After(wait):
		h.t.Fatal("nothing reached the engine")
	}
	return nil
}

func (h *devTest) noDeliver(d time.Duration) {
	h.t.Helper()
	select {
	case x := <-h.got:
		h.t.Fatalf("unexpected deliver_sm at the engine: %q", x.Payload)
	case <-time.After(d):
	}
}

// receipt waits for a receipt for gwID and checks its stat and err.
func (h *devTest) receipt(gwID, stat, errCode string) *smpp.Deliver {
	h.t.Helper()
	d := h.deliver()
	r := smpp.ParseDLRReceipt(string(d.Payload))
	if !smpp.IsDLR(d.ESMClass) || r == nil || d.ReceiptMessageID() != gwID || r.Status != stat || r.ErrorCode != errCode {
		h.t.Fatalf("receipt %q (id %q), want id %s stat %s err %s", d.Payload, d.ReceiptMessageID(), gwID, stat, errCode)
	}
	if d.SourceAddr != devMSISDN {
		h.t.Fatalf("receipt source_addr %q", d.SourceAddr)
	}
	return d
}

// fakeDev is the app side of a device connection.
type fakeDev struct {
	t   *testing.T
	ws  *websocket.Conn
	in  chan []byte
	err error
}

func (h *devTest) dial(token string, mod func(*websocket.DialOptions)) (*fakeDev, *http.Response, error) {
	opts := &websocket.DialOptions{Subprotocols: []string{deviceSubprotocol},
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}}
	if mod != nil {
		mod(opts)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, h.url, opts)
	if err != nil {
		return nil, resp, err
	}
	ws.SetReadLimit(1 << 20)
	f := &fakeDev{t: h.t, ws: ws, in: make(chan []byte, 256)}
	go func() {
		for {
			_, data, err := ws.Read(context.Background())
			if err != nil {
				f.err = err
				close(f.in)
				return
			}
			f.in <- data
		}
	}()
	h.t.Cleanup(func() { _ = ws.CloseNow() })
	return f, resp, nil
}

// connect dials with the test token and says hello; it returns the welcome.
func (h *devTest) connect(extra map[string]any) (*fakeDev, map[string]any) {
	h.t.Helper()
	f, _, err := h.dial(h.token, nil)
	if err != nil {
		h.t.Fatalf("dial: %v", err)
	}
	return f, f.hello(extra)
}

func (f *fakeDev) hello(extra map[string]any) map[string]any {
	f.t.Helper()
	m := map[string]any{"type": "hello", "id": "d-1", "protocol": 1,
		"client": map[string]any{"name": "test", "version": "0"},
		"card":   map[string]any{"iccid": devICCID + "F", "imsi": devIMSI},
		"bip":    map[string]any{"tunnel": true, "channels": 7}}
	for k, v := range extra {
		m[k] = v
	}
	f.send(m)
	w := f.expect("welcome")
	if w["re"] != "d-1" || w["msisdn"] != devMSISDN {
		f.t.Fatalf("welcome %v", w)
	}
	return w
}

func (f *fakeDev) send(v any) {
	f.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := f.ws.Write(ctx, websocket.MessageText, data); err != nil {
		f.t.Fatalf("write: %v", err)
	}
}

func (f *fakeDev) next(d time.Duration) (map[string]any, bool) {
	f.t.Helper()
	select {
	case data, ok := <-f.in:
		if !ok {
			f.t.Fatalf("connection closed: %v", f.err)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			f.t.Fatal(err)
		}
		return m, true
	case <-time.After(d):
		return nil, false
	}
}

func (f *fakeDev) expect(typ string) map[string]any {
	f.t.Helper()
	m, ok := f.next(wait)
	if !ok {
		f.t.Fatalf("no %s", typ)
	}
	if m["type"] != typ {
		f.t.Fatalf("got %v, want %s", m, typ)
	}
	return m
}

func (f *fakeDev) nothing(d time.Duration) {
	f.t.Helper()
	if m, ok := f.next(d); ok {
		f.t.Fatalf("unexpected message %v", m)
	}
}

// closeCode waits for the gateway to close and returns the close code.
func (f *fakeDev) closeCode() websocket.StatusCode {
	f.t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case _, ok := <-f.in:
			if !ok {
				return websocket.CloseStatus(f.err)
			}
		case <-deadline:
			f.t.Fatal("connection still open")
		}
	}
}

func TestDeviceGateway_MTDeliveredReceipt(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.SCAddress = "99900040" })
	f, w := h.connect(nil)
	limits := w["limits"].(map[string]any)
	if w["resumed"] != false || limits["max_frame"] != float64(65536) || limits["mt_queue"] != float64(16) ||
		limits["mt_timeout_ms"] != float64(600) || w["bip"].(map[string]any)["tunnel"] != false {
		t.Fatalf("welcome %v", w)
	}

	gwID := h.submit(devMSISDN)
	mt := f.expect("sms.mt")
	if mt["id"] != "g-1" || mt["sc"] != "99900040" || mt["expires_ms"] != float64(600) {
		t.Fatalf("sms.mt %v", mt)
	}
	tpdu := mustHex(t, mt["tpdu"].(string))
	if tpdu[0] != 0x44 || !bytes.HasSuffix(tpdu, append([]byte{byte(len(otaPacket))}, otaPacket...)) ||
		!bytes.Equal(tpdu[1:9], mustHex(t, "0891990900057ff6")) {
		t.Fatalf("SMS-DELIVER %x", tpdu)
	}
	report := "40077ff629027100002412b00011"
	f.send(map[string]any{"type": "sms.mt.result", "re": "g-1", "outcome": "rp-ack", "report": strings.ToUpper(report)})
	d := h.receipt(gwID, "DELIVRD", "000")
	if !bytes.Equal(d.TLVs[0x1400], mustHex(t, report)) {
		t.Fatalf("TLV 0x1400 %x", d.TLVs[0x1400])
	}
	if st := h.gw.State(h.dev.ID); !st.Connected || st.InFlight != 0 || st.Queued != 0 {
		t.Fatalf("state %+v", st)
	}
	// A second result for the same id is unknown.
	f.send(map[string]any{"type": "sms.mt.result", "re": "g-1", "outcome": "rp-ack"})
	if e := f.expect("error"); e["code"] != "unknown_id" || e["re"] != "g-1" {
		t.Fatalf("error %v", e)
	}
}

func TestDeviceGateway_MTRPError(t *testing.T) {
	h := newDevTest(t, nil)
	f, _ := h.connect(nil)
	gwID := h.submit(devMSISDN)
	mt := f.expect("sms.mt")
	f.send(map[string]any{"type": "sms.mt.result", "re": mt["id"], "outcome": "rp-error", "cause": 111, "report": "00d500"})
	d := h.receipt(gwID, "UNDELIV", "111")
	if !bytes.Equal(d.TLVs[0x1400], []byte{0x00, 0xd5, 0x00}) || !bytes.Equal(d.TLVs[smpp.TagMessageState], []byte{5}) {
		t.Fatalf("TLVs %v", d.TLVs)
	}
}

func TestDeviceGateway_MTTimeout(t *testing.T) {
	h := newDevTest(t, nil)
	f, _ := h.connect(nil)
	gwID := h.submit(devMSISDN)
	mt := f.expect("sms.mt")
	d := h.receipt(gwID, "UNDELIV", "998")
	if _, has := d.TLVs[0x1400]; has {
		t.Fatal("timeout receipt with a report")
	}
	f.send(map[string]any{"type": "sms.mt.result", "re": mt["id"], "outcome": "rp-ack"})
	if e := f.expect("error"); e["code"] != "unknown_id" {
		t.Fatalf("late result: %v", e)
	}
}

func TestDeviceGateway_OfflineHold(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.Hold = 1500 * time.Millisecond })

	// Never connects: err 999 after the hold time.
	gwID := h.submit(devMSISDN)
	start := time.Now()
	h.receipt(gwID, "UNDELIV", "999")
	if el := time.Since(start); el < time.Second {
		t.Fatalf("offline receipt after %v, before the hold time", el)
	}

	// Connects within the hold time: the queued MT is sent.
	gwID = h.submit(devMSISDN)
	waitFor(t, func() bool { return h.gw.State(h.dev.ID).Queued == 1 })
	f, _ := h.connect(nil)
	mt := f.expect("sms.mt")
	f.send(map[string]any{"type": "sms.mt.result", "re": mt["id"], "outcome": "rp-ack"})
	h.receipt(gwID, "DELIVRD", "000")
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDeviceGateway_ResumeResendsSameID(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.MTTimeout, c.Hold = 3*time.Second, 5*time.Second })
	a, w := h.connect(nil)
	gwID := h.submit(devMSISDN)
	mt := a.expect("sms.mt")
	_ = a.ws.CloseNow() // link drops before the result
	waitFor(t, func() bool { return !h.gw.State(h.dev.ID).Connected })

	b, w2 := h.connect(map[string]any{"resume": map[string]any{"session": w["session"]}})
	if w2["resumed"] != true || w2["session"] != w["session"] {
		t.Fatalf("resume welcome %v", w2)
	}
	again := b.expect("sms.mt")
	if again["id"] != mt["id"] || again["tpdu"] != mt["tpdu"] {
		t.Fatalf("re-sent MT %v, first %v", again, mt)
	}
	b.send(map[string]any{"type": "sms.mt.result", "re": again["id"], "outcome": "rp-ack"})
	h.receipt(gwID, "DELIVRD", "000")
	h.noDeliver(200 * time.Millisecond)
}

func TestDeviceGateway_NewSessionFailsUnansweredMT(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.MTTimeout, c.Hold = 3*time.Second, 5*time.Second })
	a, w := h.connect(nil)
	gwID := h.submit(devMSISDN)
	a.expect("sms.mt")
	_ = a.ws.CloseNow()
	waitFor(t, func() bool { return !h.gw.State(h.dev.ID).Connected })
	_, w2 := h.connect(nil) // no resume: the card may have the MT, so it is not sent again
	if w2["resumed"] != false || w2["session"] == w["session"] {
		t.Fatalf("welcome %v", w2)
	}
	h.receipt(gwID, "UNDELIV", "998")
}

func TestDeviceGateway_MOReachesEngine(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.MOPerMinute = 2 })
	f, _ := h.connect(nil)
	por := "027100000e0a000000000000000000000000"
	// SMS-SUBMIT: UDHI, TP-DA 99900050 international, PID 7F, DCS F6.
	tpdu := "41 05 08 91 99 09 00 05 7f f6 12" + por
	f.send(map[string]any{"type": "sms.mo", "id": "d-5", "tpdu": strings.ReplaceAll(tpdu, " ", "")})
	if r := f.expect("sms.mo.result"); r["re"] != "d-5" || r["outcome"] != "rp-ack" {
		t.Fatalf("sms.mo.result %v", r)
	}
	d := h.deliver()
	if smpp.IsDLR(d.ESMClass) || d.SourceAddr != devMSISDN || d.DestAddr != "99900050" || d.ESMClass != 0x40 ||
		d.ProtocolID != 0x7f || d.DataCoding != 0xf6 || !bytes.Equal(d.Payload, mustHex(t, por)) {
		t.Fatalf("MO at the engine %+v", d)
	}

	f.send(map[string]any{"type": "sms.mo", "id": "d-6", "tpdu": "00ff"})
	if r := f.expect("sms.mo.result"); r["outcome"] != "rp-error" || r["cause"] != float64(96) {
		t.Fatalf("malformed MO: %v", r)
	}
	f.send(map[string]any{"type": "sms.mo", "id": "d-7", "tpdu": strings.ReplaceAll(tpdu, " ", "")})
	if r := f.expect("sms.mo.result"); r["outcome"] != "rp-error" || r["cause"] != float64(42) {
		t.Fatalf("MO over the rate: %v", r)
	}
	h.noDeliver(100 * time.Millisecond)
}

// startEcho serves TCP: it echoes data, closes on "quit", and reports each
// connection the client closed (or reset) on closed.
func startEcho(t *testing.T) (string, chan struct{}) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	closed := make(chan struct{}, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				buf := make([]byte, 1024)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						if string(buf[:n]) == "quit" {
							return
						}
						_, _ = c.Write(buf[:n])
					}
					if err != nil { // EOF, or a reset if unread data was left behind
						select {
						case closed <- struct{}{}:
						default:
						}
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), closed
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// collect reads messages until done says so; it indexes them by type and
// concatenates bip.data (TCP may split an echo).
func (f *fakeDev) collect(done func(byType map[string]map[string]any, data string) bool) (map[string]map[string]any, string) {
	f.t.Helper()
	byType := map[string]map[string]any{}
	data := ""
	for !done(byType, data) {
		m, ok := f.next(wait)
		if !ok {
			f.t.Fatalf("incomplete: %v %q", byType, data)
		}
		if m["type"] == "bip.data" {
			raw, _ := base64.StdEncoding.DecodeString(m["data"].(string))
			data += string(raw)
		}
		byType[m["type"].(string)] = m
	}
	return byType, data
}

// ackAndEcho waits for the ack of want and its echo.
func ackAndEcho(want string) func(map[string]map[string]any, string) bool {
	return func(b map[string]map[string]any, data string) bool {
		return b["bip.ack"] != nil && len(data) >= len(want)
	}
}

func TestDeviceGateway_BIPTunnelFlowControl(t *testing.T) {
	echo, closed := startEcho(t)
	h := newDevTest(t, func(c *DeviceConfig) {
		c.TunnelTargets = []string{echo}
		c.TunnelDefault = echo
		c.BIPWindow = 8
		c.BIPChunk = 4
	})
	f, w := h.connect(nil)
	if bip := w["bip"].(map[string]any); bip["tunnel"] != true || bip["default_target"] != echo {
		t.Fatalf("welcome bip %v", bip)
	}
	f.send(map[string]any{"type": "bip.open", "id": "d-9", "channel": 1, "transport": "tcp", "host": "", "port": 0, "buffer": 1400})
	if o := f.expect("bip.opened"); o["re"] != "d-9" || o["channel"] != float64(1) || o["target"] != echo {
		t.Fatalf("bip.opened %v", o)
	}

	// Two chunks fill the window towards the device.
	for _, s := range []string{"abcd", "efgh"} {
		f.send(map[string]any{"type": "bip.data", "channel": 1, "data": b64(s)})
		msgs, data := f.collect(ackAndEcho(s))
		if msgs["bip.ack"]["bytes"] != float64(4) || data != s {
			t.Fatalf("after %q: %v %q", s, msgs, data)
		}
	}
	// The echo of a third chunk waits until the device acknowledges.
	f.send(map[string]any{"type": "bip.data", "channel": 1, "data": b64("ijkl")})
	if a := f.expect("bip.ack"); a["bytes"] != float64(4) {
		t.Fatalf("bip.ack %v", a)
	}
	f.nothing(300 * time.Millisecond)
	f.send(map[string]any{"type": "bip.ack", "channel": 1, "bytes": 4})
	if d := f.expect("bip.data"); d["data"] != b64("ijkl") {
		t.Fatalf("bip.data %v", d)
	}

	// The card closes the channel: the target sees the close.
	f.send(map[string]any{"type": "bip.close", "channel": 1, "reason": "card"})
	select {
	case <-closed:
	case <-time.After(wait):
		t.Fatal("target connection not closed")
	}

	// The target closes: the device gets bip.close remote.
	f.send(map[string]any{"type": "bip.open", "id": "d-10", "channel": 2, "transport": "tcp", "host": "127.0.0.1",
		"port": h.portOf(echo)})
	f.expect("bip.opened")
	f.send(map[string]any{"type": "bip.data", "channel": 2, "data": b64("quit")})
	// The ack of "quit" may come before the close (or not at all); nothing
	// for the channel comes after it.
	msgs, _ := f.collect(func(b map[string]map[string]any, _ string) bool { return b["bip.close"] != nil })
	if msgs["bip.close"]["reason"] != "remote" || msgs["bip.close"]["channel"] != float64(2) {
		t.Fatalf("remote close: %v", msgs)
	}

	// Acknowledging bytes never sent breaks flow control: 4400.
	f.send(map[string]any{"type": "bip.open", "id": "d-11", "channel": 3, "transport": "tcp"})
	f.expect("bip.opened")
	f.send(map[string]any{"type": "bip.ack", "channel": 3, "bytes": 100})
	f.expect("error")
	if code := f.closeCode(); code != closeProtocol {
		t.Fatalf("close %d, want 4400", code)
	}
}

func (h *devTest) portOf(addr string) int {
	_, p, _ := net.SplitHostPort(addr)
	var n int
	_, _ = fmt.Sscan(p, &n)
	return n
}

func TestDeviceGateway_BIPIdleAndUDP(t *testing.T) {
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = udp.WriteTo(buf[:n], from)
		}
	}()
	target := udp.LocalAddr().String()
	h := newDevTest(t, func(c *DeviceConfig) {
		c.TunnelTargets = []string{target}
		c.BIPIdle = 300 * time.Millisecond
	})
	f, _ := h.connect(nil)
	f.send(map[string]any{"type": "bip.open", "id": "d-1u", "channel": 4, "transport": "udp", "host": "127.0.0.1", "port": h.portOf(target)})
	f.expect("bip.opened")
	f.send(map[string]any{"type": "bip.data", "channel": 4, "data": b64("datagram")})
	if _, data := f.collect(ackAndEcho("datagram")); data != "datagram" {
		t.Fatalf("UDP echo %q", data)
	}
	f.send(map[string]any{"type": "bip.ack", "channel": 4, "bytes": 8})
	if c := f.expect("bip.close"); c["reason"] != "idle" || c["channel"] != float64(4) {
		t.Fatalf("idle close %v", c)
	}
}

func TestDeviceGateway_TunnelTargets(t *testing.T) {
	echo, _ := startEcho(t)
	h := newDevTest(t, func(c *DeviceConfig) {
		c.TunnelTargets = []string{echo}
		c.BIPChannels = 1
	})
	f, _ := h.connect(nil)
	// Not in the list, no redirect: refused without dialling.
	f.send(map[string]any{"type": "bip.open", "id": "d-2", "channel": 1, "transport": "tcp", "host": "10.9.9.9", "port": 443})
	if e := f.expect("bip.error"); e["code"] != "not_allowed" || e["re"] != "d-2" {
		t.Fatalf("bip.error %v", e)
	}
	// No address and no default target.
	f.send(map[string]any{"type": "bip.open", "id": "d-3", "channel": 1, "transport": "tcp"})
	if e := f.expect("bip.error"); e["code"] != "not_allowed" {
		t.Fatalf("bip.error %v", e)
	}
	// A name the card sent is compared, never resolved.
	f.send(map[string]any{"type": "bip.open", "id": "d-4", "channel": 1, "transport": "tcp", "host": "localhost", "port": h.portOf(echo)})
	if e := f.expect("bip.error"); e["code"] != "not_allowed" {
		t.Fatalf("bip.error %v", e)
	}
	f.send(map[string]any{"type": "bip.open", "id": "d-5", "channel": 1, "transport": "tcp", "host": "127.0.0.1", "port": h.portOf(echo)})
	f.expect("bip.opened")
	f.send(map[string]any{"type": "bip.open", "id": "d-6", "channel": 1, "transport": "tcp", "host": "127.0.0.1", "port": h.portOf(echo)})
	if e := f.expect("bip.error"); e["code"] != "busy" {
		t.Fatalf("bip.error %v", e)
	}
	f.send(map[string]any{"type": "bip.open", "id": "d-7", "channel": 2, "transport": "tcp", "host": "127.0.0.1", "port": h.portOf(echo)})
	if e := f.expect("bip.error"); e["code"] != "limit" {
		t.Fatalf("bip.error %v", e)
	}

	// Redirect (labs): an unlisted address goes to the default target.
	h2 := newDevTest(t, func(c *DeviceConfig) {
		c.TunnelDefault = echo
		c.TunnelRedirect = true
	})
	f2, _ := h2.connect(nil)
	f2.send(map[string]any{"type": "bip.open", "id": "d-8", "channel": 1, "transport": "tcp", "host": "127.0.0.1", "port": 8443})
	if o := f2.expect("bip.opened"); o["target"] != echo {
		t.Fatalf("redirect %v", o)
	}

	// A token with the tunnel off.
	off := false
	_, token, err := h2.ds.Create(DeviceSpec{Name: "no tunnel", MSISDN: "99910000097", Tunnel: &off})
	if err != nil {
		t.Fatal(err)
	}
	f3, _, err := h2.dial(token, nil)
	if err != nil {
		t.Fatal(err)
	}
	f3.send(map[string]any{"type": "hello", "id": "d-1", "protocol": 1})
	if w := f3.expect("welcome"); w["bip"].(map[string]any)["tunnel"] != false {
		t.Fatalf("welcome %v", w)
	}
	f3.send(map[string]any{"type": "bip.open", "id": "d-9", "channel": 1, "transport": "tcp"})
	if e := f3.expect("bip.error"); e["code"] != "disabled" {
		t.Fatalf("bip.error %v", e)
	}
}

func TestDeviceGateway_ReplacedConnection(t *testing.T) {
	h := newDevTest(t, nil)
	a, _ := h.connect(nil)
	b, _ := h.connect(nil)
	if code := a.closeCode(); code != closeReplaced {
		t.Fatalf("older connection closed with %d, want 4409", code)
	}
	gwID := h.submit(devMSISDN)
	mt := b.expect("sms.mt")
	b.send(map[string]any{"type": "sms.mt.result", "re": mt["id"], "outcome": "rp-ack"})
	h.receipt(gwID, "DELIVRD", "000")
}

func TestDeviceGateway_Revoked(t *testing.T) {
	h := newDevTest(t, nil)
	f, _ := h.connect(nil)
	if _, err := h.gw.Revoke(h.dev.ID); err != nil {
		t.Fatal(err)
	}
	if code := f.closeCode(); code != closeRevoked {
		t.Fatalf("close %d, want 4410", code)
	}
	_, resp, err := h.dial(h.token, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token: %v %v", err, resp)
	}
}

func TestDeviceGateway_Expired(t *testing.T) {
	h := newDevTest(t, nil)
	soon := time.Now().Add(1500 * time.Millisecond)
	_, token, err := h.ds.Create(DeviceSpec{Name: "short", MSISDN: "99910000097", ExpiresAt: &soon})
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := h.dial(token, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.send(map[string]any{"type": "hello", "id": "d-1", "protocol": 1})
	f.expect("welcome")
	if code := f.closeCode(); code != closeRevoked {
		t.Fatalf("close %d, want 4410", code)
	}
}

func TestDeviceGateway_FrameRules(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) {
		c.MaxFrame = 1024
		c.HelloTimeout = 300 * time.Millisecond
		c.FramesPerSecond = 5
		c.FrameRateGrace = time.Second
	})
	ctx := context.Background()

	t.Run("oversize 4413", func(t *testing.T) {
		f, _ := h.connect(nil)
		_ = f.ws.Write(ctx, websocket.MessageText, bytes.Repeat([]byte(" "), 2000))
		if code := f.closeCode(); code != closeTooLarge {
			t.Fatalf("close %d, want 4413", code)
		}
	})
	t.Run("binary 1003", func(t *testing.T) {
		f, _ := h.connect(nil)
		_ = f.ws.Write(ctx, websocket.MessageBinary, []byte{1, 2, 3})
		if code := f.closeCode(); code != websocket.StatusUnsupportedData {
			t.Fatalf("close %d, want 1003", code)
		}
	})
	t.Run("no hello 4408", func(t *testing.T) {
		f, _, err := h.dial(h.token, nil)
		if err != nil {
			t.Fatal(err)
		}
		if code := f.closeCode(); code != closeNoHello {
			t.Fatalf("close %d, want 4408", code)
		}
	})
	t.Run("first message not hello 4400", func(t *testing.T) {
		f, _, err := h.dial(h.token, nil)
		if err != nil {
			t.Fatal(err)
		}
		f.send(map[string]any{"type": "sms.mo", "id": "d-1"})
		if e := f.expect("error"); e["code"] != "bad_message" {
			t.Fatalf("error %v", e)
		}
		if code := f.closeCode(); code != closeProtocol {
			t.Fatalf("close %d, want 4400", code)
		}
	})
	t.Run("identity mismatch 4403", func(t *testing.T) {
		f, _, err := h.dial(h.token, nil)
		if err != nil {
			t.Fatal(err)
		}
		f.send(map[string]any{"type": "hello", "id": "d-1", "protocol": 1, "card": map[string]any{"iccid": "89999010000000000997"}})
		if e := f.expect("error"); e["code"] != "identity_mismatch" || e["re"] != "d-1" {
			t.Fatalf("error %v", e)
		}
		if code := f.closeCode(); code != closeIdentity {
			t.Fatalf("close %d, want 4403", code)
		}
	})
	t.Run("unknown type keeps the connection", func(t *testing.T) {
		f, _ := h.connect(nil)
		f.send(map[string]any{"type": "sms.fancy", "id": "d-2", "extra": true})
		if e := f.expect("error"); e["code"] != "unknown_type" || e["re"] != "d-2" {
			t.Fatalf("error %v", e)
		}
		f.send(map[string]any{"type": "sms.mt.result", "re": "g-99", "outcome": "rp-ack"})
		if e := f.expect("error"); e["code"] != "unknown_id" {
			t.Fatalf("error %v", e)
		}
	})
	t.Run("frame rate 4429", func(t *testing.T) {
		f, _ := h.connect(nil)
		for range 10 {
			if err := f.ws.Write(ctx, websocket.MessageText, []byte(`{"type":"bip.ack","channel":7,"bytes":1}`)); err != nil {
				break
			}
		}
		if code := f.closeCode(); code != closeRateLimit {
			t.Fatalf("close %d, want 4429", code)
		}
	})
}

func TestDeviceGateway_Authentication(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.AuthFailures = 3 })
	if _, resp, err := h.dial(h.token, func(o *websocket.DialOptions) { o.Subprotocols = nil }); err == nil ||
		resp == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no subprotocol: %v %v", err, resp)
	}
	for i, tok := range []string{"", "dvt_wrong", "nope"} {
		_, resp, err := h.dial(tok, nil)
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("bad token %d: %v %v", i, err, resp)
		}
	}
	// Three failures this minute from 127.0.0.1: even a good token waits.
	_, resp, err := h.dial(h.token, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("after failures: %v %v", err, resp)
	}
}

// TestDeviceGateway_TokenNeverLogged: neither a valid nor a wrong token
// appears in any log entry or field.
func TestDeviceGateway_TokenNeverLogged(t *testing.T) {
	h := newDevTest(t, nil)
	wrong := "dvt_" + strings.Repeat("A", 43)
	_, _, _ = h.dial(wrong, nil)
	f, _ := h.connect(nil)
	gwID := h.submit(devMSISDN)
	mt := f.expect("sms.mt")
	f.send(map[string]any{"type": "sms.mt.result", "re": mt["id"], "outcome": "rp-ack"})
	h.receipt(gwID, "DELIVRD", "000")
	_, mux, jwt := newDeviceAdmin(t, h)
	rr := adminDo(mux, jwt, "POST", "/admin/api/devices", `{"name":"x","msisdn":"99910000097"}`)
	var created DeviceView
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	if created.Token == "" {
		t.Fatalf("create: %s", rr.Body.String())
	}
	for _, e := range h.logs.All() {
		line := e.Message + fmt.Sprint(e.ContextMap())
		for _, tok := range []string{h.token, wrong, created.Token, HashDeviceToken(h.token)} {
			if strings.Contains(line, tok) {
				t.Fatalf("token in log: %s", line)
			}
		}
	}
}

func newDeviceAdmin(t *testing.T, h *devTest) (*AdminAPI, *http.ServeMux, string) {
	t.Helper()
	us := NewAdminUserStore(h.store, []byte("test-jwt-secret"))
	if err := h.store.SetJSON("user:admin", &AdminUser{Username: "admin", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	jwt, err := us.generateJWT("admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	api := NewAdminAPI(h.router, h.pm, NewRouteConfigStore(h.store, testSecretBox), NewAPIKeyStore(h.store), us, nil, newTestMetrics(), h.srv, h.logger)
	api.SetDevices(h.ds, h.gw)
	mux := http.NewServeMux()
	api.RegisterRoutes(mux)
	return api, mux, jwt
}

func adminDo(mux *http.ServeMux, jwt, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func TestDeviceAdminAPI(t *testing.T) {
	h := newDevTest(t, nil)
	_, mux, jwt := newDeviceAdmin(t, h)
	if rr := adminDo(mux, "", "GET", "/admin/api/devices", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("no JWT: %d", rr.Code)
	}
	rr := adminDo(mux, jwt, "POST", "/admin/api/devices", `{"name":"card 97","msisdn":"+99910000097","iccid":"89999010000000000997"}`)
	if rr.Code != http.StatusCreated || rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	var created DeviceView
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil || !strings.HasPrefix(created.Token, "dvt_") ||
		created.MSISDN != "99910000097" || strings.Contains(rr.Body.String(), "token_sha256") {
		t.Fatalf("created %s", rr.Body.String())
	}
	if rr := adminDo(mux, jwt, "POST", "/admin/api/devices", `{"name":"dup","msisdn":"99910000097"}`); rr.Code != http.StatusConflict {
		t.Fatalf("duplicate msisdn: %d", rr.Code)
	}
	if rr := adminDo(mux, jwt, "POST", "/admin/api/devices", `{"name":"bad","msisdn":"12ab"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad msisdn: %d", rr.Code)
	}

	// The new token connects; the list shows it connected and no token.
	f, _, err := h.dial(created.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.send(map[string]any{"type": "hello", "id": "d-1", "protocol": 1, "card": map[string]any{"iccid": "89999010000000000997"}})
	f.expect("welcome")
	rr = adminDo(mux, jwt, "GET", "/admin/api/devices", "")
	if strings.Contains(rr.Body.String(), "dvt_") || strings.Contains(rr.Body.String(), created.Token) {
		t.Fatalf("list leaks a token: %s", rr.Body.String())
	}
	var list []DeviceView
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	found := false
	for _, d := range list {
		if d.ID == created.ID {
			found = d.Connected && d.Session != ""
		}
	}
	if len(list) != 2 || !found {
		t.Fatalf("list %s", rr.Body.String())
	}

	if rr := adminDo(mux, jwt, "DELETE", "/admin/api/devices/"+created.ID, ""); rr.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d", rr.Code)
	}
	if code := f.closeCode(); code != closeRevoked {
		t.Fatalf("close %d, want 4410", code)
	}
	if rr := adminDo(mux, jwt, "DELETE", "/admin/api/devices/"+created.ID, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("second revoke: %d", rr.Code)
	}
}

func TestDeviceGateway_SubmitRefusals(t *testing.T) {
	ds, _ := NewDeviceStore(openTestStore(t))
	gw, err := NewDeviceGateway(DeviceConfig{Addrs: []string{"127.0.0.1:0"}, MTQueue: 2, Hold: time.Minute}, ds, nil, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Stop()
	if _, _, err := ds.Create(DeviceSpec{Name: "x", MSISDN: devMSISDN}); err != nil {
		t.Fatal(err)
	}
	status := func(r *smpp.SubmitResponse) uint32 {
		if r.Error == nil {
			return 0
		}
		return r.Error.(*smpp.StatusError).Status
	}
	body := func(dst string, ud []byte) []byte { return submitBody("1", 1, 1, dst, 0, 0x7f, 0xf6, 1, ud) }
	if s := status(gw.submit(submitBody("1", 1, 1, devMSISDN, 0, 0, 0x05, 1, []byte{1}), nil)); s != smpp.StatusInvDCS {
		t.Fatalf("data_coding 0x05: %x", s)
	}
	if s := status(gw.submit(body("99910000095", []byte{1}), nil)); s != smpp.StatusInvDstAdr {
		t.Fatalf("unknown destination: %x", s)
	}
	if s := status(gw.submit(body(devMSISDN, bytes.Repeat([]byte{1}, 141)), nil)); s != smpp.StatusInvMsgLen {
		t.Fatalf("too long: %x", s)
	}
	if s := status(gw.submit([]byte{0, 1}, nil)); s != smpp.StatusSubmitFail {
		t.Fatalf("malformed: %x", s)
	}
	for i := range 2 {
		if r := gw.submit(body("+"+devMSISDN, []byte{1}), nil); r.Error != nil || !strings.HasPrefix(r.MessageID, "dev-") {
			t.Fatalf("submit %d: %+v", i, r)
		}
	}
	if s := status(gw.submit(body(devMSISDN, []byte{1}), nil)); s != smpp.StatusMsgQFull {
		t.Fatalf("queue full: %x", s)
	}
	if !(&smpp.StatusError{Status: smpp.StatusMsgQFull}).Transient() {
		t.Fatal("ESME_RMSGQFUL must be transient so the router retries")
	}
}

func TestDeviceGateway_PlaintextPolicy(t *testing.T) {
	ds, _ := NewDeviceStore(openTestStore(t))
	newGW := func(cfg DeviceConfig) (*DeviceGateway, error) {
		return NewDeviceGateway(cfg, ds, nil, nil, zap.NewNop())
	}
	for _, addr := range []string{"192.0.2.1:8812", ":8812", "0.0.0.0:8812", "localhost:8812"} {
		if _, err := newGW(DeviceConfig{Addrs: []string{"127.0.0.1:0", addr}}); err == nil || !strings.Contains(err.Error(), "plaintext") {
			t.Fatalf("plaintext on %s accepted: %v", addr, err)
		}
	}
	gw, err := newGW(DeviceConfig{Addrs: []string{"192.0.2.1:8812"}, PlaintextCIDRs: []string{"192.0.2.0/24"}})
	if err != nil {
		t.Fatalf("plaintext inside the CIDR refused: %v", err)
	}
	// A remote address outside loopback and the CIDRs is refused without TLS.
	for remote, want := range map[string]int{"203.0.113.9:5555": http.StatusForbidden, "192.0.2.77:5555": http.StatusUnauthorized,
		"127.0.0.1:5555": http.StatusUnauthorized} {
		req := httptest.NewRequest("GET", DevicePath, nil)
		req.RemoteAddr = remote
		rr := httptest.NewRecorder()
		gw.serveDevice(rr, req)
		if rr.Code != want {
			t.Fatalf("remote %s: %d, want %d", remote, rr.Code, want)
		}
	}
}

func TestDeviceGateway_TLS(t *testing.T) {
	cert, key := writeTestCert(t)
	h := newDevTest(t, func(c *DeviceConfig) {
		c.TLSCertFile, c.TLSKeyFile = cert, key
	})
	h.url = strings.Replace(h.url, "ws://", "wss://", 1)
	insecure := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	f, _, err := h.dial(h.token, func(o *websocket.DialOptions) { o.HTTPClient = insecure })
	if err != nil {
		t.Fatal(err)
	}
	f.hello(nil)
	if _, err := NewDeviceGateway(DeviceConfig{Addrs: []string{"192.0.2.1:8812"}, TLSCertFile: cert, TLSKeyFile: key},
		h.ds, nil, nil, zap.NewNop()); err != nil {
		t.Fatalf("TLS on a public address refused: %v", err)
	}
}

func writeTestCert(t *testing.T) (string, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	_ = os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}), 0o600)
	return cert, key
}

func TestPoolManager_DevicePoolReserved(t *testing.T) {
	pm := NewPoolManager(nil, zap.NewNop())
	if err := pm.Add(context.Background(), &SouthboundPoolConfig{Name: DevicePoolName, Host: "127.0.0.1", Port: 1}); err == nil {
		t.Fatal("SMPP pool named device accepted")
	}
	ds, _ := NewDeviceStore(openTestStore(t))
	gw, _ := NewDeviceGateway(DeviceConfig{Addrs: []string{"127.0.0.1:0"}}, ds, nil, nil, zap.NewNop())
	if err := pm.AddSubmitter(DevicePoolName, gw.Submitter()); err != nil {
		t.Fatal(err)
	}
	if err := pm.Remove(DevicePoolName); err == nil {
		t.Fatal("device pool removed")
	}
	if h := pm.Health(DevicePoolName); !h.Healthy {
		t.Fatal("device pool must be healthy (offline devices are held)")
	}
	tbl := NewMTRouteTable()
	tbl.AddRoute(&MTRoute{Prefix: "9991", Strategy: "failover", Pools: []RoutePool{{Name: DevicePoolName}}})
	if _, name, err := tbl.Resolve(devMSISDN, pm); err != nil || name != DevicePoolName {
		t.Fatalf("resolve: %s %v", name, err)
	}
}

func TestBootstrapFile_Devices(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "b.json")
	hash := HashDeviceToken("dvt_lab-token")
	content := `{"mt_routes":[{"prefix":"99910000096","pools":[{"name":"device"}]}],
		"devices":[{"name":"lab 96","msisdn":"99910000096","iccid":"89999010000000000996","tunnel":true,"token_sha256":"` + hash + `"}]}`
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t)
	ds, _ := NewDeviceStore(store)
	pm := NewPoolManager(nil, zap.NewNop())
	rc := NewRouteConfigStore(store, testSecretBox)
	for range 2 { // idempotent
		res, err := ApplyBootstrapFile(context.Background(), p, pm, rc, ds)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Devices) != 1 || len(res.MTRoutes) != 1 {
			t.Fatalf("result %+v", res)
		}
	}
	if list := ds.List(); len(list) != 1 || list[0].ICCID != "89999010000000000996" {
		t.Fatalf("devices %+v", list)
	}
	if _, err := ds.Authenticate("dvt_lab-token", time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"devices":[{"name":"x","msisdn":"1"}]}`,
		`{"devices":[{"name":"x","msisdn":"1","token_sha256":"zz"}]}`,
		`{"devices":[{"name":"x","msisdn":"1","token_sha256":"` + hash + `"},{"name":"y","msisdn":"1","token_sha256":"` + hash + `"}]}`,
		`{"pools":[{"name":"device","host":"h","port":1}]}`,
	} {
		_ = os.WriteFile(p, []byte(bad), 0o600)
		if _, err := LoadBootstrapFile(p, nil); err == nil {
			t.Fatalf("accepted: %s", bad)
		}
	}
}

func TestAuthLimiter(t *testing.T) {
	now := time.Now()
	l := newAuthLimiter(2, 5, time.Minute)
	a, b := net.ParseIP("192.0.2.1"), net.ParseIP("192.0.2.2")
	l.failed(a, now)
	if l.blocked(a, now) {
		t.Fatal("blocked after one failure")
	}
	l.failed(a, now)
	if !l.blocked(a, now) || l.blocked(b, now) {
		t.Fatal("per-address limit")
	}
	// IPv6 addresses count per /64.
	v6a, v6b, v6c := net.ParseIP("2001:db8:1:2::1"), net.ParseIP("2001:db8:1:2:ffff::9"), net.ParseIP("2001:db8:1:3::1")
	l.failed(v6a, now)
	l.failed(v6b, now)
	if !l.blocked(v6b, now) || l.blocked(v6c, now) {
		t.Fatal("IPv6 /64 grouping")
	}
	// The global budget (5) is spent: everyone waits for the next window, and
	// the table stops growing.
	l.failed(b, now)
	for i := range 100 {
		l.failed(net.IPv4(198, 51, 100, byte(i)), now)
	}
	if !l.blocked(net.ParseIP("203.0.113.1"), now) || len(l.fails) > 5 || l.total != 5 {
		t.Fatalf("global budget: %d entries, total %d", len(l.fails), l.total)
	}
	later := now.Add(time.Minute)
	if l.blocked(a, later) || l.blocked(net.ParseIP("203.0.113.1"), later) || len(l.fails) != 0 {
		t.Fatal("next window not fresh")
	}
}

func TestDeviceGateway_TunnelTargetsLiteralIP(t *testing.T) {
	ds, _ := NewDeviceStore(openTestStore(t))
	newGW := func(targets []string, def string) (*DeviceGateway, error) {
		return NewDeviceGateway(DeviceConfig{Addrs: []string{"127.0.0.1:0"}, TunnelTargets: targets, TunnelDefault: def},
			ds, nil, nil, zap.NewNop())
	}
	for _, bad := range [][]string{{"localhost:8443"}, {"ota.example:8443"}, {"127.0.0.1"}, {"127.0.0.1:0"}, {"[::1]"}} {
		if _, err := newGW(bad, ""); err == nil {
			t.Fatalf("target %v accepted", bad)
		}
	}
	if _, err := newGW(nil, "ota.example:8443"); err == nil {
		t.Fatal("default target name accepted")
	}
	gw, err := newGW([]string{"127.0.0.1:8443", "[::1]:8443"}, "[0:0::1]:9443")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		host string
		port int
		want string
	}{
		{"127.0.0.1", 8443, "127.0.0.1:8443"},
		{"::ffff:127.0.0.1", 8443, "127.0.0.1:8443"},
		{"0:0:0:0:0:0:0:1", 8443, "[::1]:8443"},
		{"", 0, "[::1]:9443"},
		{"localhost", 8443, ""},
		{"127.0.0.1", 8444, ""},
	} {
		if got, _ := gw.pickTarget(c.host, c.port); got != c.want {
			t.Errorf("pickTarget(%q, %d) = %q, want %q", c.host, c.port, got, c.want)
		}
	}
}

// TestDeviceGateway_BIPDraining: a channel the device closed counts against
// bip_channels until its pending data is written, sends nothing more, and is
// cut when the connection goes.
func TestDeviceGateway_BIPDraining(t *testing.T) {
	echo, closed := startEcho(t)
	h := newDevTest(t, func(c *DeviceConfig) {
		c.TunnelTargets = []string{echo}
		c.BIPChannels = 1
		c.BIPChunk = 4
		c.BIPBytesPerSecond = 8 // burst 4 octets: each further chunk waits
	})
	f, _ := h.connect(nil)
	open := func(id string) map[string]any {
		f.send(map[string]any{"type": "bip.open", "id": id, "channel": 1, "transport": "tcp", "host": "127.0.0.1", "port": h.portOf(echo)})
		for {
			m := f.expect2("bip.opened", "bip.error", "bip.data", "bip.ack")
			if m["type"] == "bip.opened" || m["type"] == "bip.error" {
				return m
			}
		}
	}
	if m := open("d-1"); m["type"] != "bip.opened" {
		t.Fatalf("open: %v", m)
	}
	for _, s := range []string{"aaaa", "bbbb", "cccc"} {
		f.send(map[string]any{"type": "bip.data", "channel": 1, "data": b64(s)})
	}
	f.send(map[string]any{"type": "bip.close", "channel": 1, "reason": "card"})
	if m := open("d-2"); m["type"] != "bip.error" || m["code"] != "limit" {
		t.Fatalf("open while draining: %v", m)
	}
	select {
	case <-closed: // drained and closed
	case <-time.After(wait):
		t.Fatal("draining channel never closed")
	}
	waitFor(t, func() bool { return h.gw.State(h.dev.ID).Channels == 0 })
	if m := open("d-3"); m["type"] != "bip.opened" {
		t.Fatalf("open after the drain: %v", m)
	}

	// The connection goes while a channel drains: its socket closes at once.
	for _, s := range []string{"dddd", "eeee", "ffff", "gggg", "hhhh", "iiii"} {
		f.send(map[string]any{"type": "bip.data", "channel": 1, "data": b64(s)})
	}
	f.send(map[string]any{"type": "bip.close", "channel": 1, "reason": "card"})
	waitFor(t, func() bool { return h.gw.State(h.dev.ID).Channels == 1 })
	_ = f.ws.CloseNow()
	select {
	case <-closed:
	case <-time.After(1500 * time.Millisecond): // the drain would take about 3 s
		t.Fatal("draining channel survived the connection")
	}
}

// expect2 returns the next message, which must be one of types.
func (f *fakeDev) expect2(types ...string) map[string]any {
	f.t.Helper()
	m, ok := f.next(wait)
	if !ok {
		f.t.Fatalf("no %v", types)
	}
	for _, typ := range types {
		if m["type"] == typ {
			return m
		}
	}
	f.t.Fatalf("got %v, want one of %v", m, types)
	return nil
}

// TestDeviceGateway_ReplacedConnectionLosesAuthority: the moment a newer
// connection takes over, the older one's tunnel sockets close and its MOs are
// ignored.
func TestDeviceGateway_ReplacedConnectionLosesAuthority(t *testing.T) {
	echo, closed := startEcho(t)
	h := newDevTest(t, func(c *DeviceConfig) { c.TunnelTargets = []string{echo} })
	a, _ := h.connect(nil)
	a.send(map[string]any{"type": "bip.open", "id": "d-1", "channel": 1, "transport": "tcp", "host": "127.0.0.1", "port": h.portOf(echo)})
	a.expect("bip.opened")
	h.connect(nil)
	select {
	case <-closed:
	case <-time.After(wait):
		t.Fatal("the replaced connection's tunnel socket is still open")
	}
	tpdu := "01 05 08 91 99 09 00 05 7f f6 02 0102"
	_ = a.ws.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"sms.mo","id":"d-2","tpdu":"`+strings.ReplaceAll(tpdu, " ", "")+`"}`))
	h.noDeliver(300 * time.Millisecond)

	// Revocation does the same.
	a2, _ := h.connect(nil)
	a2.send(map[string]any{"type": "bip.open", "id": "d-3", "channel": 1, "transport": "tcp", "host": "127.0.0.1", "port": h.portOf(echo)})
	a2.expect("bip.opened")
	if _, err := h.gw.Revoke(h.dev.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(wait):
		t.Fatal("the revoked connection's tunnel socket is still open")
	}
}

// TestDeviceGateway_UDPOversizeCharged: dropped oversize datagrams count
// against the byte rate, and the drops are logged once per interval.
func TestDeviceGateway_UDPOversizeCharged(t *testing.T) {
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			_, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			for range 5 {
				_, _ = udp.WriteTo(bytes.Repeat([]byte{'x'}, 200), from)
			}
			_, _ = udp.WriteTo([]byte("ok"), from)
		}
	}()
	target := udp.LocalAddr().String()
	h := newDevTest(t, func(c *DeviceConfig) {
		c.TunnelTargets = []string{target}
		c.BIPChunk = 100
		c.BIPBytesPerSecond = 1000 // burst 250
	})
	f, _ := h.connect(nil)
	f.send(map[string]any{"type": "bip.open", "id": "d-1", "channel": 1, "transport": "udp", "host": "127.0.0.1", "port": h.portOf(target)})
	f.expect("bip.opened")
	start := time.Now()
	f.send(map[string]any{"type": "bip.data", "channel": 1, "data": b64("go")})
	if _, data := f.collect(ackAndEcho("ok")); data != "ok" {
		t.Fatalf("data %q", data)
	}
	// 1000 octets dropped at 1000 octets/s with a 250-octet burst.
	if el := time.Since(start); el < 500*time.Millisecond {
		t.Fatalf("the small datagram came after %v: dropped datagrams not charged", el)
	}
	if n := h.logs.FilterMessage("device tunnel: UDP datagrams larger than bip_chunk dropped").Len(); n != 1 {
		t.Fatalf("%d drop log entries, want 1", n)
	}
}

// TestDeviceGateway_StopClosesConnectionsBeforeHello: Stop closes upgraded
// connections that have not said hello, and they cannot attach after it.
func TestDeviceGateway_StopClosesConnectionsBeforeHello(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.HelloTimeout = time.Minute })
	f, _, err := h.dial(h.token, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		h.gw.mu.Lock()
		defer h.gw.mu.Unlock()
		return len(h.gw.conns) == 1
	})
	stopped := make(chan struct{})
	go func() {
		h.gw.Stop()
		close(stopped)
	}()
	if code := f.closeCode(); code != websocket.StatusGoingAway {
		t.Fatalf("close %d, want 1001", code)
	}
	select {
	case <-stopped:
	case <-time.After(wait):
		t.Fatal("Stop did not return")
	}
	// attach refuses once stopped.
	c := newDeviceConn(h.gw, nil, h.dev, "test")
	if code, _ := h.gw.attach(c, &deviceMsg{Type: "hello", ID: "d-1", Protocol: 1}); code != websocket.StatusGoingAway {
		t.Fatalf("attach after Stop: %d", code)
	}
}

// After a crash, or a stop, a message that waited for its device is sent. The one
// that the device had and did not answer ends as unknown.
func TestDevice_Crash(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%v", stop), func(t *testing.T) {
			h := newDevTest(t, func(c *DeviceConfig) { c.MTTimeout, c.Hold = time.Minute, time.Minute })
			d, _ := h.connect(nil)
			with := h.submit(devMSISDN)
			d.expect("sms.mt")
			first, second := h.submit(devMSISDN), h.submit(devMSISDN)
			waitUntil(t, "two queued", func() bool { return h.gw.State(h.dev.ID).Queued == 2 })
			if err := h.store.Sync(); err != nil {
				t.Fatal(err)
			}
			url := h.store.db.Config().ConnString()
			if stop {
				h.gw.Stop()
				h.router.StopDeliveries()
				if err := h.store.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				h.store.abandon()
			}

			store := openStore(t, url, zap.NewNop())
			r := NewRouter(store, newTestMetrics(), Config{}, zap.NewNop())
			r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zap.NewNop()))
			t.Cleanup(r.StopDeliveries)
			if err := r.recoverAll(); err != nil {
				t.Fatal(err)
			}
			due, err := store.DrainSubmitRetries(0)
			if err != nil || len(due) != 2 || due[0].GwMsgID != first || due[1].GwMsgID != second {
				t.Errorf("waiting: %v, %v", due, err)
			}
			if e := endedLog(t, store, 1)[0]; e.GwMsgID != with || e.DLRStatus != "UNKNOWN" {
				t.Errorf("%+v", e)
			}
		})
	}
}

// A message whose client asked for no receipt ends too when its device stays away.
func TestDevice_AwayWithoutReceipt(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.Hold = 50 * time.Millisecond })
	resp, err := h.engine.Submit(&smpp.SubmitRequest{MSISDN: devMSISDN, DestTON: 1, DestNPI: 1, ESMClass: 0x40,
		ProtocolID: 0x7f, DataCoding: 0xf6, Payload: otaPacket})
	if err != nil || resp.Error != nil {
		t.Fatal(err, resp)
	}
	if e := endedLog(t, h.store, 1)[0]; e.GwMsgID != resp.MessageID || e.DLRStatus != "UNDELIV" {
		t.Errorf("%+v", e)
	}
	h.noDeliver(50 * time.Millisecond)
}

// A device that goes while its message is being stored as sent has not got it:
// the message waits for the device as one that was not sent.
func TestDevice_GoneWhileMarking(t *testing.T) {
	h := newDevTest(t, func(c *DeviceConfig) { c.Hold = time.Minute })
	d, _ := h.connect(nil)
	marking, goOn := make(chan struct{}), make(chan error)
	unsent, sent := make(chan struct{}, 1), make(chan string, 1)
	k := &mtKeeper{
		send:   func() error { marking <- struct{}{}; return <-goOn },
		sent:   func(id string) { sent <- id },
		unsent: func() { unsent <- struct{}{} },
		quiet:  func(bool) {},
	}
	resp := h.gw.submit(submitBody("1", 1, 1, devMSISDN, 0, 0x7f, 0xf6, 1, []byte{1}), k)
	<-marking
	_ = d.ws.CloseNow()
	waitUntil(t, "the device has gone", func() bool { return !h.gw.State(h.dev.ID).Connected })
	goOn <- nil
	<-unsent
	waitUntil(t, "the message waits", func() bool { return h.gw.State(h.dev.ID).Queued == 1 })

	d, _ = h.connect(nil)
	<-marking
	goOn <- nil
	d.expect("sms.mt")
	if id := <-sent; id != resp.MessageID {
		t.Errorf("sent %q, submitted %q", id, resp.MessageID)
	}
}

// A store that takes nothing now holds up the message's own receipt, and not the
// other devices. Stop waits for what has to be stored.
func TestDevice_SlowStore(t *testing.T) {
	h := newDevTest(t, nil)
	d, _ := h.connect(nil)
	telling, goOn := make(chan struct{}), make(chan struct{})
	var ended atomic.Bool
	k := &mtKeeper{
		send:   func() error { return nil },
		sent:   func(string) { telling <- struct{}{}; <-goOn },
		unsent: func() {},
		quiet:  func(onWire bool) { time.Sleep(50 * time.Millisecond); ended.Store(onWire) },
	}
	h.gw.submit(submitBody("1", 1, 1, devMSISDN, 0, 0x7f, 0xf6, 0, []byte{1}), k)
	<-telling
	mt := d.expect("sms.mt")
	d.send(map[string]any{"type": "sms.mt.result", "re": mt["id"], "outcome": "rp-ack"})
	waitUntil(t, "the result", func() bool { return h.gw.State(h.dev.ID).InFlight == 0 })
	if ended.Load() {
		t.Error("ended before it was stored as sent")
	}
	close(goOn)
	h.gw.Stop()
	if !ended.Load() {
		t.Error("Stop did not wait for the end to be stored")
	}
}
