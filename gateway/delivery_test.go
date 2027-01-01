package gateway

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
	"go.uber.org/zap/zaptest"
)

// deliveringSMSC answers submit_sm with the result of the delivery, as a
// protocol gateway without a message store does.
type deliveringSMSC struct {
	ln    net.Listener
	mu    sync.Mutex
	conn  net.Conn
	got   []submitted
	plans map[string][]answer // destination -> answers, the last one repeats

	parallel bool // does not wait for an answer before the next submit
}

type submitted struct {
	dest string
	tlvs smpp.TLVSet
	at   time.Time
}

type answer struct {
	wait   time.Duration // before the response
	later  time.Duration // between the response and the receipt
	status uint32
	tlvs   smpp.TLVSet
	silent bool // no response
	hangUp bool // close the connection instead
}

var (
	absentAlertSet = answer{status: smpp.StatusSysErr, tlvs: smpp.TLVSet{
		smpp.TagDeliveryFailureReason:    {0},
		smpp.TagDPFResult:                {1},
		smpp.TagNetworkErrorCode:         {3, 0, 6},
		smpp.TagAdditionalStatusInfoText: []byte("absent subscriber\x00"),
	}}
	delivered = answer{}
)

func startDeliveringSMSC(t *testing.T) *deliveringSMSC {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &deliveringSMSC{ln: ln, plans: map[string][]answer{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *deliveringSMSC) write(c net.Conn, cmd, status, seq uint32, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = c.Write(smpp.EncodePDU(&smpp.PDU{CommandID: cmd, CommandStatus: status, SequenceNumber: seq, Body: body}))
}

func (s *deliveringSMSC) serve(c net.Conn) {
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
		seq := binary.BigEndian.Uint32(hdr[12:])
		switch binary.BigEndian.Uint32(hdr[4:]) {
		case smpp.CmdBindTransceiver:
			s.mu.Lock()
			s.conn = c
			s.mu.Unlock()
			s.write(c, smpp.CmdBindTransceiverResp, 0, seq, []byte("fake\x00"))
		case smpp.CmdEnquireLink:
			s.write(c, smpp.CmdEnquireLinkResp, 0, seq, nil)
		case smpp.CmdSubmitSM:
			src, dst, _, _ := smpp.ParseDeliverSM(body)
			tlvs, _ := smpp.SubmitTLVs(body)
			s.mu.Lock()
			s.got = append(s.got, submitted{dst, tlvs, time.Now()})
			id := fmt.Sprintf("D-%d", len(s.got))
			var a answer
			if plan := s.plans[dst]; len(plan) > 0 {
				a = plan[0]
				if len(plan) > 1 {
					s.plans[dst] = plan[1:]
				}
			}
			s.mu.Unlock()
			if s.parallel {
				time.AfterFunc(a.wait, func() { s.write(c, smpp.CmdSubmitSMResp, a.status, seq, append([]byte(id), 0)) })
				continue
			}
			time.Sleep(a.wait)
			switch {
			case a.silent:
			case a.hangUp:
				return
			case a.status != 0:
				s.write(c, smpp.CmdSubmitSMResp, a.status, seq, append([]byte{0}, a.tlvs.Encode()...))
			default:
				s.write(c, smpp.CmdSubmitSMResp, 0, seq, append([]byte(id), 0))
				time.Sleep(a.later)
				s.write(c, smpp.CmdDeliverSM, 0, 1000+seq, receipt(dst, src, id, "DELIVRD", nil))
			}
		}
	}
}

// alert sends an alert_notification.
func (s *deliveringSMSC) alert(msisdn string, status byte) {
	body := append([]byte{1, 1}, append([]byte(msisdn), 0, 0, 0)...)
	body = append(body, "gw\x00"...)
	body = smpp.AppendTLV(body, smpp.TagMSAvailabilityStatus, []byte{status})
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	s.write(c, smpp.CmdAlertNotification, 0, 1, body)
}

func (s *deliveringSMSC) submits(dest string) []submitted {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []submitted
	for _, m := range s.got {
		if m.dest == dest {
			out = append(out, m)
		}
	}
	return out
}

// deliveryGateway starts a gateway in front of sc. tick runs the retry loop.
func deliveryGateway(t *testing.T, sc *deliveringSMSC, pool SouthboundPoolConfig) *receiptGateway {
	t.Helper()
	pool.Connections, pool.ResponseAfterDelivery = 1, true
	return poolGateway(t, sc, pool, Config{})
}

// poolGateway starts a gateway with one pool.
func poolGateway(t *testing.T, sc *deliveringSMSC, pool SouthboundPoolConfig, cfg Config) *receiptGateway {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pool.Name, pool.Host, pool.Port = "sb", "127.0.0.1", sc.ln.Addr().(*net.TCPAddr).Port
	pool.SystemID, pool.Password = "gw", "pw"
	cfg.MaxSubmitRetries, cfg.RejectReceiptWaitMs = 3, 200
	return startReceiptGateway(t, ctx, cfg,
		func(r *Router) {
			pm := NewPoolManager(r.HandleDeliver, r.logger)
			r.SetPoolManager(pm)
			// the order of main: pools, deliveries, store
			t.Cleanup(r.StopDeliveries)
			t.Cleanup(cancel)
			if err := pm.Add(ctx, &pool); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pm.Close)
			r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "sb"}}}})
			if err := r.RecoverDeliveries(); err != nil {
				t.Fatal(err)
			}
			go r.RunSubmitRetryLoop(ctx, 50*time.Millisecond)
		})
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const testDest = "99910000101"

