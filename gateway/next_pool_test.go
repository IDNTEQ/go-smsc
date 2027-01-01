package gateway

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// hop is a next hop that answers after the delivery. It can hold what it gets,
// refuse it because it stops, be killed, or be cut off from the network.
type hop struct {
	ln net.Listener

	mu       sync.Mutex
	conn     net.Conn
	holds    bool
	stopping bool
	cut      bool
	held     []heldSubmit
	taken    map[string]int // destination -> submits it did not refuse
	refused  int
	binds    int
	receipts int // not confirmed yet
}

type heldSubmit struct {
	seq      uint32
	src, dst string
}

func startHop(t *testing.T, holds bool) *hop {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &hop{ln: ln, holds: holds, taken: map[string]int{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go h.serve(c)
		}
	}()
	t.Cleanup(h.kill)
	return h
}

func (h *hop) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	hdr := make([]byte, 16)
	for {
		if _, err := io.ReadFull(c, hdr); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(hdr)-16)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		h.handle(c, binary.BigEndian.Uint32(hdr[4:]), binary.BigEndian.Uint32(hdr[12:]), body)
	}
}

func (h *hop) handle(c net.Conn, cmd, seq uint32, body []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cut {
		return
	}
	switch cmd {
	case smpp.CmdBindTransceiver:
		h.conn = c
		h.binds++
		h.write(smpp.CmdBindTransceiverResp, 0, seq, []byte("hop\x00"))
	case smpp.CmdEnquireLink:
		h.write(smpp.CmdEnquireLinkResp, 0, seq, nil)
	case smpp.CmdDeliverSMResp:
		h.receipts--
	case smpp.CmdSubmitSM:
		if h.stopping {
			h.refused++
			h.write(smpp.CmdSubmitSMResp, smpp.StatusSysErr, seq,
				append([]byte{0}, failureCause(stageGateway, classTemporary, layerGateway, gwNotAvailable).Encode()...))
			return
		}
		src, dst, _, _ := smpp.ParseDeliverSM(body)
		h.taken[dst]++
		m := heldSubmit{seq, src, dst}
		if h.holds {
			h.held = append(h.held, m)
			return
		}
		h.deliver(m)
	}
}

// write sends a PDU. The caller holds mu.
func (h *hop) write(cmd, status, seq uint32, body []byte) {
	_, _ = h.conn.Write(smpp.EncodePDU(&smpp.PDU{CommandID: cmd, CommandStatus: status, SequenceNumber: seq, Body: body}))
}

// deliver answers a submit with success and sends its receipt.
func (h *hop) deliver(m heldSubmit) {
	h.answer(m)
	h.receipt(m)
}

func (h *hop) id(m heldSubmit) string { return fmt.Sprint(h.ln.Addr().(*net.TCPAddr).Port, "-", m.dst) }

func (h *hop) answer(m heldSubmit) {
	h.write(smpp.CmdSubmitSMResp, 0, m.seq, append([]byte(h.id(m)), 0))
}

func (h *hop) receipt(m heldSubmit) {
	h.receipts++
	h.write(smpp.CmdDeliverSM, 0, 1<<20+m.seq, receipt(m.dst, m.src, h.id(m), "DELIVRD", nil))
}

// unbind waits until every receipt is confirmed, as a gateway that stops does.
func (h *hop) unbind() {
	for {
		h.mu.Lock()
		if h.receipts == 0 {
			h.write(smpp.CmdUnbind, 0, 1, nil)
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
}

func (h *hop) holding() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.held) }

// kill closes the connection and the port.
func (h *hop) kill() {
	_ = h.ln.Close()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn != nil {
		_ = h.conn.Close()
	}
}

// cutOff leaves the connection up but takes and answers nothing any more.
func (h *hop) cutOff() {
	_ = h.ln.Close()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cut = true
}

// stopRefusing delivers what it has, refuses what comes meanwhile, and unbinds.
func (h *hop) stopRefusing() {
	_ = h.ln.Close()
	h.mu.Lock()
	h.stopping = true
	for _, m := range h.held {
		h.deliver(m)
	}
	h.mu.Unlock()
	time.Sleep(500 * time.Millisecond)
	h.unbind()
}

// stopAtOnce unbinds while its window is still full and then answers what it
// has: the receipts come first, so that they are confirmed before the unbind.
func (h *hop) stopAtOnce() {
	_ = h.ln.Close()
	h.mu.Lock()
	for _, m := range h.held {
		h.receipt(m)
	}
	h.mu.Unlock()
	h.unbind()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.held {
		h.answer(m)
	}
}

func hopTimeout(pol *DeliveryPolicy) time.Duration {
	if pol == nil {
		return 0
	}
	return pol.Timeout
}

