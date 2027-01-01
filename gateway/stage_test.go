package gateway

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/internal/pgtest"
	"github.com/idnteq/go-smsc/smpp"
)

func TestStageAttemptOutcome(t *testing.T) {
	refused := func(status uint32, tlvs smpp.TLVSet) *smpp.SubmitResponse {
		return &smpp.SubmitResponse{Error: &smpp.StatusError{Status: status, TLVs: tlvs}}
	}
	nec := func(code byte) smpp.TLVSet { return smpp.TLVSet{smpp.TagNetworkErrorCode: {networkTypeGSM, 0, code}} }
	for _, tc := range []struct {
		name          string
		resp          *smpp.SubmitResponse
		err           error
		afterDelivery bool
		want          string
		backpressure  bool
	}{
		{"accepted", &smpp.SubmitResponse{MessageID: "1"}, nil, false, stageForwarded, false},
		{"delivered", &smpp.SubmitResponse{MessageID: "1"}, nil, true, stageDelivered, false},
		{"not sent", nil, errors.New("no connection"), false, stageFailed, false},
		{"timeout", nil, smpp.ErrResponseTimeout, true, stageFailed, false},
		{"throttled", refused(smpp.StatusThrottled, nil), nil, true, "", true},
		{"queue full", refused(smpp.StatusMsgQFull, nil), nil, false, "", true},
		{"unknown subscriber", refused(smpp.StatusSysErr, nec(1)), nil, true, stageUnknownSubscriber, false},
		{"unidentified subscriber", refused(smpp.StatusSysErr, nec(5)), nil, true, stageAbsentSubscriber, false},
		{"absent subscriber SM", refused(smpp.StatusSysErr, nec(6)), nil, true, stageAbsentSubscriber, false},
		{"absent subscriber", refused(smpp.StatusSysErr, nec(27)), nil, true, stageAbsentSubscriber, false},
		{"other MAP error", refused(smpp.StatusSysErr, nec(32)), nil, true, stageFailed, false},
		{"not a GSM code", refused(smpp.StatusSysErr, smpp.TLVSet{smpp.TagNetworkErrorCode: {8, 0, 1}}), nil, true, stageFailed, false},
		{"connection lost", &smpp.SubmitResponse{Error: &smpp.StatusError{Status: smpp.StatusThrottled, ConnectionLost: true}}, nil, true, stageFailed, false},
	} {
		got, bp := attemptOutcome(tc.resp, tc.err, tc.afterDelivery)
		if got != tc.want || bp != tc.backpressure {
			t.Errorf("%s: %q %v, want %q %v", tc.name, got, bp, tc.want, tc.backpressure)
		}
	}
}