func TestDeliveryTemporaryFailureIsRetriedOnSchedule(t *testing.T) {
	sc := startDeliveringSMSC(t)
	busy := answer{status: smpp.StatusSysErr, tlvs: smpp.TLVSet{smpp.TagDeliveryFailureReason: {3}}}
	sc.plans[testDest] = []answer{busy, busy, delivered}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{RetryScheduleSec: []int{1, 2}})

	id := g.submit(t, testDest)
	got := g.collect(1, 10*time.Second)
	if d := got[id]; d == nil || !strings.Contains(string(d.Payload), "stat:DELIVRD") {
		t.Fatalf("receipts %v", got)
	}
	s := sc.submits(testDest)
	if len(s) != 3 {
		t.Fatalf("%d attempts, want 3", len(s))
	}
	if d := s[1].at.Sub(s[0].at); d < time.Second || d > 2*time.Second {
		t.Errorf("second attempt after %v", d)
	}
	if d := s[2].at.Sub(s[1].at); d < 2*time.Second || d > 3*time.Second {
		t.Errorf("third attempt after %v", d)
	}
}

func TestDeliveryPermanentFailureKeepsTheReason(t *testing.T) {
	sc := startDeliveringSMSC(t)
	// delivery_failure_reason decides, also against the command_status
	sc.plans[testDest] = []answer{{status: smpp.StatusSysErr, tlvs: smpp.TLVSet{
		smpp.TagDeliveryFailureReason:    {2},
		smpp.TagNetworkErrorCode:         {3, 0, 32},
		smpp.TagAdditionalStatusInfoText: []byte("SIM rejected the message\x00"),
		0x1400:                           {0x00, 0xd5, 0x00},
	}}}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{RetryScheduleSec: []int{1}})
	id := g.submit(t, testDest)
	d := g.collect(1, 5*time.Second)[id]
	if d == nil || !strings.Contains(string(d.Payload), "stat:UNDELIV err:032") {
		t.Fatalf("receipt %v", d)
	}
	if string(d.TLVs[0x1400]) != "\x00\xd5\x00" || string(d.TLVs[smpp.TagNetworkErrorCode]) != "\x03\x00\x20" {
		t.Errorf("TLVs %v", d.TLVs)
	}
	if d.TLVs.Has(smpp.TagAdditionalStatusInfoText) || d.TLVs.Has(smpp.TagDeliveryFailureReason) {
		t.Errorf("response-only TLVs in the receipt: %v", d.TLVs)
	}
	if log := endedLog(t, g.router.store, 1); !strings.Contains(log[0].Reason, "SIM rejected the message") {
		t.Errorf("log %+v", log[0])
	}
	time.Sleep(1500 * time.Millisecond)
	if n := len(sc.submits(testDest)); n != 1 {
		t.Errorf("%d attempts, want 1", n)
	}
}

