package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
)

// fakeSMSC is a minimal downstream SMSC that behaves like the lab's SS7
// gateway for OTA messages: a delivered message gets a receipt with the
// handset's SMS-DELIVER-REPORT in vendor TLV 0x1400; a refused one gets
// submit_sm_resp 0x45 and then an UNDELIV receipt under a fresh id.
type fakeSMSC struct {
	ln       net.Listener
	refuse   map[string]bool // destination -> answer 0x45
	report   []byte
	errRep   []byte
	mu       sync.Mutex
	seq      uint32
	nextID   int
	received [][]byte // submit_sm bodies
	enquires int
	// backToBack: write a receipt in the same TCP write as its
	// submit_sm_resp, as ss7-gateway's GW-22 does (resp, then receipt).
	backToBack bool
}

func startFakeSMSC(t *testing.T) *fakeSMSC {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMSC{ln: ln, refuse: map[string]bool{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeSMSC) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

func (f *fakeSMSC) write(c net.Conn, cmd, status, seq uint32, body []byte) {
	_, _ = c.Write(smpp.EncodePDU(&smpp.PDU{CommandID: cmd, CommandStatus: status, SequenceNumber: seq, Body: body}))
}

func (f *fakeSMSC) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	hdr := make([]byte, 16)
	for {
		if _, err := io.ReadFull(c, hdr); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(hdr)
		body := make([]byte, n-16)
		if _, err := io.ReadFull(c, body); err != nil {
			return
		}
		cmd := binary.BigEndian.Uint32(hdr[4:])
		seq := binary.BigEndian.Uint32(hdr[12:])
		switch cmd {
		case smpp.CmdBindTransceiver:
			f.write(c, smpp.CmdBindTransceiverResp, 0, seq, []byte("fake\x00"))
		case smpp.CmdEnquireLink:
			f.mu.Lock()
			f.enquires++
			f.mu.Unlock()
			f.write(c, smpp.CmdEnquireLinkResp, 0, seq, nil)
		case smpp.CmdSubmitSM:
			src, dst, _, _ := smpp.ParseDeliverSM(body) // same layout
			f.mu.Lock()
			f.received = append(f.received, body)
			f.nextID++
			id := fmt.Sprintf("SMSC-%d", f.nextID)
			refuse := f.refuse[dst]
			f.seq++
			dseq := 1000 + f.seq
			f.mu.Unlock()
			if refuse {
				f.write(c, smpp.CmdSubmitSMResp, 0x45, seq, nil)
				time.Sleep(200 * time.Millisecond)
				f.mu.Lock()
				f.nextID++
				fresh := fmt.Sprintf("SMSC-%d", f.nextID)
				f.mu.Unlock()
				f.write(c, smpp.CmdDeliverSM, 0, dseq, receipt(dst, src, fresh, "UNDELIV", f.errRep))
			} else if f.backToBack {
				resp := smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdSubmitSMResp, SequenceNumber: seq, Body: append([]byte(id), 0)})
				dlr := smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdDeliverSM, SequenceNumber: dseq, Body: receipt(dst, src, id, "DELIVRD", f.report)})
				_, _ = c.Write(append(resp, dlr...))
			} else {
				f.write(c, smpp.CmdSubmitSMResp, 0, seq, append([]byte(id), 0))
				time.Sleep(50 * time.Millisecond)
				f.write(c, smpp.CmdDeliverSM, 0, dseq, receipt(dst, src, id, "DELIVRD", f.report))
			}
		}
	}
}

