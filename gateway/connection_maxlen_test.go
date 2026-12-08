package gateway

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// TestConnection_ClosesOnOversizePDU: an engine announcing a PDU past
// smpp.MaxPDULength ends the read loop before any body is allocated or read.
func TestConnection_ClosesOnOversizePDU(t *testing.T) {
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	c := NewConnection("pending-1", server, zap.NewNop())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.ReadLoop(make(chan struct{}), BindConfig{}, func(string, uint32, []byte) {}, func(string, uint32, uint32) {}, nil)
	}()
	hdr := make([]byte, 16)
	binary.BigEndian.PutUint32(hdr, smpp.MaxPDULength+1)
	binary.BigEndian.PutUint32(hdr[4:], smpp.CmdSubmitSM)
	if _, err := client.Write(hdr); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("read loop still running after an oversize command_length")
	}
}
