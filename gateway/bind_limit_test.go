package gateway

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
)

// rawBind opens a connection, sends bind_transceiver and returns the
// command_status of the answer and whether the server then closed the
// connection.
func rawBind(t *testing.T, addr, systemID, password string) (uint32, bool) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	body := append([]byte(systemID), 0)
	body = append(body, append([]byte(password), 0)...)
	body = append(body, 0, 0x34, 0, 0, 0) // system_type, interface_version, ton, npi, address_range
	if _, err := c.Write(smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdBindTransceiver, SequenceNumber: 1, Body: body})); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	hdr := make([]byte, 16)
	if _, err := io.ReadFull(c, hdr); err != nil {
		t.Fatalf("bind %s: no answer: %v", systemID, err)
	}
	if n := binary.BigEndian.Uint32(hdr[0:4]); n > 16 {
		_, _ = io.ReadFull(c, make([]byte, n-16))
	}
	status := binary.BigEndian.Uint32(hdr[8:12])
	_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	_, err = c.Read(make([]byte, 1))
	closed := err == io.EOF
	return status, closed
}

func TestServer_BindFailLimit(t *testing.T) {
	logger := zaptest.NewLogger(t)
	store := openTestStore(t)
	metrics := newTestMetrics()
	cfg := Config{
		ListenAddr:     fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		BindFailLimit:  3,
		BindFailWindow: time.Minute,
	}
	srv := NewServer(cfg, metrics, logger)
	srv.SetRouter(NewRouter(store, metrics, cfg, logger))
	ccs := NewConnectionConfigStore(store)
	srv.SetConnConfigStore(ccs)
	if _, err := BootstrapClients(ccs, []string{"esme:secret"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	if st, _ := rawBind(t, cfg.ListenAddr, "esme", "secret"); st != smpp.StatusOK {
		t.Fatalf("good bind: status %#x", st)
	}
	// Three failures: a wrong password and an unknown account count alike.
	for i, try := range [][2]string{{"esme", "wrong"}, {"nobody", "x"}, {"esme", "wrong"}} {
		if st, _ := rawBind(t, cfg.ListenAddr, try[0], try[1]); st == smpp.StatusOK || st == smpp.StatusBindFail {
			t.Fatalf("failed bind %d: status %#x", i, st)
		}
	}
	// The address is now refused, even with the right password, and closed.
	st, closed := rawBind(t, cfg.ListenAddr, "esme", "secret")
	if st != smpp.StatusBindFail || !closed {
		t.Fatalf("limited bind: status %#x closed %v", st, closed)
	}
	if got := testutil.ToFloat64(metrics.BindRefused.WithLabelValues("auth")); got != 3 {
		t.Errorf("auth refusals %v, want 3", got)
	}
	if got := testutil.ToFloat64(metrics.BindRefused.WithLabelValues("limited")); got != 1 {
		t.Errorf("limited refusals %v, want 1", got)
	}
	found := false
	for _, e := range srv.Events.List() {
		if e.Text == "binds from 127.0.0.1 refused for a while · too many failed binds" {
			found = true
		}
	}
	if !found {
		t.Errorf("no event for the limited address: %+v", srv.Events.List())
	}

	// A new window lets the address bind again.
	srv.bindLimiter.mu.Lock()
	srv.bindLimiter.start = time.Now().Add(-2 * time.Minute)
	srv.bindLimiter.mu.Unlock()
	if st, _ := rawBind(t, cfg.ListenAddr, "esme", "secret"); st != smpp.StatusOK {
		t.Fatalf("bind after the window: status %#x", st)
	}
}

func TestServer_BindFailLimitOff(t *testing.T) {
	if s := NewServer(Config{}, newTestMetrics(), zaptest.NewLogger(t)); s.bindLimiter != nil {
		t.Error("limiter on without GW_BIND_FAIL_LIMIT")
	}
}

// TestAddrLimiter_NoGlobalLockout: failures from many addresses never refuse
// an address that has not failed itself.
func TestAddrLimiter_NoGlobalLockout(t *testing.T) {
	l := newAddrLimiter(2, 10, time.Minute)
	now := time.Now()
	for i := range 50 {
		ip := net.IPv4(10, 0, byte(i/256), byte(i%256))
		l.failed(ip, now)
		l.failed(ip, now)
	}
	if l.blocked(net.IPv4(192, 0, 2, 1), now) {
		t.Error("an address without failures is refused")
	}
	if !l.blocked(net.IPv4(10, 0, 0, 0), now) {
		t.Error("an address at the limit is not refused")
	}
	if len(l.fails) > 10 {
		t.Errorf("%d addresses recorded, limit 10", len(l.fails))
	}
}
