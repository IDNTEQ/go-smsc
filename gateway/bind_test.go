package gateway

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
)

// The SMPP server does not start without accounts: there is no shared password.
func TestServer_NeedsAccounts(t *testing.T) {
	s := NewServer(Config{ListenAddr: "127.0.0.1:0"}, nil, newTestMetrics(), zaptest.NewLogger(t))
	if err := s.Start(); err == nil || !strings.Contains(err.Error(), "accounts") {
		t.Fatalf("Start without accounts: %v", err)
	}
}

// The version is negotiated per bind: a client that binds with 5.0 learns
// that the gateway speaks it, one with 3.4 gets a plain response.
func TestServer_VersionPerBind(t *testing.T) {
	logger := zaptest.NewLogger(t)
	store := openTestStore(t)
	port := freePort(t)
	cfg := Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", port)}
	srv := NewServer(cfg, testAccounts(t, store, "engine:secret"), newTestMetrics(), logger)
	srv.SetRouter(NewRouter(store, newTestMetrics(), cfg, logger))
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)

	for _, version := range []byte{0x34, 0x50} {
		conn, err := net.DialTimeout("tcp", cfg.ListenAddr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write(smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdBindTransceiver, SequenceNumber: 1,
			Body: smpp.EncodeBind(smpp.BindTransceiver, "engine", "secret", "", version)})); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 256)
		n, err := conn.Read(buf)
		_ = conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		pdu, err := smpp.DecodePDU(buf[:n])
		if err != nil || pdu.CommandStatus != smpp.StatusOK {
			t.Fatalf("version %#x: %+v %v", version, pdu, err)
		}
		_, tlvs := smpp.ParseBindResp(pdu.CommandID, pdu.Body)
		if v, ok := tlvs.GetUint8(smpp.TagSCInterfaceVersion); ok != (version == 0x50) || (ok && v != 0x50) {
			t.Errorf("version %#x: sc_interface_version %#x %v", version, v, ok)
		}
	}

	c := smpp.NewClient(smpp.Config{Host: "127.0.0.1", Port: port, SystemID: "engine", Password: "secret", InterfaceVersion: 0x50}, nil, logger)
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
}
