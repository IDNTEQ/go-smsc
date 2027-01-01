//go:build unix

package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/gateway"
	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
)

// These tests stop the real process with real signals and start it again on
// the same store.

// nextHop is an SMSC that answers submit_sm when told to, and remembers what
// it got over all connections.
type nextHop struct {
	ln net.Listener

	mu    sync.Mutex
	got   map[string]int // submit_sm by destination
	delay time.Duration  // before the answer; negative: none

	receipts bool     // a receipt follows each answer, once
	held     []func() // the receipts, if hold is set
	hold     bool
}

func newNextHop(t *testing.T, delay time.Duration) *nextHop {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	h := &nextHop{ln: ln, got: map[string]int{}, delay: delay}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go h.serve(c)
		}
	}()
	return h
}

func (h *nextHop) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	var mu sync.Mutex
	reply := func(cmd, seq uint32, body []byte) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = c.Write(rawPDU(cmd|0x80000000, 0, seq, body))
	}
	for {
		cmd, _, seq, body, err := readRawPDU(c)
		if err != nil {
			return
		}
		switch cmd {
		case smpp.CmdBindTransceiver:
			reply(cmd, seq, []byte("hop\x00"))
		case smpp.CmdSubmitSM:
			_, dest := gateway.ParseSubmitSMAddresses(body)
			h.mu.Lock()
			h.got[dest]++
			delay, id := h.delay, fmt.Sprintf("hop-%s-%d\x00", dest, h.got[dest])
			h.mu.Unlock()
			if delay >= 0 {
				time.AfterFunc(delay, func() {
					reply(cmd, seq, []byte(id))
					if h.receipts {
						text := "id:" + id[:len(id)-1] + " sub:001 dlvrd:001 submit date:0000000000 done date:0000000000 stat:DELIVRD err:000 text:"
						send := func() {
							mu.Lock()
							defer mu.Unlock()
							_, _ = c.Write(rawPDU(smpp.CmdDeliverSM, 0, seq, gateway.BuildDeliverSMBody(dest, "OTA", 0x04, []byte(text))))
						}
						h.mu.Lock()
						hold := h.hold
						if hold {
							h.held = append(h.held, send)
						}
						h.mu.Unlock()
						if !hold {
							send()
						}
					}
				})
			}
		case smpp.CmdEnquireLink, smpp.CmdUnbind:
			reply(cmd, seq, nil)
		}
	}
}

func (h *nextHop) setDelay(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.delay = d
}

func (h *nextHop) count() (messages, copies int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.got {
		copies += n
	}
	return len(h.got), copies
}

func rawPDU(cmd, status, seq uint32, body []byte) []byte {
	b := make([]byte, 16, 16+len(body))
	binary.BigEndian.PutUint32(b[0:], uint32(16+len(body)))
	binary.BigEndian.PutUint32(b[4:], cmd)
	binary.BigEndian.PutUint32(b[8:], status)
	binary.BigEndian.PutUint32(b[12:], seq)
	return append(b, body...)
}

func readRawPDU(r io.Reader) (cmd, status, seq uint32, body []byte, err error) {
	h := make([]byte, 16)
	if _, err = io.ReadFull(r, h); err != nil {
		return
	}
	body = make([]byte, binary.BigEndian.Uint32(h)-16)
	_, err = io.ReadFull(r, body)
	return binary.BigEndian.Uint32(h[4:]), binary.BigEndian.Uint32(h[8:]), binary.BigEndian.Uint32(h[12:]), body, err
}

// rawClient is an SMPP client that answers deliver_sm and keeps the receipts.
type rawClient struct {
	t        *testing.T
	c        net.Conn
	mu       sync.Mutex
	seq      uint32
	answers  chan uint32 // command_status of each submit_sm_resp
	receipts chan string
	results  map[string][]string // the stat of each receipt, by destination
}

