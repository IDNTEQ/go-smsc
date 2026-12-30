package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/idnteq/go-smsc/gateway"
	"github.com/idnteq/go-smsc/mocksmsc"
	"github.com/idnteq/go-smsc/smpp"
)

// testConfig is a configuration from the environment with free ports and a
// new data directory. Each run registers its metrics in its own registry.
func testConfig(t *testing.T) gateway.Config {
	t.Helper()
	old := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	t.Cleanup(func() { prometheus.DefaultRegisterer = old })
	t.Setenv("GW_DATA_DIR", t.TempDir())
	cfg, err := gateway.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddr, cfg.HTTPAddr, cfg.MetricsAddr = freeAddr(t), freeAddr(t), freeAddr(t)
	return cfg
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// startGateway runs the gateway until the test ends or stop is called.
func startGateway(t *testing.T, cfg gateway.Config, logger *zap.Logger) (done chan error, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	go func() { done <- run(ctx, cfg, logger) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("gateway did not stop within 15 s")
		}
	}
	t.Cleanup(stop)
	return done, stop
}

func writeBootstrap(t *testing.T, format string, a ...any) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bootstrap.json")
	if err := os.WriteFile(p, fmt.Appendf(nil, format, a...), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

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

	cfg := testConfig(t)
	cfg.BootstrapFile = writeBootstrap(t, `{"pools":[{"name":"sim","host":"127.0.0.1","port":%d,"system_id":"gw","password":"pw","connections":1,"max_tps":0}],
		"mt_routes":[{"prefix":"*","pools":[{"name":"sim"}]}]}`, ln.Addr().(*net.TCPAddr).Port)
	done, _ := startGateway(t, cfg, zap.NewNop())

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
}

// admin is a signed-in admin API client.
type admin struct {
	t           *testing.T
	base, token string
}

func (a *admin) do(method, path, body string, out any) {
	a.t.Helper()
	req, err := http.NewRequest(method, a.base+path, strings.NewReader(body))
	if err != nil {
		a.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		a.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			a.t.Fatal(err)
		}
	}
}

// addAdmin puts an admin user in a store before the gateway opens it.
func addAdmin(t *testing.T, store *gateway.MessageStore) {
	t.Helper()
	if err := gateway.NewAdminUserStore(store, []byte("unused")).Create("ada", "a-long-password", gateway.RoleAdmin); err != nil {
		t.Fatal(err)
	}
}

func signIn(t *testing.T, cfg gateway.Config) *admin {
	t.Helper()
	a := &admin{t: t, base: "http://" + cfg.HTTPAddr + "/admin/api/"}
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.Dial("tcp", cfg.HTTPAddr)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no HTTP server")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var login struct{ Token string }
	a.do("POST", "login", `{"username":"ada","password":"a-long-password"}`, &login)
	a.token = login.Token
	return a
}

// submitAndWait sends one message as the client "esme" and returns its receipt.
func submitAndWait(t *testing.T, cfg gateway.Config) string {
	t.Helper()
	host, port, _ := net.SplitHostPort(cfg.ListenAddr)
	p, _ := strconv.Atoi(port)
	receipts := make(chan string, 1)
	c := smpp.NewClient(smpp.Config{Host: host, Port: p, SystemID: "esme", Password: "secret", SourceAddr: "1234"},
		func(d *smpp.Deliver) error { receipts <- string(d.Payload); return nil }, zap.NewNop())
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	resp, err := c.Submit(&smpp.SubmitRequest{MSISDN: "491700000001", DestTON: 1, DestNPI: 1, Payload: []byte("hi"), RegisterDLR: true})
	if err != nil || resp.Error != nil {
		t.Fatalf("submit: %v %+v", err, resp)
	}
	select {
	case r := <-receipts:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("no receipt")
		return ""
	}
}

func startMock(t *testing.T) int {
	t.Helper()
	_, port, _ := net.SplitHostPort(freeAddr(t))
	p, _ := strconv.Atoi(port)
	startMockOn(t, p)
	return p
}

func startMockOn(t *testing.T, p int) {
	t.Helper()
	m := mocksmsc.NewServer(mocksmsc.Config{Host: "127.0.0.1", Port: p, DLRDelayMs: 10, DLRSuccessRate: 1}, zap.NewNop())
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Stop)
}

