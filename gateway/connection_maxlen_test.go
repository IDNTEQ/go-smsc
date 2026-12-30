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
		c.ReadLoop(make(chan struct{}), BindConfig{}, func(*Connection, uint32, []byte) {}, func(*Connection, uint32, uint32) {}, nil)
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

// An engine that does not read its receipts loses the session after writeWait;
// the writers do not wait for it any longer, also those behind the first.
func TestConnectionWriteTimeout(t *testing.T) {
	near, far := net.Pipe() // no buffer: a write blocks until far reads
	defer func() { _ = far.Close() }()
	c := NewConnection("stuck", near, zap.NewNop())
	c.writeWait = 50 * time.Millisecond
	errs := make(chan error, 5)
	for range cap(errs) {
		go func() {
			_, err := c.SendDeliverSM([]byte("receipt"))
			errs <- err
		}()
	}
	for range cap(errs) {
		select {
		case err := <-errs:
			if err == nil {
				t.Error("a write nobody read succeeded")
			}
		case <-time.After(5 * time.Second):
			_ = near.Close()
			t.Fatal("a writer still waits for an engine that does not read")
		}
	}
	if _, err := far.Read(make([]byte, 64)); err == nil {
		_, err = far.Read(make([]byte, 64))
		if err == nil {
			t.Error("the session is still open")
		}
	}
}
