package mocksmsc

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// TestServer_ClosesOnOversizePDU: the mock SMSC drops a client announcing a
// PDU past smpp.MaxPDULength instead of allocating its body.
func TestServer_ClosesOnOversizePDU(t *testing.T) {
	s := NewServer(Config{Port: 0}, zap.NewNop())
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", s.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	hdr := make([]byte, 16)
	binary.BigEndian.PutUint32(hdr, 0xFFFFFFFF)
	binary.BigEndian.PutUint32(hdr[4:], smpp.CmdBindTransceiver)
	if _, err := conn.Write(hdr); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 16)); err == nil {
		t.Fatal("connection still open after an oversize command_length")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("connection still open after an oversize command_length")
	}
}

// TestServer_MO: the card's answer follows the receipt, whether the submit is
// answered at once or after the delivery.
func TestServer_MO(t *testing.T) {
	for name, respDelay := range map[string]int{"response at once": 0, "response after delivery": 5} {
		t.Run(name, func(t *testing.T) {
			s := NewServer(Config{Host: "127.0.0.1", RespDelayMs: respDelay, DLRDelayMs: 5, DLRSuccessRate: 1, EnableMO: true, MODelayMs: 5, MOPayload: []byte{1, 2, 3}}, zap.NewNop())
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			got := make(chan *smpp.Deliver, 2)
			pool := smpp.NewPool(smpp.Config{Host: "127.0.0.1", Port: s.Port(), SystemID: "t", Password: "t", SourceAddr: "357"},
				smpp.PoolConfig{Connections: 1, DeliverWorkers: 1}, func(d *smpp.Deliver) error { got <- d; return nil }, zap.NewNop())
			if err := pool.Connect(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pool.Close() }()
			if _, err := pool.Submit(&smpp.SubmitRequest{MSISDN: "99910000001", Payload: []byte("x"), RegisterDLR: true}); err != nil {
				t.Fatal(err)
			}
			for _, wantDLR := range []bool{true, false} {
				select {
				case d := <-got:
					if smpp.IsDLR(d.ESMClass) != wantDLR {
						t.Fatalf("receipt = %v, want %v", !wantDLR, wantDLR)
					}
					if !wantDLR && (d.SourceAddr != "99910000001" || d.DestAddr != "357" || string(d.Payload) != "\x01\x02\x03") {
						t.Fatalf("MO %+v", d)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("nothing came, want receipt %v", wantDLR)
				}
			}
		})
	}
}
