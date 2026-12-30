package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/mocksmsc"
	"github.com/idnteq/go-smsc/smpp"
)

func TestLoadConfig_ReportsEveryBadValue(t *testing.T) {
	t.Setenv("LOADGEN_WINDOW", "many")
	t.Setenv("LOADGEN_BINDS", "0")
	t.Setenv("LOADGEN_REGISTER_DLR", "maybe")
	_, err := loadConfig()
	for _, v := range []string{"LOADGEN_TARGET_HOST", "LOADGEN_WINDOW", "LOADGEN_BINDS", "LOADGEN_REGISTER_DLR"} {
		if err == nil || !strings.Contains(err.Error(), v) {
			t.Errorf("%s not in %v", v, err)
		}
	}
}

// A receipt can come before the response to its submit.
func TestCorrelate_EitherOrder(t *testing.T) {
	lg := &loadGenerator{}
	t0 := time.Now()
	lg.correlate("a", t0, true)
	lg.correlate("a", t0.Add(time.Second), false)
	lg.correlate("b", t0.Add(time.Second), false)
	if n := lg.dlrUnknown.Load(); n != 1 {
		t.Fatalf("unknown = %d before the submit is seen, want 1", n)
	}
	lg.correlate("b", t0, true)
	if lg.dlrReceived.Load() != 2 || lg.dlrUnknown.Load() != 0 {
		t.Fatalf("received %d, unknown %d", lg.dlrReceived.Load(), lg.dlrUnknown.Load())
	}
	lg.correlate("a", t0.Add(2*time.Second), false)
	lg.correlate("a", t0.Add(3*time.Second), false)
	if lg.dlrReceived.Load() != 2 || lg.dlrUnknown.Load() != 0 || lg.dlrRepeated.Load() != 2 {
		t.Fatalf("a repeated receipt counts as received %d, unknown %d, repeated %d", lg.dlrReceived.Load(), lg.dlrUnknown.Load(), lg.dlrRepeated.Load())
	}
	for _, d := range lg.dlrLat.Snapshot() {
		if d != time.Second {
			t.Errorf("latency %v, want 1s", d)
		}
	}
}

// Some SMSCs name the message only in receipted_message_id.
func TestHandleDeliver_IDInTLV(t *testing.T) {
	lg := &loadGenerator{}
	t0 := time.Now()
	lg.startedAt, lg.respTime = t0, time.Second
	lg.success.Store(1)
	lg.correlate("77", t0, true)
	tlvs := smpp.TLVSet{}
	tlvs.SetString(smpp.TagReceiptedMessageID, "77")
	if err := lg.handleDeliver(&smpp.Deliver{ESMClass: 0x04, TLVs: tlvs}); err != nil {
		t.Fatal(err)
	}
	if lg.dlrReceived.Load() != 1 || lg.dlrUnknown.Load() != 0 {
		t.Fatalf("received %d, unknown %d", lg.dlrReceived.Load(), lg.dlrUnknown.Load())
	}
	// however long the wait for receipts takes
	lg.startedAt = t0.Add(-time.Minute)
	if r := lg.buildSummary(); r.SubmitTPS != 1 {
		t.Fatalf("submit_tps %v, want 1", r.SubmitTPS)
	}
}

func TestRun_AgainstMockSMSC(t *testing.T) {
	srv := mocksmsc.NewServer(mocksmsc.Config{Host: "127.0.0.1", RespDelayMs: 5, DLRSuccessRate: 1}, zap.NewNop())
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	dir := t.TempDir()
	lg := &loadGenerator{logger: zap.NewNop(), cfg: loadgenConfig{
		TargetHost: "127.0.0.1", TargetPort: srv.Port(), SystemID: "t", Password: "t", SourceAddr: "T", DestPrefix: "999", DestCount: 10,
		Binds: 2, Window: 5, Messages: 100, PayloadSize: 32, RegisterDLR: true, SettleTimeout: 10 * time.Second, ArtifactsDir: dir,
		DeliverWorkers: 2, DeliverQueue: 100,
	}}
	if err := lg.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "summary-*.json"))
	if len(files) != 1 {
		t.Fatalf("summaries: %v", files)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var r resultSummary
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	if r.SubmitSuccess != 100 || r.SubmitFailures != 0 || r.DLRReceived != 100 || r.DLRUnknown != 0 || r.MaxInFlight > 10 {
		t.Fatalf("summary %+v", r)
	}
	numbers := map[string]bool{}
	for _, m := range srv.Store().List() {
		numbers[m.DestAddr] = true
	}
	if len(numbers) != 10 {
		t.Fatalf("%d numbers used, want 10", len(numbers))
	}
}

func TestPacer(t *testing.T) {
	t0 := time.Now()
	p := pacer{next: t0, interval: time.Millisecond}
	if d := p.wait(t0); d != time.Millisecond {
		t.Fatalf("first submit after %v", d)
	}
	// a timer that is 5 ms late is caught up
	if d := p.wait(t0.Add(7 * time.Millisecond)); d > 0 {
		t.Fatalf("late timer: wait %v", d)
	}
	// a full window that took 500 ms is not
	if d := p.wait(t0.Add(507 * time.Millisecond)); d != time.Millisecond {
		t.Fatalf("after a stall: wait %v, want 1ms", d)
	}
}

func TestWaitForDLRs_StopsOnCancel(t *testing.T) {
	lg := &loadGenerator{cfg: loadgenConfig{SettleTimeout: time.Minute}}
	lg.success.Store(1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	lg.waitForDLRs(ctx)
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("waited %v after the cancel", d)
	}
}

// A run that is stopped fails, but leaves the summary of what it did.
func TestRun_StoppedWritesSummary(t *testing.T) {
	srv := mocksmsc.NewServer(mocksmsc.Config{Host: "127.0.0.1", RespDelayMs: 5, DLRSuccessRate: 1}, zap.NewNop())
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	dir := t.TempDir()
	lg := &loadGenerator{logger: zap.NewNop(), cfg: loadgenConfig{
		TargetHost: "127.0.0.1", TargetPort: srv.Port(), SystemID: "t", Password: "t", SourceAddr: "T", DestPrefix: "999",
		Binds: 1, Window: 5, RateTPS: 100, Messages: 100000, PayloadSize: 32, RegisterDLR: true, SettleTimeout: time.Minute, ArtifactsDir: dir,
		DeliverWorkers: 1, DeliverQueue: 100,
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := lg.run(ctx); err == nil {
		t.Fatal("no error")
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "summary-*.json")); len(files) != 1 || lg.success.Load() == 0 {
		t.Fatalf("summaries %v, %d submits", files, lg.success.Load())
	}
}