func TestStageMetricsExposition(t *testing.T) {
	s := newStageMetrics("smsc-1")
	reg := prometheus.NewRegistry()
	s.register(reg)
	s.setFill(func() stageFill {
		return stageFill{inflight: 7, capacity: 5000, rateLimit: 200, queues: [queueCount]int{3, 2, 1}}
	})
	s.attempt(&smpp.SubmitResponse{Error: &smpp.StatusError{Status: smpp.StatusThrottled}}, nil, true, PathMAP)
	s.count(stageThrottled)
	s.attempt(&smpp.SubmitResponse{}, nil, true, PathSMSF)

	want := `
# HELP pipeline_stage_backpressure_received_total Submits the next SMSC refused with ESME_RTHROTTLED or ESME_RMSGQFUL; they are sent again
# TYPE pipeline_stage_backpressure_received_total counter
pipeline_stage_backpressure_received_total{instance="smsc-1",stage="go_smsc"} 1
# HELP pipeline_stage_capacity SMPP window size times connections, summed over the southbound pools
# TYPE pipeline_stage_capacity gauge
pipeline_stage_capacity{instance="smsc-1",stage="go_smsc"} 5000
# HELP pipeline_stage_inflight Submits sent to the next SMSC and not answered yet (SMPP window in use, all pools)
# TYPE pipeline_stage_inflight gauge
pipeline_stage_inflight{instance="smsc-1",stage="go_smsc"} 7
` + messagesWant() + `# HELP pipeline_stage_queue_depth Messages waiting: ready (for a forward worker), retry (for the next attempt), coverage (for the handset to come back)
# TYPE pipeline_stage_queue_depth gauge
pipeline_stage_queue_depth{instance="smsc-1",queue="coverage",stage="go_smsc"} 1
pipeline_stage_queue_depth{instance="smsc-1",queue="ready",stage="go_smsc"} 3
pipeline_stage_queue_depth{instance="smsc-1",queue="retry",stage="go_smsc"} 2
# HELP pipeline_stage_rate_limit_per_second Sum of the submit rate limits of the bound clients; 0 if none is bound or one has no limit
# TYPE pipeline_stage_rate_limit_per_second gauge
pipeline_stage_rate_limit_per_second{instance="smsc-1",stage="go_smsc"} 200
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

func TestStageInstanceName(t *testing.T) {
	if got := (Config{Instance: "ota1-smsc", ListenAddr: "127.0.0.1:2775"}).InstanceName(); got != "ota1-smsc" {
		t.Errorf("configured: %q", got)
	}
	if got := (Config{ListenAddr: "127.0.10.20:2775"}).InstanceName(); got != "127.0.10.20:2775" {
		t.Errorf("listen address: %q", got)
	}
	if got := (Config{ListenAddr: ":2776"}).InstanceName(); strings.HasPrefix(got, ":") || !strings.HasSuffix(got, ":2776") {
		t.Errorf("no host: %q", got)
	}
}

// The store counts its queues by what the messages wait for, also after a restart.
func TestStageSubmitQueuesSurviveARestart(t *testing.T) {
	url := pgtest.URL(t)
	s := openStore(t, url, zaptest.NewLogger(t))
	now := time.Now()
	for _, p := range []*PendingSubmit{
		{GwMsgID: gwID("ready"), EnqueuedAt: now},
		{GwMsgID: gwID("retry"), RetryCount: 1, Attempted: true, EnqueuedAt: now},
		{GwMsgID: gwID("throttled"), MSISDN: "1", EnqueuedAt: now, NextAttempt: now.Add(time.Hour), Deadline: now.Add(2 * time.Hour)},
		{GwMsgID: gwID("absent"), MSISDN: "2", EnqueuedAt: now, NextAttempt: now.Add(time.Hour), Deadline: now.Add(2 * time.Hour), AwaitHandset: true},
	} {
		storeWaiting(t, s, p)
	}
	want := [queueCount]int{2, 1, 1}
	if got := s.SubmitQueues(); got != want {
		t.Fatalf("queues %v, want %v", got, want)
	}
	_ = s.Close()
	s = openStore(t, url, s.logger)
	if got := s.SubmitQueues(); got != want {
		t.Fatalf("after a restart %v, want %v", got, want)
	}
	// "ready" and "retry" are due now
	if due, err := s.DrainSubmitRetries(0); err != nil || len(due) != 2 {
		t.Fatalf("drained %d %v", len(due), err)
	}
	if got := s.SubmitQueues(); got != [queueCount]int{1, 0, 1} || s.PendingSubmitRetryCount() != 2 {
		t.Fatalf("after the drain %v", got)
	}
}

// Outcomes and queues of a pool that answers after the delivery: an absent
// handset waits in the coverage queue until its alert, then is delivered; an
// unknown number ends at once.
func TestStageDeliveryOutcomes(t *testing.T) {
	const unknown = "99910000102"
	sc := startDeliveringSMSC(t)
	sc.plans[testDest] = []answer{absentAlertSet, delivered}
	sc.plans[unknown] = []answer{{status: smpp.StatusInvDstAdr, tlvs: smpp.TLVSet{
		smpp.TagDeliveryFailureReason: {1},
		smpp.TagNetworkErrorCode:      {3, 0, 1},
	}}}
	g := deliveryGateway(t, sc, SouthboundPoolConfig{RetryScheduleSec: []int{1}, RequestAlert: true})
	stage := g.router.metrics.Stage
	outcome := func(o string) float64 { return outcomeTotal(stage, o) }

	if f := g.router.stageFill(); f.capacity != defaultDeliveryWindow {
		t.Errorf("capacity %d, want %d", f.capacity, defaultDeliveryWindow)
	}
	g.submit(t, testDest)
	waitUntil(t, "message waits for the handset", func() bool { return g.router.stageFill().queues[queueCoverage] == 1 })
	if outcome(stageAbsentSubscriber) != 1 {
		t.Errorf("absent_subscriber %v", outcome(stageAbsentSubscriber))
	}
	sc.alert(testDest, 0)
	g.collect(1, alertSpread+5*time.Second)
	if outcome(stageDelivered) != 1 || g.router.stageFill().queues != [queueCount]int{} {
		t.Errorf("delivered %v, queues %v", outcome(stageDelivered), g.router.stageFill().queues)
	}

	g.submit(t, unknown)
	g.collect(1, 5*time.Second)
	if outcome(stageUnknownSubscriber) != 1 || outcome(stageFailed) != 0 || outcome(stageForwarded) != 0 {
		t.Errorf("unknown_subscriber %v failed %v forwarded %v", outcome(stageUnknownSubscriber),
			outcome(stageFailed), outcome(stageForwarded))
	}
	if f := g.router.stageFill(); f.inflight != 0 {
		t.Errorf("inflight %d after the deliveries", f.inflight)
	}
}

// A message refused with back-pressure has no outcome yet; when it is not sent
// again after all (no retries left, or past its deadline) it counts as failed.
func TestStageBackpressureGiveUpCountsFailed(t *testing.T) {
	r, _ := newTestRouter(t)
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zaptest.NewLogger(t)))
	failed := func() float64 { return outcomeTotal(r.metrics.Stage, stageFailed) }

	msg := func(id string, retries int) *PendingSubmit {
		p := &PendingSubmit{GwMsgID: gwID(id), ConnID: "conn", MSISDN: "491700000001", SourceAddr: "1234", RawBody: []byte{0}, RetryCount: retries}
		storeNew(t, r.store, p)
		return p
	}
	old := msg("gw-1", r.maxSubmitRetries)
	old.ThrottledSince = time.Now().Add(-throttledMaxAge)
	r.waitThrottled(old, "throttled")
	if got := failed(); got != 1 {
		t.Fatalf("throttled for too long after back-pressure: failed = %v, want 1", got)
	}
	// an attempt that counted its own outcome is not counted again
	r.retryOrFail(msg("gw-2", r.maxSubmitRetries), "refused")
	if got := failed(); got != 1 {
		t.Fatalf("retries exhausted after a counted attempt: failed = %v, want 1", got)
	}
	// queued again while retries are left: no outcome
	r.waitThrottled(msg("gw-3", r.maxSubmitRetries), "throttled")
	if got := failed(); got != 1 {
		t.Fatalf("queued for a retry: failed = %v, want 1", got)
	}

	past := &PendingSubmit{GwMsgID: gwID("gw-4"), ConnID: "conn", MSISDN: "491700000001", Deadline: time.Now().Add(-time.Second)}
	storeNew(t, r.store, past)
	r.holdSubmit(past, time.Second, "throttled", true)
	if got := failed(); got != 2 {
		t.Fatalf("held past its deadline after back-pressure: failed = %v, want 2", got)
	}
	past2 := &PendingSubmit{GwMsgID: gwID("gw-5"), ConnID: "conn", MSISDN: "491700000001", Deadline: time.Now().Add(-time.Second)}
	r.holdSubmit(past2, time.Second, "absent", false)
	if got := failed(); got != 2 {
		t.Fatalf("held past its deadline after a counted attempt: failed = %v, want 2", got)
	}
}

// outcomeTotal is an outcome summed over the delivery paths.
func outcomeTotal(s *StageMetrics, outcome string) float64 {
	var n float64
	for _, p := range stagePaths {
		n += testutil.ToFloat64(s.messages.WithLabelValues(outcome, p))
	}
	return n
}

// messagesWant is the exposition of pipeline_stage_messages_total in
// TestStageMetricsExposition: every outcome on every path from the start,
// throttled before a path was chosen and one delivery through an SMSF.
func messagesWant() string {
	var b strings.Builder
	b.WriteString("# HELP pipeline_stage_messages_total Message attempts by how they left the stage (forwarded, delivered, throttled, unknown_subscriber, absent_subscriber, rejected, failed) and the delivery path they took (smpp, map, diameter, smsf, ipsmgw, smsrouter, 5g, device, none)\n")
	b.WriteString("# TYPE pipeline_stage_messages_total counter\n")
	outcomes := slices.Sorted(slices.Values(stageOutcomes))
	paths := slices.Sorted(slices.Values(stagePaths))
	for _, o := range outcomes {
		for _, p := range paths {
			v := 0
			if (o == stageThrottled && p == PathNone) || (o == stageDelivered && p == PathSMSF) {
				v = 1
			}
			fmt.Fprintf(&b, "pipeline_stage_messages_total{instance=\"smsc-1\",outcome=%q,path=%q,stage=\"go_smsc\"} %d\n", o, p, v)
		}
	}
	return b.String()
}