// A message whose outcome is unknown may have been delivered, so it is not sent again.
func TestDeliveryUnknownOutcomeIsNotResent(t *testing.T) {
	for name, a := range map[string]answer{
		"status":          {status: statusOutcomeUnknown},
		"no response":     {silent: true},
		"connection lost": {hangUp: true},
	} {
		t.Run(name, func(t *testing.T) {
			sc := startDeliveringSMSC(t)
			sc.plans[testDest] = []answer{a}
			g := deliveryGateway(t, sc, SouthboundPoolConfig{RetryScheduleSec: []int{1}, ResponseTimeoutSec: 1})
			id := g.submit(t, testDest)
			d := g.collect(1, 5*time.Second)[id]
			if d == nil || !strings.Contains(string(d.Payload), "stat:UNKNOWN") {
				t.Fatalf("receipt %v", d)
			}
			time.Sleep(1500 * time.Millisecond)
			if n := len(sc.submits(testDest)); n != 1 {
				t.Errorf("%d attempts, want 1", n)
			}
		})
	}
}

// Without response_after_delivery nothing changes: a broken connection is retried.
func TestOtherSMSCsRetryAfterALostConnection(t *testing.T) {
	resp := &smpp.SubmitResponse{Error: &smpp.StatusError{Status: smpp.StatusSysErr, ConnectionLost: true}}
	if se := resp.Error.(*smpp.StatusError); !se.Transient() {
		t.Error("not transient")
	}
	cfg := SouthboundPoolConfig{Name: "other", WindowSize: 0}
	if err := cfg.validateDelivery(); err != nil || cfg.policy() != nil || cfg.WindowSize != 0 || cfg.InterfaceVersion != "" {
		t.Errorf("config changed: %+v %v", cfg, err)
	}
}

func TestDeliveryFailureReasonAndStatus(t *testing.T) {
	for _, c := range []struct {
		reason byte
		status uint32
		want   outcome
	}{
		{0, smpp.StatusSubmitFail, outcomeTemporary},
		{3, smpp.StatusSubmitFail, outcomeTemporary},
		{2, smpp.StatusSysErr, outcomePermanent},
		{1, smpp.StatusSysErr, outcomeTemporary}, // a handset without SMS
		{1, smpp.StatusInvDstAdr, outcomePermanent},
	} {
		e := &smpp.StatusError{Status: c.status, TLVs: smpp.TLVSet{smpp.TagDeliveryFailureReason: {c.reason}}}
		if o, _ := deliveryOutcome(&smpp.SubmitResponse{Error: e}, nil); o != c.want {
			t.Errorf("reason %d status %#x: %v, want %v", c.reason, c.status, o, c.want)
		}
	}
}

func TestDeliveryThrottledDoesNotUseUpTheSchedule(t *testing.T) {
	o, _ := deliveryOutcome(&smpp.SubmitResponse{Error: &smpp.StatusError{Status: smpp.StatusThrottled}}, nil)
	if o != outcomeThrottled {
		t.Errorf("outcome %v", o)
	}
}

func TestAlertReleasesTheHeldMessages(t *testing.T) {
	const other = "99910000102"
	sc := startDeliveringSMSC(t)
	sc.plans[testDest] = []answer{absentAlertSet, absentAlertSet, delivered}
	sc.plans[other] = []answer{absentAlertSet, delivered}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{RetryScheduleSec: []int{1}, RequestAlert: true})

	g.submit(t, testDest)
	g.submit(t, testDest)
	g.submit(t, other)
	waitUntil(t, "messages held", func() bool { return g.router.store.PendingSubmitRetryCount() == 3 })
	for _, m := range sc.submits(testDest) {
		if v, _ := m.tlvs.GetUint8(smpp.TagSetDPF); v != 1 {
			t.Error("no alert requested")
		}
	}
	// The schedule says 1 s, but the network promised an alert: the timer is the fallback of an hour.
	time.Sleep(2 * time.Second)
	if n := len(sc.submits(testDest)); n != 2 {
		t.Fatalf("%d submits before the alert, want 2", n)
	}
	sc.alert(testDest, 2) // still unavailable
	sc.alert("+"+testDest, 0)
	if got := g.collect(2, alertSpread+5*time.Second); len(got) != 2 {
		t.Fatalf("receipts %v", got)
	}
	if n := len(sc.submits(other)); n != 1 {
		t.Errorf("the alert released a message for another handset")
	}
}

