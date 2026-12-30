package gateway

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/mocksmsc"
	"github.com/idnteq/go-smsc/smpp"
)

// newTestHandler returns a no-op DeliverHandler suitable for tests.
func newTestHandler() smpp.DeliverHandler {
	return func(d *smpp.Deliver) error {
		return nil
	}
}

// startTestSMSC starts a mock SMSC on a random port and returns the port and a
// cleanup function. The mock SMSC speaks enough SMPP to handle bind, submit_sm,
// enquire_link, and unbind.
func startTestSMSC(t *testing.T) (int, func()) {
	t.Helper()

	// Find a free port by briefly binding to :0.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	logger := zaptest.NewLogger(t)
	srv := mocksmsc.NewServer(mocksmsc.Config{
		Port:           port,
		DLRDelayMs:     60000, // effectively disable DLRs during tests
		DLRSuccessRate: 1.0,
	}, logger)

	if err := srv.Start(); err != nil {
		t.Fatalf("start mock SMSC on port %d: %v", port, err)
	}

	// Give the listener a moment to be ready.
	time.Sleep(50 * time.Millisecond)

	return port, func() { srv.Stop() }
}

func TestNewPoolManager(t *testing.T) {
	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)
	if pm == nil {
		t.Fatal("NewPoolManager returned nil")
	}
	if len(pm.submitters) != 0 {
		t.Errorf("expected 0 pools, got %d", len(pm.submitters))
	}
}

func TestGetSubmitter_NonExistent(t *testing.T) {
	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)

	p, ok := pm.GetSubmitter("does-not-exist")
	if ok {
		t.Error("expected ok=false for non-existent pool")
	}
	if p != nil {
		t.Error("expected nil pool for non-existent name")
	}
}

func TestRemove_NonExistent(t *testing.T) {
	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)

	err := pm.Remove("does-not-exist")
	if err == nil {
		t.Error("expected error when removing non-existent pool")
	}
}

func TestHealth_NonExistent(t *testing.T) {
	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)

	h := pm.Health("does-not-exist")
	if h.Healthy {
		t.Error("expected unhealthy for non-existent pool")
	}
	if h.Name != "does-not-exist" {
		t.Errorf("expected name 'does-not-exist', got %q", h.Name)
	}
	if h.ActiveConnections != 0 {
		t.Errorf("expected 0 active connections, got %d", h.ActiveConnections)
	}
}

func TestAllHealth_Empty(t *testing.T) {
	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)

	result := pm.AllHealth()
	if len(result) != 0 {
		t.Errorf("expected empty AllHealth, got %d entries", len(result))
	}
}

func TestNames_Empty(t *testing.T) {
	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)

	names := pm.Names()
	if len(names) != 0 {
		t.Errorf("expected empty Names, got %v", names)
	}
}

func TestClose_Empty(t *testing.T) {
	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)

	// Should not panic.
	pm.Close()

	if len(pm.submitters) != 0 {
		t.Errorf("expected 0 pools after Close, got %d", len(pm.submitters))
	}
}

func TestAdd_AndGetSubmitter(t *testing.T) {
	port, cleanup := startTestSMSC(t)
	defer cleanup()

	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)
	defer pm.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := &SouthboundPoolConfig{
		Name:        "test-pool",
		Host:        "127.0.0.1",
		Port:        port,
		SystemID:    "testclient",
		Password:    "password",
		SourceAddr:  "test",
		Connections: 1,
		WindowSize:  10,
	}

	if err := pm.Add(ctx, cfg); err != nil {
		t.Fatalf("Add: %v", err)
	}

	// Verify Get returns the pool.
	p, ok := pm.GetSubmitter("test-pool")
	if !ok {
		t.Fatal("expected Get to find 'test-pool'")
	}
	if p == nil {
		t.Fatal("expected non-nil pool from Get")
	}
}