// addHop connects a pool to h, with a short enquire_link interval.
func addHop(t *testing.T, r *Router, name string, h *hop, pol *DeliveryPolicy, cfg smpp.PoolConfig) {
	t.Helper()
	pool := smpp.NewPool(smpp.Config{Host: "127.0.0.1", Port: h.ln.Addr().(*net.TCPAddr).Port, SystemID: "gw", InterfaceVersion: 0x50,
		ResponseTimeout: cmp.Or(hopTimeout(pol), 2*time.Second), EnquireLinkSec: 1, EnquireLinkTimeout: 300 * time.Millisecond}, cfg, r.HandleDeliver, zap.NewNop())
	if err := pool.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	sub := NewSMPPSubmitter(pool)
	sub.path = PathMAP
	err := error(nil)
	if pol == nil {
		err = r.poolManager.AddSubmitter(name, sub)
	} else {
		err = r.poolManager.AddPolicySubmitter(name, sub, pol, cfg.WindowSize)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Two gateways share the messages and one of them goes. What it did not get, or
// refused because it stops, goes to the other one at once. What it may have
// delivered has an unknown outcome and is not sent again: nothing goes out twice.
func TestNextHopGoes(t *testing.T) {
	const window, messages = 20, 400 // half of them to each: a full window, the spare workers, and a queue
	for name, c := range map[string]struct {
		goes    func(*hop)
		unknown int
		refuses bool
	}{
		"killed":                        {(*hop).kill, window, false},
		"network cut":                   {(*hop).cutOff, window, false},
		"planned stop":                  {(*hop).stopRefusing, 0, true},
		"planned stop, unbinds at once": {(*hop).stopAtOnce, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			lost, other := startHop(t, true), startHop(t, false)
			pol := &DeliveryPolicy{MaxAge: 2 * time.Hour, RetrySchedule: []time.Duration{time.Hour}, Timeout: time.Minute}
			cfg := smpp.PoolConfig{Connections: 1, WindowSize: window, ReconnectDelay: 50 * time.Millisecond}
			g := startReceiptGateway(t, t.Context(), Config{}, func(r *Router) {
				r.SetPoolManager(NewPoolManager(r.HandleDeliver, r.logger))
				t.Cleanup(r.StopDeliveries)
				t.Cleanup(r.poolManager.Close)
				addHop(t, r, "lost", lost, pol, cfg)
				addHop(t, r, "other", other, pol, cfg)
				r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "round_robin", Pools: []RoutePool{{Name: "lost"}, {Name: "other"}}}})
				go r.RunSubmitRetryLoop(t.Context(), 50*time.Millisecond)
			})
			dests := map[string]string{} // by message id
			for n := range messages {
				dst := fmt.Sprintf("9991%07d", n)
				dests[g.submit(t, dst)] = dst
			}
			waitUntil(t, "a full window and every spare worker waiting", func() bool {
				return lost.holding() == window && g.router.lane("lost").sub.(*SMPPSubmitter).Stats().WaitingWindow == spareWorkers
			})
			go c.goes(lost)

			receipts := g.collect(messages, 15*time.Second)
			if len(receipts) != messages {
				lost.mu.Lock()
				defer lost.mu.Unlock()
				other.mu.Lock()
				defer other.mu.Unlock()
				for id, dst := range dests {
					if receipts[id] == nil {
						t.Logf("no receipt for %s: %d times to the lost gateway, %d to the other", dst, lost.taken[dst], other.taken[dst])
					}
				}
				t.Fatalf("%d receipts, want %d", len(receipts), messages)
			}
			time.Sleep(200 * time.Millisecond) // a second copy would come now
			lost.mu.Lock()
			defer lost.mu.Unlock()
			other.mu.Lock()
			defer other.mu.Unlock()
			unknown := 0
			for id, d := range receipts {
				dst := dests[id]
				if n := lost.taken[dst] + other.taken[dst]; n != 1 {
					t.Errorf("%s was sent %d times", dst, n)
				}
				if strings.Contains(string(d.Payload), "stat:UNKNOWN") {
					unknown++
					if lost.taken[dst] != 1 {
						t.Errorf("%s has an unknown outcome, but the lost gateway never had it", dst)
					}
				} else if !strings.Contains(string(d.Payload), "stat:DELIVRD") {
					t.Errorf("%s: receipt %s", dst, d.Payload)
				}
			}
			if unknown != c.unknown {
				t.Errorf("%d unknown outcomes, want %d", unknown, c.unknown)
			}
			if c.refuses != (lost.refused > 0) {
				t.Errorf("%d refused", lost.refused)
			}
			moved := testutil.ToFloat64(g.router.metrics.PathFallback.WithLabelValues("lost", "other", reasonNotReady))
			if moved != float64(lost.refused) {
				t.Errorf("%v messages moved after a refusal, want %d", moved, lost.refused)
			}
			if n := g.router.SubmitRetryCount(); n != 0 {
				t.Errorf("%d messages left in the store", n)
			}
		})
	}
}

