package gateway

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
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

// Several sessions of one client stay up side by side (the second does not
// close the first), a receipt goes to one that can receive, and max_binds
// refuses the bind itself.
func TestServer_SeveralSessionsOfOneClient(t *testing.T) {
	logger := zaptest.NewLogger(t)
	store := openTestStore(t)
	port := freePort(t)
	cfg := Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", port)}
	accounts := testAccounts(t, store, "engine:secret")
	acct, err := accounts.Get("engine")
	if err != nil {
		t.Fatal(err)
	}
	acct.MaxBinds = 4
	if err := accounts.Put(acct); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, accounts, newTestMetrics(), logger)
	srv.SetRouter(NewRouter(store, newTestMetrics(), cfg, logger))
	srv.router.SetServer(srv)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)

	var got [4]atomic.Int32
	var clients []*smpp.Client
	for i, mode := range []smpp.BindMode{smpp.BindTransmitter, smpp.BindTransceiver, smpp.BindReceiver, smpp.BindTransceiver} {
		c := smpp.NewClient(smpp.Config{Host: "127.0.0.1", Port: port, SystemID: "engine", Password: "secret", BindMode: mode},
			func(*smpp.Deliver) error { got[i].Add(1); return nil }, logger)
		if err := c.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		clients = append(clients, c)
	}
	fifth := smpp.NewClient(smpp.Config{Host: "127.0.0.1", Port: port, SystemID: "engine", Password: "secret"}, nil, logger)
	if err := fifth.Connect(context.Background()); err == nil {
		_ = fifth.Close()
		t.Error("a bind past max_binds was accepted")
	}
	waitUntil(t, "4 sessions", func() bool { return srv.ConnectionCount() == 4 })
	time.Sleep(50 * time.Millisecond)
	for i, c := range clients {
		if !c.IsBound() {
			t.Errorf("session %d was closed", i)
		}
	}
	if ids := srv.BoundConnectionIDs(); len(ids) != 1 || ids[0] != "engine" {
		t.Errorf("clients %v", ids)
	}

	// The answer to a submit goes to the session that sent it.
	for _, i := range []int{0, 1, 3} {
		if resp, err := clients[i].Submit(&smpp.SubmitRequest{MSISDN: "4917", Payload: []byte("x")}); err != nil || resp.Error != nil {
			t.Fatalf("submit on session %d: %+v %v", i, resp, err)
		}
	}
	if d := srv.GetConnectionDetail("engine"); d == nil || d.TotalSubmits != 3 {
		t.Errorf("detail %+v, want 3 submits over the sessions", d)
	}

	// deliver_sm goes to the sessions that can receive, in turn.
	body := BuildDeliverSMBody("1", "2", 0, []byte("x"))
	for range 9 {
		if _, err := srv.DeliverToConn("engine", body); err != nil {
			t.Fatal(err)
		}
	}
	if a, b, c, d := got[0].Load(), got[1].Load(), got[2].Load(), got[3].Load(); a != 0 || b == 0 || c == 0 || d == 0 || b+c+d != 9 {
		t.Errorf("deliver_sm per session %d %d %d %d", a, b, c, d)
	}

	// The client counts as away when its last session that can receive has
	// ended, although its transmitter is still up: MO wait for it to come back.
	for i, c := range []*smpp.Client{clients[3], clients[2], clients[1]} {
		if _, away := srv.DisconnectedAt("engine"); away {
			t.Errorf("away with %d sessions left", len(clients)-i)
		}
		_ = c.Close()
		waitUntil(t, "the session to leave", func() bool { return srv.ConnectionCount() == len(clients)-1-i })
	}
	if _, away := srv.DisconnectedAt("engine"); !away {
		t.Error("not away with only a transmitter left")
	}
	if _, err := srv.DeliverToConn("engine", body); err == nil {
		t.Error("deliver_sm to a transmitter")
	}
	if err := clients[3].Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, away := srv.DisconnectedAt("engine"); away {
		t.Error("still away after a session came back")
	}
}