func TestAdd_Duplicate(t *testing.T) {
	port, cleanup := startTestSMSC(t)
	defer cleanup()

	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)
	defer pm.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := &SouthboundPoolConfig{
		Name:        "dup-pool",
		Host:        "127.0.0.1",
		Port:        port,
		SystemID:    "testclient",
		Password:    "password",
		Connections: 1,
		WindowSize:  10,
	}

	if err := pm.Add(ctx, cfg); err != nil {
		t.Fatalf("first Add: %v", err)
	}

	// Second add with same name should fail.
	err := pm.Add(ctx, cfg)
	if err == nil {
		t.Fatal("expected error on duplicate Add")
	}
	if err.Error() != `pool "dup-pool" already exists` {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestAdd_ConnectionFailure(t *testing.T) {
	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)
	defer pm.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Point at a port with nothing listening — all connections should fail.
	cfg := &SouthboundPoolConfig{
		Name:        "bad-pool",
		Host:        "127.0.0.1",
		Port:        1, // almost certainly not listening
		SystemID:    "testclient",
		Password:    "password",
		Connections: 1,
		WindowSize:  10,
	}

	err := pm.Add(ctx, cfg)
	if err == nil {
		t.Fatal("expected error when connecting to non-existent SMSC")
	}

	// Pool should NOT have been added.
	_, ok := pm.GetSubmitter("bad-pool")
	if ok {
		t.Error("pool should not exist after failed Add")
	}
}

func TestHealth_Connected(t *testing.T) {
	port, cleanup := startTestSMSC(t)
	defer cleanup()

	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)
	defer pm.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := &SouthboundPoolConfig{
		Name:        "healthy-pool",
		Host:        "127.0.0.1",
		Port:        port,
		SystemID:    "testclient",
		Password:    "password",
		Connections: 1,
		WindowSize:  10,
	}

	if err := pm.Add(ctx, cfg); err != nil {
		t.Fatalf("Add: %v", err)
	}

	h := pm.Health("healthy-pool")
	if !h.Healthy {
		t.Error("expected pool to be healthy after successful Add")
	}
	if h.ActiveConnections < 1 {
		t.Errorf("expected at least 1 active connection, got %d", h.ActiveConnections)
	}
}

func TestAllHealth_WithPools(t *testing.T) {
	port, cleanup := startTestSMSC(t)
	defer cleanup()

	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)
	defer pm.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := &SouthboundPoolConfig{
		Name:        "pool-a",
		Host:        "127.0.0.1",
		Port:        port,
		SystemID:    "testclient",
		Password:    "password",
		Connections: 1,
		WindowSize:  10,
	}

	if err := pm.Add(ctx, cfg); err != nil {
		t.Fatalf("Add pool-a: %v", err)
	}

	allHealth := pm.AllHealth()
	if len(allHealth) != 1 {
		t.Fatalf("expected 1 health entry, got %d", len(allHealth))
	}
	if allHealth[0].Name != "pool-a" {
		t.Errorf("expected name 'pool-a', got %q", allHealth[0].Name)
	}
	if !allHealth[0].Healthy {
		t.Error("expected pool-a to be healthy")
	}
}

func TestNames_WithPools(t *testing.T) {
	port, cleanup := startTestSMSC(t)
	defer cleanup()

	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)
	defer pm.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, name := range []string{"alpha", "beta"} {
		cfg := &SouthboundPoolConfig{
			Name:        name,
			Host:        "127.0.0.1",
			Port:        port,
			SystemID:    "testclient",
			Password:    "password",
			Connections: 1,
			WindowSize:  10,
		}
		if err := pm.Add(ctx, cfg); err != nil {
			t.Fatalf("Add %s: %v", name, err)
		}
	}

	names := pm.Names()
	if len(names) != 2 {
		t.Fatalf("expected 2 names, got %d: %v", len(names), names)
	}

	nameSet := make(map[string]bool)
	for _, n := range names {
		nameSet[n] = true
	}
	if !nameSet["alpha"] || !nameSet["beta"] {
		t.Errorf("expected names {alpha, beta}, got %v", names)
	}
}