func receipt(src, dst, id, stat string, report []byte) []byte {
	text := []byte("id:" + id + " sub:001 dlvrd:001 submit date:2612080900 done date:2612080900 stat:" + stat + " err:000 text:")
	var b bytes.Buffer
	b.WriteString("\x00\x01\x01" + src + "\x00\x00\x00" + dst + "\x00")
	b.Write([]byte{0x04, 0x7f, 0x00, 0x00, 0x00, 0x00, 0x00, 0xf6, 0x00})
	b.WriteByte(byte(len(text)))
	b.Write(text)
	put := func(tag uint16, v []byte) {
		var h [4]byte
		binary.BigEndian.PutUint16(h[:], tag)
		binary.BigEndian.PutUint16(h[2:], uint16(len(v)))
		b.Write(h[:])
		b.Write(v)
	}
	put(0x001E, append([]byte(id), 0))
	put(0x1400, report)
	return b.Bytes()
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestOTAReceiptPassthrough: an engine submits an OTA packet through the
// gateway; the receipt reaches the engine with PID, DCS and TLV 0x1400
// unchanged and the gateway's message id. A refused submit is not resent,
// and the SMSC's UNDELIV receipt with the report reaches the engine under the
// gateway id.
func TestOTAReceiptPassthrough(t *testing.T) {
	logger := zaptest.NewLogger(t)
	sc := startFakeSMSC(t)
	sc.report, _ = hex.DecodeString("40077ff629027100002412b00011")
	sc.errRep, _ = hex.DecodeString("00d500")
	sc.refuse["99910000098"] = true

	store := openTestStore(t)
	cfg := Config{
		ListenAddr:          fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		ForwardQueueSize:    100,
		MaxSubmitRetries:    3,
		ReconnectGraceSec:   5,
		RejectReceiptWaitMs: 2000,
	}
	router := NewRouter(store, newTestMetrics(), cfg, logger)
	pm := NewPoolManager(router.HandleDeliver, logger)
	router.SetPoolManager(pm)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := pm.Add(ctx, &SouthboundPoolConfig{Name: "sb", Host: "127.0.0.1", Port: sc.port(),
		SystemID: "gw", Password: "pw", Connections: 1, WindowSize: 10}); err != nil {
		t.Fatal(err)
	}
	defer pm.Close()
	router.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "sb"}}}})
	router.StartForwardWorkers(2)

	ccs := NewConnectionConfigStore(store)
	if _, err := BootstrapClients(ccs, []string{"engine:secret"}); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, ccs, newTestMetrics(), logger)
	srv.SetRouter(router)
	router.SetServer(srv)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	got := make(chan *smpp.Deliver, 4)
	host, portStr, _ := net.SplitHostPort(cfg.ListenAddr)
	var port int
	if _, err := fmt.Sscan(portStr, &port); err != nil {
		t.Fatalf("parse port %q: %v", portStr, err)
	}
	engine := smpp.NewClient(smpp.Config{Host: host, Port: port, SystemID: "engine", Password: "secret",
		SourceAddr: "99900050", EnquireLinkSec: 30}, func(d *smpp.Deliver) error { got <- d; return nil }, logger)
	if err := engine.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = engine.Close() }()

	packet, _ := hex.DecodeString("027000002815060303b00011")
	submit := func(dst string) string {
		resp, err := engine.Submit(&smpp.SubmitRequest{MSISDN: dst, DestTON: 1, DestNPI: 1, ESMClass: 0x40,
			ProtocolID: 0x7f, DataCoding: 0xf6, Payload: packet, RegisterDLR: true})
		if err != nil || resp.Error != nil {
			t.Fatalf("submit: %v %v", err, resp)
		}
		return resp.MessageID
	}
	wait := func() *smpp.Deliver {
		select {
		case d := <-got:
			return d
		case <-time.After(6 * time.Second):
			t.Fatal("no receipt at the engine")
		}
		return nil
	}

	// Delivered: the report passes through.
	gwID := submit("99910000099")
	d := wait()
	if d.ReceiptMessageID() != gwID {
		t.Fatalf("receipt id %q, want gateway id %q", d.ReceiptMessageID(), gwID)
	}
	if r := smpp.ParseDLRReceipt(string(d.Payload)); r == nil || r.MessageID != gwID || r.Status != "DELIVRD" {
		t.Fatalf("receipt text %q", d.Payload)
	}
	if d.ProtocolID != 0x7f || d.DataCoding != 0xf6 || !bytes.Equal(d.TLVs[0x1400], sc.report) {
		t.Fatalf("pid %02x dcs %02x report %x", d.ProtocolID, d.DataCoding, d.TLVs[0x1400])
	}
	// The submit reached the SMSC unchanged (PID 7F, DCS F6, UDHI).
	sc.mu.Lock()
	first := sc.received[0]
	sc.mu.Unlock()
	if !bytes.Contains(first, packet) {
		t.Fatalf("packet changed on the way south")
	}

	// Refused: one submit only, then the SMSC's failure receipt under the gateway id.
	gwID2 := submit("99910000098")
	d = wait()
	if d.ReceiptMessageID() != gwID2 {
		t.Fatalf("refused: receipt id %q, want %q", d.ReceiptMessageID(), gwID2)
	}
	if r := smpp.ParseDLRReceipt(string(d.Payload)); r == nil || r.Status != "UNDELIV" {
		t.Fatalf("refused: receipt %q", d.Payload)
	}
	if !bytes.Equal(d.TLVs[0x1400], sc.errRep) {
		t.Fatalf("refused: report %x", d.TLVs[0x1400])
	}
	time.Sleep(2500 * time.Millisecond) // past the wait: no synthetic receipt, no resubmit
	select {
	case extra := <-got:
		t.Fatalf("unexpected extra deliver: %q", extra.Payload)
	default:
	}
	sc.mu.Lock()
	n := len(sc.received)
	sc.mu.Unlock()
	if n != 2 {
		t.Fatalf("SMSC saw %d submits, want 2 (no resubmit of a refused OTA packet)", n)
	}
}

