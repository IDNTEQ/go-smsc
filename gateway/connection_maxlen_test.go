package gateway

import (
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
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

// countedConn counts the writes.
type countedConn struct {
	net.Conn
	writes atomic.Int32
}

func (c *countedConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

// What comes during a write goes out in one more, whole and once: the answer to
// a submit_sm does not queue behind each receipt.
func TestConnectionWritesTogether(t *testing.T) {
	near, far := net.Pipe() // no buffer: a write blocks until far reads
	defer func() { _ = far.Close() }()
	conn := &countedConn{Conn: near}
	c := NewConnection("busy", conn, zap.NewNop())
	const n = 50
	errs := make(chan error, n)
	send := func() {
		_, err := c.SendDeliverSM([]byte("receipt"))
		errs <- err
	}
	go send()
	for conn.writes.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	for range n - 1 {
		go send()
	}
	for {
		c.nextMu.Lock()
		waiting := 0
		if c.next != nil {
			waiting = len(c.next.data) / (16 + len("receipt"))
		}
		c.nextMu.Unlock()
		if waiting == n-1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	seen := map[uint32]bool{}
	for range n {
		raw := make([]byte, 16+len("receipt"))
		if _, err := io.ReadFull(far, raw); err != nil {
			t.Fatal(err)
		}
		pdu, err := smpp.DecodePDU(raw)
		if err != nil {
			t.Fatal(err)
		}
		if string(pdu.Body) != "receipt" || seen[pdu.SequenceNumber] {
			t.Fatalf("PDU %d: %q, seen before: %v", pdu.SequenceNumber, pdu.Body, seen[pdu.SequenceNumber])
		}
		seen[pdu.SequenceNumber] = true
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if w := conn.writes.Load(); w != 2 {
		t.Errorf("%d PDUs took %d writes, want 2", n, w)
	}
}