func (p *gatewayProcess) bind(id string) *rawClient {
	t := p.t
	t.Helper()
	c, err := net.Dial("tcp", p.smpp)
	if err != nil {
		t.Fatalf("%v\n%s", err, p.log())
	}
	t.Cleanup(func() { _ = c.Close() })
	rc := &rawClient{t: t, c: c, answers: make(chan uint32, 1000), receipts: make(chan string, 5000), results: map[string][]string{}}
	rc.send(smpp.CmdBindTransceiver, []byte(id+"\x00pw-"+id+"\x00\x00\x34\x00\x00\x00"))
	if _, status, _, _, err := readRawPDU(c); err != nil || status != 0 {
		t.Fatalf("bind %s: 0x%X %v", id, status, err)
	}
	go func() {
		for {
			cmd, status, seq, body, err := readRawPDU(c)
			if err != nil {
				return
			}
			switch cmd {
			case smpp.CmdSubmitSMResp:
				rc.answers <- status
			case smpp.CmdDeliverSM:
				_, stat, _ := strings.Cut(string(body), "stat:")
				stat = strings.Fields(stat + " ?")[0]
				from, _, _, _ := smpp.ParseDeliverSM(body)
				rc.mu.Lock()
				rc.results[from] = append(rc.results[from], stat)
				_, _ = c.Write(rawPDU(smpp.CmdDeliverSMResp, 0, seq, []byte{0}))
				rc.mu.Unlock()
				rc.receipts <- stat
			}
		}
	}()
	return rc
}

func (rc *rawClient) send(cmd uint32, body []byte) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.seq++
	if _, err := rc.c.Write(rawPDU(cmd, 0, rc.seq, body)); err != nil {
		rc.t.Error(err)
	}
}