// A stored pool (made in the admin UI, not in a bootstrap file) whose SMSC is
// down when the gateway starts is shown as down and connects once the SMSC is
// up, without another restart.
func TestStoredPoolConnectsAfterTheStart(t *testing.T) {
	cfg := testConfig(t)
	store, err := gateway.NewMessageStore(cfg.DataDir, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	addAdmin(t, store)
	_, port, _ := net.SplitHostPort(freeAddr(t))
	p, _ := strconv.Atoi(port)
	if err := store.SetJSON("pool:smsc", json.RawMessage(fmt.Sprintf(`{"name":"smsc","host":"127.0.0.1","port":%d,"system_id":"gw","connections":1}`, p))); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	startGateway(t, cfg, zap.NewNop())
	a := signIn(t, cfg)
	var pools []gateway.PoolListEntry
	a.do("GET", "pools", "", &pools)
	if len(pools) != 1 || pools[0].Name != "smsc" || pools[0].Healthy || pools[0].Port != p {
		t.Fatalf("pools while the SMSC is down: %+v", pools)
	}
	startMockOn(t, p)
	deadline := time.Now().Add(20 * time.Second)
	for !pools[0].Healthy {
		if time.Now().After(deadline) {
			t.Fatal("the pool did not connect after the SMSC came up")
		}
		time.Sleep(100 * time.Millisecond)
		a.do("GET", "pools", "", &pools)
	}
}

// Without pools the gateway starts, connects to nothing and says so (log and
// admin API). An admin adds a pool and a route, and messages flow; after a
// restart both are still there.
func TestStartWithoutPools(t *testing.T) {
	// Where the gateway connected to by default before pools were required.
	dialled := make(chan struct{}, 1)
	if ln, err := net.Listen("tcp", "127.0.0.1:2775"); err == nil {
		defer func() { _ = ln.Close() }()
		go func() {
			if c, err := ln.Accept(); err == nil {
				_ = c.Close()
				dialled <- struct{}{}
			}
		}()
	}
	cfg := testConfig(t)
	cfg.BootstrapClients = []string{"esme:secret"}
	store, err := gateway.NewMessageStore(cfg.DataDir, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	addAdmin(t, store)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	core, logs := observer.New(zapcore.InfoLevel)
	_, stop := startGateway(t, cfg, zap.New(core))
	a := signIn(t, cfg)
	if logs.FilterMessageSnippet("cannot send messages on yet").Len() != 1 {
		t.Error("no warning that pools and routes are missing")
	}
	var stats struct {
		Setup     []string
		PoolNames []string `json:"pool_names"`
	}
	a.do("GET", "stats", "", &stats)
	if !slices.Equal(stats.Setup, []string{"no_pools", "no_mt_routes"}) || stats.PoolNames == nil || len(stats.PoolNames) != 0 {
		t.Fatalf("stats %+v", stats)
	}
	select {
	case <-dialled:
		t.Fatal("the gateway connected to an SMSC nobody configured")
	default:
	}

	a.do("POST", "pools", fmt.Sprintf(`{"name":"smsc","host":"127.0.0.1","port":%d,"system_id":"gw","password":"pw","connections":1,"max_tps":0,"interface_version":"5.0"}`, startMock(t)), nil)
	a.do("POST", "routes/mt", `{"prefix":"*","strategy":"failover","pools":[{"name":"smsc"}]}`, nil)
	a.do("GET", "stats", "", &stats)
	if len(stats.Setup) != 0 || !slices.Equal(stats.PoolNames, []string{"smsc"}) {
		t.Fatalf("stats after the setup %+v", stats)
	}
	if r := submitAndWait(t, cfg); !strings.Contains(r, "stat:DELIVRD") {
		t.Fatalf("receipt %q", r)
	}
	stop()

	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	core, logs = observer.New(zapcore.InfoLevel)
	startGateway(t, cfg, zap.New(core))
	signIn(t, cfg)
	if logs.FilterMessageSnippet("cannot send messages on yet").Len() != 0 {
		t.Error("the stored pool and route are gone")
	}
	if r := submitAndWait(t, cfg); !strings.Contains(r, "stat:DELIVRD") {
		t.Fatalf("receipt after the restart %q", r)
	}
}

// A store of an earlier version, whose pool "default" and catch-all route came
// from GW_SMSC_*, with a message still queued: the gateway uses the pool and
// sends the message, without any of these variables.
func TestStoreOfAnEarlierVersion(t *testing.T) {
	cfg := testConfig(t)
	cfg.BootstrapClients = []string{"esme:secret"}
	port := startMock(t)
	store, err := gateway.NewMessageStore(cfg.DataDir, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	key, err := cfg.SecretKey()
	if err != nil {
		t.Fatal(err)
	}
	box, err := gateway.NewSecretBox(key)
	if err != nil {
		t.Fatal(err)
	}
	// The records as 0.5 and the main branch wrote them.
	put := func(key, record string) {
		t.Helper()
		if err := store.SetJSON(key, json.RawMessage(record)); err != nil {
			t.Fatal(err)
		}
	}
	sealed, _ := json.Marshal(box.Seal("pw", "pool:default"))
	put("pool:default", fmt.Sprintf(`{"name":"default","host":"127.0.0.1","port":%d,"system_id":"smppclient","password":"","source_addr":"",
		"connections":5,"window_size":100,"tls_enabled":false,"tls_insecure_skip_verify":false,"bind_mode":"transceiver","interface_version":"3.4","password_sealed":%s}`, port, sealed))
	if err := gateway.NewRouteConfigStore(store, box).SaveMTRoute(&gateway.MTRoute{Prefix: "*", Strategy: "failover", Pools: []gateway.RoutePool{{Name: "default"}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.LogMessage(&gateway.MessageLogEntry{GwMsgID: "GW-old", ConnID: "esme", DestAddr: "491700000009", Status: "accepted"}); err != nil {
		t.Fatal(err)
	}
	if err := store.EnqueueSubmitRetry(&gateway.PendingSubmit{GwMsgID: "GW-old", ConnID: "esme", MSISDN: "491700000009", SourceAddr: "1234",
		RawBody: gateway.BuildSubmitSMBody("1234", "491700000009", []byte("queued")), RetryCount: 1, EnqueuedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	addAdmin(t, store)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	startGateway(t, cfg, zap.NewNop())
	a := signIn(t, cfg)
	if r := submitAndWait(t, cfg); !strings.Contains(r, "stat:DELIVRD") {
		t.Fatalf("receipt %q", r)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var log []struct{ Status, Pool string }
		a.do("GET", "messages?to=491700000009", "", &log)
		if len(log) == 1 && (log[0].Status == "forwarded" || log[0].Status == "delivered") && log[0].Pool == "default" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the queued message was not sent: %+v", log)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// An HTTP address that is taken stops the start: without the admin API nobody
// could configure the gateway.
func TestHTTPAddressTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	cfg := testConfig(t)
	cfg.HTTPAddr = ln.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := run(ctx, cfg, zap.NewNop()); err == nil || !strings.Contains(err.Error(), "GW_HTTP_ADDR") {
		t.Fatalf("run: %v", err)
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