// With the alert not requested, the timer alone brings the message back.
func TestAlertPrecedence(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		name    string
		pool    bool
		account *bool
		message *byte
		want    byte
	}{
		{"default", false, nil, nil, 0},
		{"pool", true, nil, nil, 1},
		{"account over pool", true, &no, nil, 0},
		{"account", false, &yes, nil, 1},
		{"message over account", false, &yes, new(byte), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			sc := startDeliveringSMSC(t)
			g := deliveryGateway(t, sc, SouthboundPoolConfig{RequestAlert: c.pool})
			waitUntil(t, "engine bound", func() bool { return g.router.server.GetConnection("engine") != nil })
			g.router.server.GetConnection("engine").ConnConfig().RequestAlert = c.account
			body := BuildSubmitSMBody("99900060", testDest, []byte("hi"))
			if c.message != nil {
				body = smpp.AppendTLV(body, smpp.TagSetDPF, []byte{*c.message})
			}
			if resp, err := g.engine.SubmitRaw(body); err != nil || resp.Error != nil {
				t.Fatal(resp, err)
			}
			waitUntil(t, "submit", func() bool { return len(sc.submits(testDest)) == 1 })
			if v, ok := sc.submits(testDest)[0].tlvs.GetUint8(smpp.TagSetDPF); !ok || v != c.want {
				t.Errorf("set_dpf %d (present %v), want %d", v, ok, c.want)
			}
			g.collect(1, 2*time.Second)
		})
	}
}

func TestDeliveryEndsWithTheValidityPeriod(t *testing.T) {
	sc := startDeliveringSMSC(t)
	sc.plans[testDest] = []answer{absentAlertSet}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{RetryScheduleSec: []int{1}})
	body := smpp.EncodeSubmitSM("99900060", 0, 0, testDest, 1, 1, 0, 0, 0, 1, []byte("hi"))
	// insert a relative validity_period of 30 seconds
	at := strings.Index(string(body), testDest) + len(testDest) + 1 + 3 + 1
	body = []byte(string(body[:at]) + "000000000030000R" + string(body[at:]))
	if _, err := g.engine.SubmitRaw(body); err != nil {
		t.Fatal(err)
	}
	got := g.collect(1, 5*time.Second)
	for _, d := range got {
		if !strings.Contains(string(d.Payload), "stat:EXPIRED err:006") {
			t.Errorf("receipt %s", d.Payload)
		}
	}
	if len(got) != 1 {
		t.Error("no receipt: the next attempt would come after the validity period")
	}
}

func TestValidityEnd(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Time{
		"000001020000000R": now.Add(26 * time.Hour),
		"261210150000004+": now.Add(2 * time.Hour),
		"261210150000004-": now.Add(4 * time.Hour),
		"":                 {},
		"2612101500000xx+": {},
	} {
		body := []byte("\x00\x00\x001\x00\x01\x012\x00\x00\x00\x00\x00" + v + "\x00\x01\x00\x00\x00\x00")
		if got, ok := smpp.ValidityEnd(body, now); ok != !want.IsZero() || !got.Equal(want) {
			t.Errorf("%q: %v %v, want %v", v, got, ok, want)
		}
	}
}

