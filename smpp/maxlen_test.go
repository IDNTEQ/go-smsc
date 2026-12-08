package smpp

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"go.uber.org/zap"
)

// oversizeHeader is a PDU header whose command_length is past MaxPDULength.
func oversizeHeader(n uint32) []byte {
	h := make([]byte, pduHeaderLen)
	binary.BigEndian.PutUint32(h[0:], n)
	binary.BigEndian.PutUint32(h[4:], CmdDeliverSM)
	binary.BigEndian.PutUint32(h[12:], 9)
	return h
}

func TestDecodePDU_RejectsOversizeCommandLength(t *testing.T) {
	for _, n := range []uint32{MaxPDULength + 1, 0xFFFFFFFF} {
		data := oversizeHeader(n)
		if _, err := DecodePDU(data); err == nil {
			t.Fatalf("command_length %d accepted", n)
		}
	}
	// The cap itself is accepted.
	buf := make([]byte, MaxPDULength)
	copy(buf, oversizeHeader(MaxPDULength))
	if _, err := DecodePDU(buf); err != nil {
		t.Fatalf("command_length at the cap refused: %v", err)
	}
}

// TestClient_DisconnectsOnOversizePDU: a peer announcing a PDU past the cap
// is dropped without the client reading or allocating its body.
func TestClient_DisconnectsOnOversizePDU(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		hdr := make([]byte, pduHeaderLen)
		if _, err := readFull(conn, hdr); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(hdr)-pduHeaderLen)
		if _, err := readFull(conn, body); err != nil {
			return
		}
		seq := binary.BigEndian.Uint32(hdr[12:])
		_, _ = conn.Write(EncodePDU(&PDU{CommandID: CmdBindTransceiverResp, SequenceNumber: seq, Body: []byte("smsc\x00")}))
		_, _ = conn.Write(oversizeHeader(0xFFFFFFF0))
		buf := make([]byte, 64)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	c := NewClient(Config{Host: "127.0.0.1", Port: port, SystemID: "a", Password: "b", EnquireLinkSec: 30},
		func(*Deliver) error { return nil }, zap.NewNop())
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	deadline := time.Now().Add(3 * time.Second)
	for c.IsBound() {
		if time.Now().After(deadline) {
			t.Fatal("client still bound after an oversize command_length")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