// submit sends a message and returns the command_status of the answer.
func (rc *rawClient) submit(dest string) uint32 {
	rc.t.Helper()
	b := []byte("\x00\x05\x00OTA\x00\x01\x01" + dest + "\x00\x00\x00\x00\x00\x00")
	rc.send(smpp.CmdSubmitSM, append(b, 1, 0, 0, 0, 2, 'h', 'i'))
	select {
	case s := <-rc.answers:
		return s
	case <-time.After(5 * time.Second):
		rc.t.Fatal("no submit_sm_resp")
		return 0
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("not in time: %s", what)
}

type gatewayProcess struct {
	t         *testing.T
	bin, dir  string
	database  string
	env       []string
	smpp, web string
	cmd       *exec.Cmd
	exited    chan struct{}
}

// newProcess prepares a gateway with the clients a and b and one pool that
// reports the delivery in its answer. The pool has room for window messages,
// and a message that failed waits an hour: what a stop held back must not.
func newProcess(t *testing.T, hop *nextHop, drainSec, window int) *gatewayProcess {
	t.Helper()
	p := &gatewayProcess{t: t, dir: t.TempDir(), database: pgtest.URL(t), smpp: freeAddr(t), web: freeAddr(t)}
	p.bin = filepath.Join(p.dir, "smsc-gateway")
	if out, err := exec.Command("go", "build", "-o", p.bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	boot := writeBootstrap(t, `{"pools":[{"name":"hop","host":"127.0.0.1","port":%d,"system_id":"gw","password":"pw","connections":1,
		"window_size":%d,"response_after_delivery":true,"retry_schedule_sec":[3600]}],
		"mt_routes":[{"prefix":"*","strategy":"failover","pools":[{"name":"hop"}]}]}`, hop.ln.Addr().(*net.TCPAddr).Port, window)
	p.env = append(os.Environ(), "GW_DATABASE_URL="+p.database, "GW_SECRET_KEY_FILE="+secretKeyFile(t), "GW_INSTANCE=test", "GW_LISTEN_ADDR="+p.smpp, "GW_HTTP_ADDR="+p.web,
		"GW_METRICS_ADDR="+freeAddr(t), "GW_BOOTSTRAP_FILE="+boot, "GW_BOOTSTRAP_CLIENTS=a:pw-a,b:pw-b", "GW_FORWARD_WORKERS=1",
		"GW_RETRY_INTERVAL_SEC=1", fmt.Sprintf("GW_DRAIN_TIMEOUT_SEC=%d", drainSec))
	return p
}

// start returns when the gateway runs. It does not dial before that: a dial to
// a local port that nobody listens on can connect to itself and take the port.
func (p *gatewayProcess) start() {
	p.t.Helper()
	const running = "SMSC Gateway running"
	before := strings.Count(p.log(), running)
	f, err := os.OpenFile(filepath.Join(p.dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		p.t.Fatal(err)
	}
	cmd, exited := exec.Command(p.bin), make(chan struct{})
	cmd.Env, cmd.Stdout, cmd.Stderr = p.env, f, f
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	p.cmd, p.exited = cmd, exited
	go func() { _ = cmd.Wait(); _ = f.Close(); close(exited) }()
	p.t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	for end := time.Now().Add(20 * time.Second); strings.Count(p.log(), running) == before; time.Sleep(20 * time.Millisecond) {
		select {
		case <-exited:
			p.t.Fatalf("the gateway did not start:\n%s", p.log())
		default:
		}
		if time.Now().After(end) {
			p.t.Fatalf("the gateway does not run after 20 s:\n%s", p.log())
		}
	}
}

func (p *gatewayProcess) signal() {
	p.t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		p.t.Fatal(err)
	}
}

// exit waits for the end and returns how long it took.
func (p *gatewayProcess) exit(atMost time.Duration) time.Duration {
	p.t.Helper()
	began := time.Now()
	select {
	case <-p.exited:
	case <-time.After(atMost):
		p.t.Fatalf("still running after %s\n%s", atMost, p.log())
	}
	if c := p.cmd.ProcessState.ExitCode(); c != 0 {
		p.t.Fatalf("exit %d\n%s", c, p.log())
	}
	return time.Since(began)
}

func (p *gatewayProcess) log() string {
	b, _ := os.ReadFile(filepath.Join(p.dir, "log"))
	return string(b)
}

func TestStopLetsDeliveriesFinish(t *testing.T) {
	hop := newNextHop(t, 1500*time.Millisecond)
	p := newProcess(t, hop, 30, 100)
	p.start()
	a := p.bind("a")
	for i := range 5 {
		if s := a.submit(fmt.Sprintf("49160000%02d", i)); s != 0 {
			t.Fatalf("submit: 0x%X", s)
		}
	}
	waitUntil(t, "all with the next hop", func() bool { n, _ := hop.count(); return n == 5 })
	p.signal()
	waitUntil(t, "stopping", func() bool { return strings.Contains(p.log(), "waiting for the ones that are with a pool") })
	if s := a.submit("4916000099"); s != smpp.StatusSysErr {
		t.Fatalf("new message while it stops: 0x%X", s)
	}
	if took := p.exit(10 * time.Second); took > 5*time.Second {
		t.Fatalf("took %s", took)
	}
	if !strings.Contains(p.log(), "nothing is with a pool any more") {
		t.Fatal(p.log())
	}
	p.start()
	p.bind("a")
	time.Sleep(3 * time.Second)
	if n, copies := hop.count(); n != 5 || copies != 5 {
		t.Fatalf("%d messages, %d copies", n, copies)
	}
}

// The window has room for 2. What waits for room does not go out during the
// drain, although the responses make room; it goes out after the restart.
func TestStopDoesNotStartDeliveries(t *testing.T) {
	hop := newNextHop(t, 1500*time.Millisecond)
	p := newProcess(t, hop, 30, 2)
	p.start()
	a := p.bind("a")
	for i := range 5 {
		a.submit(fmt.Sprintf("49160000%02d", i))
	}
	waitUntil(t, "the window is full", func() bool { n, _ := hop.count(); return n == 2 })
	p.signal()
	p.exit(10 * time.Second)
	if n, _ := hop.count(); n != 2 {
		t.Fatalf("%d messages went out, 2 were with the next hop\n%s", n, p.log())
	}
	hop.setDelay(0)
	p.start()
	waitUntil(t, "the others go out", func() bool { n, _ := hop.count(); return n == 5 })
	time.Sleep(3 * time.Second)
	if n, copies := hop.count(); n != 5 || copies != 5 {
		t.Fatalf("%d messages, %d copies", n, copies)
	}
}

// The gateway is killed between the answer of the next hop and its receipt,
// which does not come again. After the restart the client gets a DELIVRD one of
// the gateway, once, and the message is not sent again.
func TestReceiptLostInACrash(t *testing.T) {
	hop := newNextHop(t, 0)
	p := newProcess(t, hop, 30, 100)
	p.start()
	a := p.bind("a")
	for i := range 3 {
		a.submit(fmt.Sprintf("49160000%02d", i))
	}
	waitUntil(t, "answered", func() bool { return strings.Count(p.log(), "submit forwarded") == 3 })
	time.Sleep(200 * time.Millisecond) // on the disk
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-p.exited
	p.start()
	a = p.bind("a")
	waitUntil(t, "receipts", func() bool { return len(a.receipts) >= 3 })
	time.Sleep(2 * time.Second)
	if len(a.receipts) != 3 {
		t.Fatalf("%d receipts", len(a.receipts))
	}
	for range 3 {
		if stat := <-a.receipts; stat != "DELIVRD" {
			t.Fatalf("receipt %s", stat)
		}
	}
	if n, copies := hop.count(); n != 3 || copies != 3 {
		t.Fatalf("%d messages, %d copies", n, copies)
	}
}

// A signal during the start ends it, also while a pool is connecting.
func TestStopDuringTheStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // takes connections, never answers a bind
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	p := newProcess(t, &nextHop{ln: ln}, 60, 1)
	f, err := os.Create(filepath.Join(p.dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	p.cmd, p.exited = exec.Command(p.bin), make(chan struct{})
	p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = p.env, f, f
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = p.cmd.Wait(); close(p.exited) }()
	defer func() { _ = p.cmd.Process.Kill(); <-p.exited }()
	waitUntil(t, "the pool is connecting", func() bool { return strings.Contains(p.log(), "connecting to SMSC") })
	p.signal()
	select {
	case <-p.exited:
	case <-time.After(3 * time.Second):
		t.Fatalf("still starting\n%s", p.log())
	}
}

// The next hop never answers. At the limit, or at a second signal, the log
// names clients and pool. After the restart what was with the pool is unknown
// and is not sent again; what waited in the store goes out, once.
func TestStopWithoutAnswers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limit    int
		second   bool
		logs     string
		min, max time.Duration
	}{
		{"limit", 2, false, "still in progress at the limit", 1900 * time.Millisecond, 9 * time.Second},
		{"second signal", 60, true, "still in progress at the second signal", 0, 1500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hop := newNextHop(t, -1)
			p := newProcess(t, hop, tc.limit, 4)
			p.start()
			a, b := p.bind("a"), p.bind("b")
			const each = 6
			for i := range each {
				a.submit(fmt.Sprintf("49160001%02d", i))
				b.submit(fmt.Sprintf("49160002%02d", i))
			}
			waitUntil(t, "the window is full", func() bool { n, _ := hop.count(); return n == 4 })
			time.Sleep(300 * time.Millisecond)
			p.signal()
			if tc.second {
				select {
				case <-p.exited:
					t.Fatal("did not wait")
				case <-time.After(time.Second):
				}
				p.signal()
			}
			if took := p.exit(12 * time.Second); took < tc.min || took > tc.max {
				t.Fatalf("took %s\n%s", took, p.log())
			}
			for _, want := range []string{tc.logs, `"client":"a","pool":"hop"`, `"client":"b","pool":"hop"`} {
				if !strings.Contains(p.log(), want) {
					t.Fatalf("the log lacks %s:\n%s", want, p.log())
				}
			}
			before, _ := hop.count()
			if before != 4 {
				t.Fatalf("%d with the next hop", before)
			}

			hop.setDelay(0)
			p.start()
			oldA, oldB := a, b
			a, b = p.bind("a"), p.bind("b")
			waitUntil(t, "the stored ones go out", func() bool { n, _ := hop.count(); return n == 2*each })
			// the clients hear of the unknown ones before the gateway goes, or after the restart
			waitUntil(t, "UNKNOWN receipts", func() bool {
				return len(oldA.receipts)+len(oldB.receipts)+len(a.receipts)+len(b.receipts) >= before
			})
			time.Sleep(3 * time.Second)
			if n, copies := hop.count(); n != 2*each || copies != n {
				t.Fatalf("%d messages, %d copies", n, copies)
			}
			receipts := map[string]int{}
			for _, c := range []*rawClient{oldA, oldB, a, b} {
				for len(c.receipts) > 0 {
					receipts[<-c.receipts]++
				}
			}
			if len(receipts) != 1 || receipts["UNKNOWN"] != before {
				t.Fatalf("receipts %v, want %d UNKNOWN", receipts, before)
			}
		})
	}
}