func TestRemove_Existing(t *testing.T) {
	port, cleanup := startTestSMSC(t)
	defer cleanup()

	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)
	defer pm.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := &SouthboundPoolConfig{
		Name:        "removable",
		Host:        "127.0.0.1",
		Port:        port,
		SystemID:    "testclient",
		Password:    "password",
		Connections: 1,
		WindowSize:  10,
	}

	if err := pm.Add(ctx, cfg); err != nil {
		t.Fatalf("Add: %v", err)
	}

	// Verify it exists.
	if _, ok := pm.GetSubmitter("removable"); !ok {
		t.Fatal("expected pool to exist before Remove")
	}

	// Remove it.
	if err := pm.Remove("removable"); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	// Verify it's gone.
	if _, ok := pm.GetSubmitter("removable"); ok {
		t.Error("expected pool to be gone after Remove")
	}

	// Health should report unhealthy for removed pool.
	h := pm.Health("removable")
	if h.Healthy {
		t.Error("expected unhealthy after Remove")
	}
}

func TestClose_WithPools(t *testing.T) {
	port, cleanup := startTestSMSC(t)
	defer cleanup()

	logger := zaptest.NewLogger(t)
	pm := NewPoolManager(newTestHandler(), logger)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := &SouthboundPoolConfig{
		Name:        "closeable",
		Host:        "127.0.0.1",
		Port:        port,
		SystemID:    "testclient",
		Password:    "password",
		Connections: 1,
		WindowSize:  10,
	}

	if err := pm.Add(ctx, cfg); err != nil {
		t.Fatalf("Add: %v", err)
	}

	// Close all pools.
	pm.Close()

	if len(pm.Names()) != 0 {
		t.Error("expected 0 pools after Close")
	}
}