// Held messages survive a restart, are only due at their time, and can be
// moved forward for one handset.
func TestHeldSubmitsInTheStore(t *testing.T) {
	store := openTestStore(t)
	now := time.Now()
	names := map[string]string{}
	for _, n := range []string{"a", "b", "c", "d"} {
		names[gwID(n)] = n
	}
	for _, p := range []PendingSubmit{
		{GwMsgID: gwID("a"), MSISDN: "+111", NextAttempt: now.Add(time.Hour)},
		{GwMsgID: gwID("b"), MSISDN: "111", NextAttempt: now.Add(-time.Second)},
		{GwMsgID: gwID("c"), MSISDN: "1112", NextAttempt: now.Add(time.Hour)},
		{GwMsgID: gwID("d"), MSISDN: "111", Pool: "p", EnqueuedAt: now.Add(-time.Second)}, // no policy
	} {
		storeWaiting(t, store, &p)
	}
	ids := func() string {
		got, err := store.DrainSubmitRetries(0)
		if err != nil {
			t.Fatal(err)
		}
		var s []string
		for _, p := range got {
			s = append(s, names[p.GwMsgID])
		}
		return strings.Join(s, "")
	}
	if got := ids(); got != "bd" && got != "db" {
		t.Errorf("due: %q, want b and d", got)
	}
	if n, err := store.ReleaseSubmitRetries("111", now.Add(-time.Second)); n != 1 || err != nil {
		t.Errorf("released %d %v, want 1", n, err)
	}
	if got := ids(); got != "a" {
		t.Errorf("after the alert: %q, want a", got)
	}
	if n := store.PendingSubmitRetryCount(); n != 1 {
		t.Errorf("%d left, want 1", n)
	}
}