// TestRefusedSubmitWithoutReceipt: without an SMSC receipt the engine gets a
// synthetic UNDELIV carrying the SMPP status as err.
func TestRefusedSubmitWithoutReceipt(t *testing.T) {
	logger := zaptest.NewLogger(t)
	r := NewRouter(openTestStore(t), newTestMetrics(), Config{ForwardQueueSize: 10, RejectReceiptWaitMs: 100}, logger)
	storeRefused(t, r, refusedMessage(gwID("gw-1"), "conn-x", "99910000098", "99900050"))
	if rs := r.takeRejected("99910000098", "99900050"); rs == nil || rs.gwMsgID != gwID("gw-1") {
		t.Fatalf("refused submit not found by address")
	}
	if rs := r.takeRejected("99910000098", "99900050"); rs != nil {
		t.Fatalf("refused submit matched twice")
	}
}

// A refused message still gets its failure receipt, and is not sent again,
// when the gateway stops during the wait or the SMSC's receipt is unusable.
func TestRefusedSubmitAlwaysEnds(t *testing.T) {
	for name, end := range map[string]func(r *Router){
		"stopped during the wait": func(r *Router) {
			r.StopDeliveries()
			if err := NewRouter(r.store, newTestMetrics(), Config{}, r.logger).RecoverDeliveries(); err != nil {
				t.Fatal(err)
			}
		},
		"receipt that cannot be translated": func(r *Router) {
			rs := r.takeRejected("99910000098", "")
			r.routeRefusedReceipt(&earlyReceipt{d: &smpp.Deliver{Body: []byte("not a deliver_sm")}, status: "UNDELIV"}, "1", rs)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := openTestStore(t)
			r := NewRouter(store, newTestMetrics(), Config{RejectReceiptWaitMs: 60000}, zaptest.NewLogger(t))
			p := refusedMessage(gwID("gw-1"), "rest-api", "99910000098", "99900050")
			storeRefused(t, r, p)
			end(r)
			if st := logEntry(t, store, p.GwMsgID); st.Status != "failed" || st.DLRStatus != "UNDELIV" {
				t.Errorf("status %+v", st)
			}
			if left := activeIDs(t, store); len(left) != 0 {
				t.Errorf("left in the store: %v", left)
			}
		})
	}
}

// refusedMessage is a message that an SMSC refused.
func refusedMessage(gwMsgID, connID, dest, source string) *PendingSubmit {
	return &PendingSubmit{GwMsgID: gwMsgID, ConnID: connID, MSISDN: dest, SourceAddr: source, RawBody: BuildSubmitSMBody(source, dest, []byte("hi"))}
}

// storeRefused stores a message as sent and refused by its SMSC.
func storeRefused(t *testing.T, r *Router, p *PendingSubmit) {
	t.Helper()
	storeNew(t, r.store, p)
	if err := r.markSent(p); err != nil {
		t.Fatal(err)
	}
	r.awaitRejectReceipt(p, 0x45)
}

// A receipt that the gateway makes itself has the addresses of the message
// swapped, each with its TON and NPI, like the receipt of an SMSC.
func TestOwnReceiptAddresses(t *testing.T) {
	p := refusedMessage(gwID("GW-1"), "engine", "99910000098", "IDNTEQ")
	p.RawBody = []byte("\x00\x05\x00IDNTEQ\x00\x02\x0899910000098\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x02hi")
	d, err := smpp.ParseDeliver(receiptBody(p, []byte("id:GW-1 stat:UNKNOWN")))
	if err != nil {
		t.Fatal(err)
	}
	if d.SourceAddr != "99910000098" || d.DestAddr != "IDNTEQ" || string(d.Payload) != "id:GW-1 stat:UNKNOWN" {
		t.Errorf("receipt %+v", d)
	}
	want := "\x00\x02\x0899910000098\x00\x05\x00IDNTEQ\x00\x04"
	if got := string(d.Body[:len(want)]); got != want {
		t.Errorf("addresses %q, want %q", got, want)
	}

	// All the way to the client, after an unknown outcome.
	store := openTestStore(t)
	r := NewRouter(store, newTestMetrics(), Config{ReconnectGraceSec: 60}, zaptest.NewLogger(t))
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), r.logger))
	r.giveUp(p, "UNKNOWN", nil, "test")
	stored, err := store.StoredDelivers("engine", false, []string{}, 10)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored %v, %v", stored, err)
	}
	if got := string(stored[0].PDUBody[:len(want)]); got != want {
		t.Errorf("addresses %q, want %q", got, want)
	}
}