// TestReplaceAndRemove_ClosePools: an edit closes the pool it replaces, a
// failed edit keeps the old pool, and a removal closes the pool. Pool.Close
// stops the reconnect loop (TestCloseStopsReconnects in smpp); a pool left
// open keeps reconnecting to the SMSC for good.
func TestReplaceAndRemove_ClosePools(t *testing.T) {
	port, stopSMSC := startTestSMSC(t)
	t.Cleanup(stopSMSC)
	pm := NewPoolManager(newTestHandler(), zaptest.NewLogger(t))
	t.Cleanup(pm.Close) // before the SMSC stops
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := func(port, window int) *SouthboundPoolConfig {
		return &SouthboundPoolConfig{Name: "p1", Host: "127.0.0.1", Port: port,
			SystemID: "testclient", Password: "password", Connections: 1, WindowSize: window}
	}
	current := func() Submitter {
		t.Helper()
		p, ok := pm.GetSubmitter("p1")
		if !ok {
			t.Fatal("pool p1 not found")
		}
		return p
	}
	if err := pm.Add(ctx, cfg(port, 10)); err != nil {
		t.Fatal(err)
	}
	for _, window := range []int{20, 30, 40} {
		old := current()
		if err := pm.Replace(ctx, cfg(port, window)); err != nil {
			t.Fatal(err)
		}
		if n := old.ActiveConnections(); n != 0 {
			t.Fatalf("the replaced pool is still open: %d connections", n)
		}
		if p := current(); p == old || p.ActiveConnections() != 1 {
			t.Fatalf("window %d: the new pool is not in place", window)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	old := current()
	if err := pm.Replace(ctx, cfg(dead, 50)); err == nil {
		t.Fatal("Replace with an unreachable SMSC succeeded")
	}
	if current() != old || old.ActiveConnections() != 1 {
		t.Fatal("a failed edit did not keep the old pool")
	}

	if err := pm.Remove("p1"); err != nil {
		t.Fatal(err)
	}
	if n := old.ActiveConnections(); n != 0 {
		t.Fatalf("the removed pool is still open: %d connections", n)
	}
	if err := pm.Replace(ctx, cfg(port, 60)); err == nil {
		t.Fatal("Replace of a removed pool succeeded")
	}
	if _, ok := pm.GetSubmitter("p1"); ok {
		t.Fatal("the removed pool came back")
	}
}

// silentSMSC accepts connections and never answers the bind.
func silentSMSC(t *testing.T) (port int, dialled <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ch := make(chan struct{}, 10)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
			ch <- struct{}{}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, ch
}

// While a pool waits for its SMSC to answer the bind, the other pools can be
// used, and the manager can be closed.
func TestAdd_DoesNotHoldUpOtherPools(t *testing.T) {
	pm := NewPoolManager(newTestHandler(), zaptest.NewLogger(t))
	t.Cleanup(pm.Close)
	port, dialled := silentSMSC(t)
	if err := pm.AddSubmitter("other", &countingSubmitter{}); err != nil {
		t.Fatal(err)
	}
	cfg := func() *SouthboundPoolConfig {
		return &SouthboundPoolConfig{Name: "silent", Host: "127.0.0.1", Port: port, SystemID: "a", Connections: 1}
	}
	added := make(chan error, 1)
	go func() { added <- pm.Add(context.Background(), cfg()) }()
	<-dialled
	used := make(chan struct{})
	go func() {
		defer close(used)
		if _, ok := pm.GetSubmitter("other"); !ok || !pm.Health("other").Healthy || len(pm.Names()) != 1 {
			t.Error("the other pool is not there")
		}
		if err := pm.Add(context.Background(), cfg()); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("a second pool of the name: %v", err)
		}
		pm.Close()
	}()
	select {
	case <-used:
	case <-time.After(5 * time.Second):
		t.Fatal("the manager is locked while a pool connects")
	}
	if err := <-added; err == nil {
		t.Error("the pool was added to a closed manager")
	}
}

// A pool added with AddRetrying whose SMSC is down is there, but down, and
// connects when the SMSC is up. Deleted or changed meanwhile, it does not come
// back.
func TestAddRetrying(t *testing.T) {
	pm := NewPoolManager(newTestHandler(), zaptest.NewLogger(t))
	pm.retry = 20 * time.Millisecond
	t.Cleanup(pm.Close)
	ctx := context.Background()
	down := freePort(t)
	add := func(name string, connected func()) {
		t.Helper()
		up, err := pm.AddRetrying(ctx, &SouthboundPoolConfig{Name: name, Host: "127.0.0.1", Port: down, SystemID: "a",
			Connections: 1, ResponseAfterDelivery: true}, connected)
		if err != nil || up {
			t.Fatalf("%s: up %v, %v", name, up, err)
		}
	}
	var saved atomic.Int32
	add("net", func() { saved.Add(1) })
	add("deleted", func() { t.Error("the deleted pool connected") })
	add("changed", func() { t.Error("the old settings of the changed pool connected") })

	if h := pm.Health("net"); h.Healthy || pm.GetConfig("net") == nil || pm.Policy("net") == nil {
		t.Errorf("waiting pool: %+v", h)
	}
	if list := pm.ListWithHealth(); len(list) != 3 || list[2].Name != "net" || list[2].Port != down || list[2].Healthy || len(pm.AllHealth()) != 3 {
		t.Errorf("list: %+v", list)
	}
	if err := pm.Add(ctx, &SouthboundPoolConfig{Name: "net", Host: "127.0.0.1", Port: down}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("a second pool of the name: %v", err)
	}
	if err := pm.Remove("deleted"); err != nil {
		t.Error(err)
	}
	up, stopSMSC := startTestSMSC(t)
	t.Cleanup(stopSMSC)
	if err := pm.Replace(ctx, &SouthboundPoolConfig{Name: "changed", Host: "127.0.0.1", Port: up, SystemID: "a", Connections: 1}); err != nil {
		t.Fatal(err)
	}
	if !pm.Health("changed").Healthy {
		t.Error("the changed pool is not connected")
	}

	srv := mocksmsc.NewServer(mocksmsc.Config{Port: down}, zaptest.NewLogger(t))
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	waitUntil(t, "the waiting pool connects", func() bool { return pm.Health("net").Healthy })
	time.Sleep(100 * time.Millisecond)
	if n := saved.Load(); n != 1 {
		t.Errorf("connected ran %d times", n)
	}
	if got := strings.Join(pm.Names(), " "); got != "changed net" || pm.GetConfig("changed").Port != up {
		t.Errorf("pools: %s", got)
	}
	if _, err := pm.AddRetrying(ctx, &SouthboundPoolConfig{Name: "bad"}, nil); err == nil {
		t.Error("a pool without a host was added")
	}

	// A submitter that is not a pool keeps its name, and a pool keeps its.
	own := &countingSubmitter{}
	if err := pm.AddSubmitter("own", own); err != nil {
		t.Fatal(err)
	}
	for _, port := range []int{up, freePort(t)} {
		if _, err := pm.AddRetrying(ctx, &SouthboundPoolConfig{Name: "own", Host: "127.0.0.1", Port: port, Connections: 1}, nil); err == nil {
			t.Error("a pool took the name of a submitter")
		}
	}
	if s, _ := pm.GetSubmitter("own"); s != own || pm.GetConfig("own") != nil {
		t.Error("the submitter is gone")
	}
	if err := pm.AddSubmitter("net", own); err == nil {
		t.Error("a submitter took the name of a pool")
	}
}

// enquire_link_sec goes from the admin API to the connections of the pool,
// into the store and into an export; without it the pool gets the default.
func TestPoolEnquireLink(t *testing.T) {
	ts := setupTestStack(t)
	h := bearer(tokenFor(t, ts, "ada", RoleAdmin))
	f := startFakeSMSC(t)
	pool := func(name, extra string) string {
		return fmt.Sprintf(`{"name":%q,"host":"127.0.0.1","port":%d,"system_id":"a","password":"b","max_tps":0%s}`, name, f.port(), extra)
	}
	for _, sec := range []int{-1, 4, 601} {
		rr := do(ts.mux, "POST", "/admin/api/pools", pool("bad", fmt.Sprintf(`,"enquire_link_sec":%d`, sec)), h)
		if rr.Code != 400 || !strings.Contains(rr.Body.String(), "enquire_link_sec must be 5 to 600") {
			t.Errorf("%d: %d %s", sec, rr.Code, rr.Body.String())
		}
	}
	for name, c := range map[string]struct {
		extra string
		want  int
	}{"plain": {"", 15}, "often": {`,"enquire_link_sec":5`, 5}} {
		if rr := do(ts.mux, "POST", "/admin/api/pools", pool(name, c.extra), h); rr.Code != 201 {
			t.Fatalf("%s: %d %s", name, rr.Code, rr.Body.String())
		}
		want := fmt.Sprintf(`"enquire_link_sec":%d`, c.want)
		if rr := do(ts.mux, "GET", "/admin/api/pools/"+name, "", h); !strings.Contains(rr.Body.String(), want) {
			t.Errorf("%s: %s, want %s", name, rr.Body.String(), want)
		}
		if raw := rawPoolRecord(t, ts.store, name); !strings.Contains(string(raw), want) {
			t.Errorf("%s stored as %s, want %s", name, raw, want)
		}
	}
	// Within 8 seconds only the pool with 5 has sent one.
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		f.mu.Lock()
		n := f.enquires
		f.mu.Unlock()
		if n > 0 {
			return
		}
	}
	t.Error("no enquire_link after 5 seconds")
}