func TestDeliveryPoolConfig(t *testing.T) {
	for _, bad := range []SouthboundPoolConfig{
		{RequestAlert: true},
		{ResponseAfterDelivery: true, RetryScheduleSec: []int{60, 0}},
		{ResponseAfterDelivery: true, RetryMaxAgeMin: -1},
		{ResponseAfterDelivery: true, InterfaceVersion: "3.4"},
	} {
		if bad.validateDelivery() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	sc := startDeliveringSMSC(t)
	t.Setenv("TEST_POOL_PASSWORD", "")
	pm := NewPoolManager(nil, openTestStore(t).logger)
	defer pm.Close()
	cfg := &SouthboundPoolConfig{Name: "p", Host: "127.0.0.1", Port: sc.ln.Addr().(*net.TCPAddr).Port, PasswordEnv: "TEST_POOL_PASSWORD"}
	if err := pm.Add(context.Background(), cfg); err == nil {
		t.Error("empty password accepted")
	}
	t.Setenv("TEST_POOL_PASSWORD", "secret")
	if err := pm.Add(context.Background(), cfg); err != nil || cfg.Password != "" {
		t.Errorf("%v, password in the stored config: %q", err, cfg.Password)
	}
}

// 500 messages wait for their delivery at the same time, with the default 8
// forward workers of the test.
func TestDeliveryWindow(t *testing.T) {
	const n = 500
	sc := startDeliveringSMSC(t)
	g := deliveryGateway(t, sc, SouthboundPoolConfig{ResponseTimeoutSec: 3})
	for i := range n {
		sc.mu.Lock()
		sc.plans[fmt.Sprintf("9991%07d", i)] = []answer{{silent: true}}
		sc.mu.Unlock()
	}
	for i := range n {
		g.submit(t, fmt.Sprintf("9991%07d", i))
	}
	waitUntil(t, "all submits in progress", func() bool {
		sc.mu.Lock()
		defer sc.mu.Unlock()
		return len(sc.got) == n
	})
	if d := time.Since(sc.got[0].at); d > 3*time.Second {
		t.Errorf("took %v: not in progress at the same time", d)
	}
	g.collect(n, 10*time.Second)
}

// After a crash, a message that was being delivered ends as unknown, and one
// that was only waiting its turn is sent.
func TestDeliveriesAfterACrash(t *testing.T) {
	url := pgtest.URL(t)
	store := openStore(t, url, zaptest.NewLogger(t))
	past := time.Now().Add(-time.Second)
	sent := PendingSubmit{GwMsgID: gwID("sent"), ConnID: "rest-api", MSISDN: "111", NextAttempt: past}
	waiting := PendingSubmit{GwMsgID: gwID("waiting"), ConnID: "rest-api", MSISDN: "111", NextAttempt: past}
	storeWaiting(t, store, &sent, &waiting)
	if due, err := store.DrainSubmitRetries(0); len(due) != 2 || err != nil {
		t.Fatal(due, err)
	}
	if err := store.MarkSent(&sent); err != nil {
		t.Fatal(err)
	}
	// the results of these two were known, but maybe not reported yet
	storeDelivery(t, store, &PendingSubmit{GwMsgID: gwID("rejected"), ConnID: "rest-api", Sent: true, Final: &finalReceipt{Stat: "UNDELIV", Err: "032", Reason: "refused"}})
	storeDelivery(t, store, &PendingSubmit{GwMsgID: gwID("delivered"), ConnID: "rest-api", Sent: true, SmscMsgID: "S-1"})

	store.abandon()
	store = openStore(t, url, store.logger) // the gateway starts again
	r := NewRouter(store, newTestMetrics(), Config{}, store.logger)
	if err := r.recoverAll(); err != nil {
		t.Fatal(err)
	}
	if st := logEntry(t, store, gwID("sent")); st.DLRStatus != "UNKNOWN" {
		t.Errorf("sent: %+v", st)
	}
	if st := logEntry(t, store, gwID("rejected")); st.DLRStatus != "UNDELIV" || st.Reason != "refused" {
		t.Errorf("rejected: %+v", st)
	}
	if st := logEntry(t, store, gwID("delivered")); st.Status != "forwarded" || st.SmscMsgID != "S-1" {
		t.Errorf("delivered: %+v", st)
	}
	due, err := store.DrainSubmitRetries(0)
	if err != nil || len(due) != 1 || due[0].GwMsgID != gwID("waiting") || due[0].Sent {
		t.Errorf("queued again: %+v %v", due, err)
	}
	if left, _ := store.activeDeliveries(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// The alert can come while the attempt that fails is still running.
func TestAlertDuringAnAttempt(t *testing.T) {
	sc := startDeliveringSMSC(t)
	slow := absentAlertSet
	slow.wait = time.Second
	sc.plans[testDest] = []answer{slow, delivered}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{RequestAlert: true})
	g.submit(t, testDest)
	waitUntil(t, "first attempt", func() bool { return len(sc.submits(testDest)) == 1 })
	g.router.HandleAlert(&smpp.Alert{SourceAddr: testDest, Available: true})
	if got := g.collect(1, alertSpread+5*time.Second); len(got) != 1 {
		t.Fatalf("receipts %v, want the one of the second attempt", got)
	}
}

func TestRESTMessageGetsTheReason(t *testing.T) {
	sc := startDeliveringSMSC(t)
	sc.plans["1"] = []answer{absentAlertSet}
	sc.plans["2"] = []answer{{status: 0x45, tlvs: smpp.TLVSet{smpp.TagAdditionalStatusInfoText: []byte("call barred\x00")}}}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{})
	for dest, want := range map[string]MessageLogEntry{
		"1": {Status: "accepted", waiting: true, Reason: "absent subscriber"},
		"2": {Status: "failed", DLRStatus: "UNDELIV", Reason: "call barred"},
	} {
		p := &PendingSubmit{GwMsgID: newMsgID(), ConnID: "rest-api", MSISDN: dest, RawBody: BuildSubmitSMBody("3", dest, []byte("hi"))}
		storeNew(t, g.router.store, p)
		g.router.forwardCh <- forwardTask{msg: p}
		waitUntil(t, "a result for "+dest, func() bool { return logEntry(t, g.router.store, p.GwMsgID).Reason != "" })
		if st := logEntry(t, g.router.store, p.GwMsgID); st.Status != want.Status || st.waiting != want.waiting || st.DLRStatus != want.DLRStatus || !strings.Contains(st.Reason, want.Reason) {
			t.Errorf("%s: %+v, want %+v", dest, st, want)
		}
	}
}

// A message that expired while it waited is not sent any more, and the receipt
// has the last known error.
func TestExpiredMessageIsNotSent(t *testing.T) {
	sc := startDeliveringSMSC(t)
	g := deliveryGateway(t, sc, SouthboundPoolConfig{})
	waitUntil(t, "engine bound", func() bool { return g.router.server.GetConnection("engine") != nil })
	now := time.Now()
	storeWaiting(t, g.router.store, &PendingSubmit{GwMsgID: gwID("GW-old"), ConnID: "engine", MSISDN: testDest, SourceAddr: "1",
		RawBody: BuildSubmitSMBody("1", testDest, []byte("hi")), NextAttempt: now.Add(-2 * time.Hour), Deadline: now.Add(-time.Hour),
		LastError: &smpp.StatusError{Status: 8, TLVs: smpp.TLVSet{smpp.TagNetworkErrorCode: {3, 0, 6}}}})
	d := g.collect(1, 5*time.Second)[gwID("GW-old")]
	if d == nil || !strings.Contains(string(d.Payload), "stat:EXPIRED err:006") {
		t.Errorf("receipt %v", d)
	}
	if n := len(sc.submits(testDest)); n != 0 {
		t.Errorf("sent %d times", n)
	}
}

// A held message keeps its rules when its route changes to an ordinary pool.
func TestHeldMessageAfterARouteChange(t *testing.T) {
	sc := startDeliveringSMSC(t)
	sc.plans[testDest] = []answer{{hangUp: true}}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{})
	waitUntil(t, "engine bound", func() bool { return g.router.server.GetConnection("engine") != nil })
	pm := g.router.poolManager
	if err := pm.Add(context.Background(), &SouthboundPoolConfig{Name: "plain", Host: "127.0.0.1",
		Port: sc.ln.Addr().(*net.TCPAddr).Port, SystemID: "gw", Connections: 1}); err != nil {
		t.Fatal(err)
	}
	g.router.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "plain"}}}})
	storeWaiting(t, g.router.store, &PendingSubmit{GwMsgID: gwID("GW-1"), ConnID: "engine", MSISDN: testDest, SourceAddr: "1",
		RawBody: BuildSubmitSMBody("1", testDest, []byte("hi")), NextAttempt: time.Now(), Deadline: time.Now().Add(time.Hour)})
	d := g.collect(1, 5*time.Second)[gwID("GW-1")]
	if d == nil || !strings.Contains(string(d.Payload), "stat:UNKNOWN") {
		t.Errorf("receipt %v", d)
	}
}

