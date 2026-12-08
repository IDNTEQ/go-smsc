package mocksmsc

import (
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