// Without another gateway in the route, what was not sent waits for the
// connection to come back, and a refusal is retried on the schedule.
func TestNextHopGoesWithoutAnother(t *testing.T) {
	h := startHop(t, true)
	pol := &DeliveryPolicy{MaxAge: time.Hour, RetrySchedule: []time.Duration{time.Second}, Timeout: time.Minute}
	g := startReceiptGateway(t, t.Context(), Config{}, func(r *Router) {
		r.SetPoolManager(NewPoolManager(r.HandleDeliver, r.logger))
		t.Cleanup(r.StopDeliveries)
		t.Cleanup(r.poolManager.Close)
		addHop(t, r, "only", h, pol, smpp.PoolConfig{Connections: 1, WindowSize: 1, ReconnectDelay: 300 * time.Millisecond})
		r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "only"}}}})
		go r.RunSubmitRetryLoop(t.Context(), 50*time.Millisecond)
	})
	first, second := g.submit(t, "99910000001"), g.submit(t, "99910000002")
	waitUntil(t, "one sent and one waiting", func() bool {
		return h.holding() == 1 && g.router.lane("only").sub.(*SMPPSubmitter).Stats().WaitingWindow == 1
	})
	h.mu.Lock()
	h.stopping = true // after it is back it is not ready yet
	_ = h.conn.Close()
	h.mu.Unlock()
	waitUntil(t, "the waiting message refused", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.binds == 2 && h.refused == 1 })
	h.mu.Lock()
	h.stopping, h.holds = false, false
	h.mu.Unlock()
	receipts := g.collect(2, 10*time.Second)
	unknown, ok := receipts[first], receipts[second]
	if unknown != nil && ok != nil && strings.Contains(string(ok.Payload), "stat:UNKNOWN") {
		unknown, ok = ok, unknown // the forward workers can take the two in any order
	}
	if unknown == nil || ok == nil || !strings.Contains(string(unknown.Payload), "stat:UNKNOWN") || !strings.Contains(string(ok.Payload), "stat:DELIVRD") {
		t.Fatalf("receipts %v, want one UNKNOWN and one DELIVRD", receipts)
	}
}

// Two gateways that both refuse do not pass a message back and forth.
func TestBothNextHopsStop(t *testing.T) {
	a, b := startHop(t, false), startHop(t, false)
	a.stopping, b.stopping = true, true
	pol := &DeliveryPolicy{MaxAge: 2 * time.Hour, RetrySchedule: []time.Duration{time.Hour}, Timeout: time.Minute}
	g := startReceiptGateway(t, t.Context(), Config{}, func(r *Router) {
		r.SetPoolManager(NewPoolManager(r.HandleDeliver, r.logger))
		t.Cleanup(r.StopDeliveries)
		t.Cleanup(r.poolManager.Close)
		cfg := smpp.PoolConfig{Connections: 1, WindowSize: 5}
		addHop(t, r, "a", a, pol, cfg)
		addHop(t, r, "b", b, pol, cfg)
		r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "round_robin", Pools: []RoutePool{{Name: "a"}, {Name: "b"}}}})
	})
	g.submit(t, "99910000001")
	waitUntil(t, "the message held", func() bool { return g.router.SubmitRetryCount() == 1 })
	a.mu.Lock()
	defer a.mu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if a.refused != 1 || b.refused != 1 {
		t.Errorf("refused %d and %d times, want once each", a.refused, b.refused)
	}
}

// A pool without response_after_delivery: what was never sent goes to the next
// pool at once too, without using up a retry.
func TestPlainNextHopGoes(t *testing.T) {
	lost, other := startHop(t, true), startHop(t, false)
	g := startReceiptGateway(t, t.Context(), Config{MaxSubmitRetries: 0}, func(r *Router) {
		r.SetPoolManager(NewPoolManager(r.HandleDeliver, r.logger))
		t.Cleanup(r.StopDeliveries)
		t.Cleanup(r.poolManager.Close)
		addHop(t, r, "lost", lost, nil, smpp.PoolConfig{Connections: 1, WindowSize: 1})
		addHop(t, r, "other", other, nil, smpp.PoolConfig{Connections: 1, WindowSize: 5})
		r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "lost"}, {Name: "other"}}}})
	})
	const messages = 10
	for n := range messages {
		g.submit(t, fmt.Sprintf("9991%07d", n))
	}
	waitUntil(t, "one sent and the others waiting", func() bool {
		return lost.holding() == 1 && g.router.lane("lost").sub.(*SMPPSubmitter).Stats().WaitingWindow == messages-1
	})
	lost.kill()
	waitUntil(t, "the others with the next pool", func() bool {
		return testutil.ToFloat64(g.router.metrics.PathFallback.WithLabelValues("lost", "other", reasonNotConnected)) == messages-1
	})
	unknown := 0
	for _, d := range g.collect(messages, 5*time.Second) {
		if strings.Contains(string(d.Payload), "stat:UNKNOWN") {
			unknown++
		}
	}
	if unknown != 1 {
		t.Errorf("%d unknown outcomes, want the one that was sent", unknown)
	}
	other.mu.Lock()
	defer other.mu.Unlock()
	for dst, n := range other.taken {
		if n != 1 || lost.taken[dst] != 0 {
			t.Errorf("%s: %d times to the next pool, %d to the lost one", dst, n, lost.taken[dst])
		}
	}
	if len(other.taken) != messages-1 {
		t.Errorf("%d messages to the next pool, want %d", len(other.taken), messages-1)
	}
}