// Messages to one handset go one after the other, also when they are read from
// the queue in several batches.
func TestRetriesToOneHandsetDoNotOverlap(t *testing.T) {
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{}, openTestStore(t).logger)
	list := func(ids ...string) (out []*PendingSubmit) {
		for _, id := range ids {
			out = append(out, &PendingSubmit{GwMsgID: gwID(id), MSISDN: "111"})
		}
		return out
	}
	if start, room := r.startRetrying("+111", "p", list("a")); !start || !room {
		t.Error("the first does not start")
	}
	if start, room := r.startRetrying("111", "p", list("b", "c")); start || !room {
		t.Error("two workers for one handset")
	}
	var got []string
	for p := r.nextRetry("111", "p"); p != nil; p = r.nextRetry("111", "p") {
		got = append(got, p.GwMsgID)
	}
	if !slices.Equal(got, ids(list("a", "b", "c"))) {
		t.Errorf("messages %v", got)
	}
	if len(r.handsets) != 0 || len(r.retrying) != 0 {
		t.Errorf("left over: %v %v", r.handsets, r.retrying)
	}
	for i := range minRetrying {
		r.startRetrying(fmt.Sprint(i), "p", nil)
	}
	r.retryHeld([]*PendingSubmit{{GwMsgID: gwID("d"), MSISDN: "111", Pool: "p", NextAttempt: time.Now(), Deadline: time.Now().Add(time.Hour)}})
	if n := r.store.PendingSubmitRetryCount(); n != 1 {
		t.Errorf("%d messages put back, want 1", n)
	}
}

// A relative validity_period runs from when the message was accepted, not from
// its first attempt: here the message waited longer than that.
func TestValidityRunsFromTheAcceptance(t *testing.T) {
	body := smpp.EncodeSubmitSM("1", 1, 1, testDest, 1, 1, 0, 0, 0, 1, []byte("hi"))
	at := strings.Index(string(body), testDest) + len(testDest) + 1 + 3 + 1
	body = []byte(string(body[:at]) + "000000010000000R" + string(body[at:]))
	now := time.Now()
	if _, ok := smpp.ValidityEnd(body, now); !ok {
		t.Fatalf("no validity_period in % x", body)
	}
	p := &PendingSubmit{RawBody: body, EnqueuedAt: now.Add(-2 * time.Hour)}
	p.setDeadline(&DeliveryPolicy{MaxAge: 24 * time.Hour})
	if want := now.Add(-time.Hour); p.Deadline.Sub(want).Abs() > time.Minute {
		t.Errorf("deadline %s, want %s", p.Deadline, want)
	}
}
