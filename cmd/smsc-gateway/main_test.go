package main

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/gateway"
	"github.com/idnteq/go-smsc/smpp"
)

// TestStartupDeliverBeforeBindResp starts the gateway against an SMSC that
// sends an MO before it even answers the bind, which is the earliest a pool
// can hand anything to the router. The router must already have its
// northbound server then: the MO is buffered for the engines and ACKed.
// Before the startup order was fixed, the deliver worker dereferenced the
// router's nil server and the process crashed.
func TestStartupDeliverBeforeBindResp(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	statuses := make(chan uint32, 1)
	go fakeSMSC(t, ln, statuses)

	cfg := gateway.LoadConfig()
	cfg.DataDir = t.TempDir()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.MetricsAddr = "127.0.0.1:0"
	cfg.SMSCHost = "127.0.0.1"
	cfg.SMSCPort = ln.Addr().(*net.TCPAddr).Port
	cfg.PoolConnections = 1
	cfg.BootstrapFile = ""
	cfg.Device.Addrs = nil

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, zap.NewNop()) }()

	select {
	case status := <-statuses:
		if status != smpp.StatusOK {
			t.Fatalf("deliver_sm_resp status 0x%08X, want ESME_ROK", status)
		}
	case err := <-done:
		t.Fatalf("gateway stopped before answering the MO: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no deliver_sm_resp within 10 s")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("gateway did not stop within 10 s")
	}
}

// fakeSMSC accepts one bind. Before the bind_resp it sends an MO deliver_sm
// and reports the status of the gateway's deliver_sm_resp.
func fakeSMSC(t *testing.T, ln net.Listener, statuses chan<- uint32) {
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	bind, err := readPDU(conn)
	if err != nil {
		t.Errorf("read bind: %v", err)
		return
	}
	mo := smpp.EncodeSubmitSM("491700000001", 1, 1, "1234", 0, 0, 0, 0, 0, 0, []byte("hello"))
	if _, err := conn.Write(smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdDeliverSM, SequenceNumber: 1, Body: mo})); err != nil {
		t.Errorf("write deliver_sm: %v", err)
		return
	}
	resp, err := readPDU(conn)
	if err != nil {
		return // the gateway died
	}
	if resp.CommandID != smpp.CmdDeliverSMResp || resp.SequenceNumber != 1 {
		t.Errorf("got command 0x%08X seq %d, want deliver_sm_resp seq 1", resp.CommandID, resp.SequenceNumber)
		return
	}
	statuses <- resp.CommandStatus

	bindResp := &smpp.PDU{CommandID: bind.CommandID | 0x80000000, SequenceNumber: bind.SequenceNumber, Body: []byte("fake\x00")}
	if _, err := conn.Write(smpp.EncodePDU(bindResp)); err != nil {
		return
	}
	for {
		p, err := readPDU(conn)
		if err != nil {
			return
		}
		switch p.CommandID {
		case smpp.CmdEnquireLink, smpp.CmdUnbind:
			_, _ = conn.Write(smpp.EncodePDU(&smpp.PDU{CommandID: p.CommandID | 0x80000000, SequenceNumber: p.SequenceNumber}))
		}
	}
}

func readPDU(r io.Reader) (*smpp.PDU, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, n)
	copy(buf, hdr[:])
	if _, err := io.ReadFull(r, buf[4:]); err != nil {
		return nil, err
	}
	return smpp.DecodePDU(buf)
}