// Each client has its own turn: messages to two clients one after the other
// still use all sessions of both.
func TestServer_SessionsInTurnPerClient(t *testing.T) {
	srv := NewServer(Config{}, nil, newTestMetrics(), zaptest.NewLogger(t))
	for _, id := range []string{"a", "a", "b", "b"} {
		c := NewConnection("pending", nil, srv.logger)
		c.SystemID, c.connConfig = id, &ConnectionConfig{}
		if srv.admit(c) != nil {
			t.Fatal("not admitted")
		}
		c.bound.Store(true)
	}
	take := func(id string) *Connection {
		c, d, err := srv.expect(id, false, nil)
		if err != nil {
			t.Error(err)
			return nil
		}
		defer c.answered(d.seq, smpp.StatusOK)
		return c
	}
	seen := map[*Connection]int{}
	for range 10 {
		if !srv.canReceive("a") {
			t.Fatal("a cannot receive")
		}
		seen[take("a")]++
		seen[take("b")]++
	}
	if len(seen) != 4 {
		t.Errorf("%d of 4 sessions used", len(seen))
	}

	// Also when many ask at the same moment.
	var mu sync.Mutex
	var wg sync.WaitGroup
	clear(seen)
	for range 200 {
		wg.Go(func() {
			c := take("a")
			mu.Lock()
			defer mu.Unlock()
			seen[c]++
		})
	}
	wg.Wait()
	for _, n := range seen {
		if n != 100 {
			t.Errorf("%d of 200 deliver_sm on one of two sessions", n)
		}
	}
}

// max_tps of an account is for all its sessions together, also when they
// submit at the same moment.
func TestServer_ClientTPSOverSessions(t *testing.T) {
	srv := NewServer(Config{}, nil, newTestMetrics(), zaptest.NewLogger(t))
	now := time.Unix(1000, 0)
	var taken atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				if srv.takeTPS("engine", 3, now) {
					taken.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := taken.Load(); n != 3 {
		t.Errorf("%d submits in one second, want 3", n)
	}
	if !srv.takeTPS("other", 3, now) || !srv.takeTPS("engine", 3, now.Add(time.Second)) {
		t.Error("the limit holds for another client or the next second")
	}
}

// A second bind on a bound connection is refused and does not count as
// another session.
func TestServer_BindTwiceOnOneConnection(t *testing.T) {
	store := openTestStore(t)
	cfg := Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t))}
	srv := NewServer(cfg, testAccounts(t, store, "engine:secret"), newTestMetrics(), zaptest.NewLogger(t))
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	conn, err := net.DialTimeout("tcp", cfg.ListenAddr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	for i, want := range []uint32{smpp.StatusOK, smpp.StatusAlyBnd} {
		if _, err := conn.Write(smpp.EncodePDU(&smpp.PDU{CommandID: smpp.CmdBindTransceiver, SequenceNumber: uint32(i + 1),
			Body: smpp.EncodeBind(smpp.BindTransceiver, "engine", "secret", "", 0x34)})); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 256)
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if pdu, err := smpp.DecodePDU(buf[:n]); err != nil || pdu.CommandStatus != want {
			t.Fatalf("bind %d: %+v %v, want status %#x", i+1, pdu, err, want)
		}
	}
	if n := srv.ConnectionCount(); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
	_ = conn.Close()
	waitUntil(t, "the client gone", func() bool { _, gone := srv.DisconnectedAt("engine"); return gone && srv.ConnectionCount() == 0 })
}

// A stored MO waits for its client during the reconnect grace; then another
// client gets it.
func TestStoredMOWaitsForTheGrace(t *testing.T) {
	logger := zaptest.NewLogger(t)
	store := openTestStore(t)
	cfg := Config{ListenAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)), ReconnectGraceSec: 60, RetryDrainLimit: 10}
	srv := NewServer(cfg, testAccounts(t, store, "other:secret"), newTestMetrics(), logger)
	r := NewRouter(store, newTestMetrics(), cfg, logger)
	srv.SetRouter(r)
	r.SetServer(srv)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	var got atomic.Int32
	port := srv.listener.Addr().(*net.TCPAddr).Port
	c := smpp.NewClient(smpp.Config{Host: "127.0.0.1", Port: port, SystemID: "other", Password: "secret"},
		func(*smpp.Deliver) error { got.Add(1); return nil }, logger)
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := store.EnqueueRetry("mo", &PendingDeliver{TargetConnID: "gone", PDUBody: BuildDeliverSMBody("1", "2", 0, []byte("x")), EnqueuedAt: time.Now()}, false); err != nil {
		t.Fatal(err)
	}
	away := func(since time.Duration) {
		srv.connMu.Lock()
		defer srv.connMu.Unlock()
		srv.disconnects["gone"] = time.Now().Add(-since)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(r.StopDeliveries)
	t.Cleanup(cancel)
	away(0)
	go r.RunRetryLoop(ctx, 20*time.Millisecond, time.Hour)
	time.Sleep(200 * time.Millisecond)
	if got.Load() != 0 {
		t.Error("another client got the MO within the grace")
	}
	away(time.Hour)
	waitUntil(t, "the MO at another client", func() bool { return got.Load() == 1 })
}
