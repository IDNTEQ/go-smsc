package gateway

import (
	"errors"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/idnteq/go-smsc/smpp"
)

// The stage metrics are the same in every process of a message chain (engine,
// SMSC gateway, protocol gateway, network): how full the stage is and how each
// message attempt left it. A screen of the whole chain compares them to find
// the stage that limits it. Every series has the labels stage ("go_smsc") and
// instance (Config.InstanceName).

// stageName is the stage label of this gateway.
const stageName = "go_smsc"

// How a message attempt left the gateway.
const (
	stageForwarded         = "forwarded"          // the next SMSC took it and reports the result later
	stageDelivered         = "delivered"          // the next SMSC answered after delivering it
	stageThrottled         = "throttled"          // refused here: the client's rate limit
	stageUnknownSubscriber = "unknown_subscriber" // the network does not know the number
	stageAbsentSubscriber  = "absent_subscriber"  // the handset cannot be reached now
	stageRejected          = "rejected"           // refused here by policy
	stageFailed            = "failed"             // any other error
)

var stageOutcomes = []string{stageForwarded, stageDelivered, stageThrottled, stageUnknownSubscriber,
	stageAbsentSubscriber, stageRejected, stageFailed}

// Delivery paths, the path label of pipeline_stage_messages_total: the kind of
// next hop an attempt went to. An SMPP pool is "smpp", "map" or "diameter" by
// its path setting (the network gateway behind it); the 5G module reports the
// NF it delivered through; "none" is an attempt that ended before a next hop
// was chosen (refused here, no route).
const (
	PathSMPP      = "smpp"
	PathMAP       = "map"
	PathDiameter  = "diameter"
	PathSMSF      = "smsf"
	PathIPSMGW    = "ipsmgw"
	PathSMSRouter = "smsrouter"
	PathFiveG     = "5g" // the 5G core, before a node was chosen (UDM lookup)
	PathDevice    = "device"
	PathNone      = "none"
)

var stagePaths = []string{PathSMPP, PathMAP, PathDiameter, PathSMSF, PathIPSMGW, PathSMSRouter, PathFiveG, PathDevice, PathNone}

// Queues of the stage metric queue_depth.
const (
	queueReady    = iota // accepted, waiting for a forward worker
	queueRetry           // waiting for the next attempt
	queueCoverage        // waiting for the handset to come back
	queueCount
)

var queueNames = [queueCount]string{"ready", "retry", "coverage"}

// stageFill is the state of the gateway that the gauges report.
type stageFill struct {
	inflight  int // submits sent to the next SMSC without a response yet
	capacity  int // window size times connections, over all pools
	rateLimit int // sum of the bound clients' limits, 0 if one has none
	queues    [queueCount]int
}

// StageMetrics are the stage metrics of the gateway.
type StageMetrics struct {
	messages     *prometheus.CounterVec
	byPath       map[string]*atomic.Uint64 // "path|outcome", fixed at the start (the dashboard reads it)
	backpressure prometheus.Counter
	fill         atomic.Pointer[func() stageFill]

	inflightDesc, capacityDesc, rateDesc, queueDesc *prometheus.Desc
}

func newStageMetrics(instance string) *StageMetrics {
	labels := prometheus.Labels{"stage": stageName, "instance": instance}
	s := &StageMetrics{
		messages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "pipeline_stage_messages_total",
			Help:        "Message attempts by how they left the stage (forwarded, delivered, throttled, unknown_subscriber, absent_subscriber, rejected, failed) and the delivery path they took (smpp, map, diameter, smsf, ipsmgw, smsrouter, 5g, device, none)",
			ConstLabels: labels,
		}, []string{"outcome", "path"}),
		backpressure: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        "pipeline_stage_backpressure_received_total",
			Help:        "Submits the next SMSC refused with ESME_RTHROTTLED or ESME_RMSGQFUL; they are sent again",
			ConstLabels: labels,
		}),
		inflightDesc: prometheus.NewDesc("pipeline_stage_inflight",
			"Submits sent to the next SMSC and not answered yet (SMPP window in use, all pools)", nil, labels),
		capacityDesc: prometheus.NewDesc("pipeline_stage_capacity",
			"SMPP window size times connections, summed over the southbound pools", nil, labels),
		rateDesc: prometheus.NewDesc("pipeline_stage_rate_limit_per_second",
			"Sum of the submit rate limits of the bound clients; 0 if none is bound or one has no limit", nil, labels),
		queueDesc: prometheus.NewDesc("pipeline_stage_queue_depth",
			"Messages waiting: ready (for a forward worker), retry (for the next attempt), coverage (for the handset to come back)",
			[]string{"queue"}, labels),
	}
	s.byPath = map[string]*atomic.Uint64{}
	for _, o := range stageOutcomes {
		for _, p := range stagePaths {
			s.messages.WithLabelValues(o, p)
			s.byPath[p+"|"+o] = new(atomic.Uint64)
		}
	}
	return s
}

func (s *StageMetrics) register(reg prometheus.Registerer) {
	reg.MustRegister(s.messages, s.backpressure, s)
}

// setFill sets where the gauges come from.
func (s *StageMetrics) setFill(f func() stageFill) { s.fill.Store(&f) }

// Describe implements prometheus.Collector for the gauges.
func (s *StageMetrics) Describe(ch chan<- *prometheus.Desc) {
	ch <- s.inflightDesc
	ch <- s.capacityDesc
	ch <- s.rateDesc
	ch <- s.queueDesc
}

// Collect implements prometheus.Collector for the gauges.
func (s *StageMetrics) Collect(ch chan<- prometheus.Metric) {
	var f stageFill
	if fn := s.fill.Load(); fn != nil {
		f = (*fn)()
	}
	ch <- prometheus.MustNewConstMetric(s.inflightDesc, prometheus.GaugeValue, float64(f.inflight))
	ch <- prometheus.MustNewConstMetric(s.capacityDesc, prometheus.GaugeValue, float64(f.capacity))
	ch <- prometheus.MustNewConstMetric(s.rateDesc, prometheus.GaugeValue, float64(f.rateLimit))
	for q, n := range f.queues {
		ch <- prometheus.MustNewConstMetric(s.queueDesc, prometheus.GaugeValue, float64(n), queueNames[q])
	}
}

// count counts a message attempt that ended before a next hop was chosen.
func (s *StageMetrics) count(outcome string) { s.countPath(outcome, PathNone) }

// countPath counts a message attempt with its outcome and delivery path.
func (s *StageMetrics) countPath(outcome, path string) {
	if path == "" {
		path = PathNone
	}
	s.messages.WithLabelValues(outcome, path).Inc()
	if c := s.byPath[path+"|"+outcome]; c != nil {
		c.Add(1)
	}
}

// pathCounts returns the attempts so far by "path|outcome".
func (s *StageMetrics) pathCounts() map[string]uint64 {
	out := make(map[string]uint64, len(s.byPath))
	for k, c := range s.byPath {
		out[k] = c.Load()
	}
	return out
}

// attempt counts the result of one submit to the next hop on path.
// afterDelivery: the pool answers when the delivery has ended. It returns true
// for back-pressure, which is no outcome: if the message is not sent again
// after all, the caller counts it as failed.
func (s *StageMetrics) attempt(resp *smpp.SubmitResponse, err error, afterDelivery bool, path string) (backpressure bool) {
	outcome, backpressure := attemptOutcome(resp, err, afterDelivery)
	if backpressure {
		s.backpressure.Inc()
		return true
	}
	s.countPath(outcome, path)
	return false
}

// MAP errors (TS 29.002 17.6.6) in a network_error_code of type GSM.
const (
	mapUnknownSubscriber      = 1
	mapUnidentifiedSubscriber = 5
	mapAbsentSubscriberSM     = 6
	mapAbsentSubscriber       = 27
)

// networkTypeGSM is the network type of a network_error_code with a MAP error.
const networkTypeGSM = 3

// attemptOutcome classifies the result of a submit to the next SMSC. A refusal
// with back-pressure is no outcome: the message is sent again.
func attemptOutcome(resp *smpp.SubmitResponse, err error, afterDelivery bool) (outcome string, backpressure bool) {
	if err != nil {
		return stageFailed, false
	}
	if resp.Error == nil {
		if afterDelivery {
			return stageDelivered, false
		}
		return stageForwarded, false
	}
	var se *smpp.StatusError
	if !errors.As(resp.Error, &se) {
		return stageFailed, false
	}
	if !se.ConnectionLost && (se.Status == smpp.StatusThrottled || se.Status == smpp.StatusMsgQFull) {
		return "", true
	}
	if nec, ok := se.TLVs[smpp.TagNetworkErrorCode]; ok && len(nec) == 3 && nec[0] == networkTypeGSM {
		switch int(nec[1])<<8 | int(nec[2]) {
		case mapUnknownSubscriber:
			return stageUnknownSubscriber, false
		case mapUnidentifiedSubscriber, mapAbsentSubscriberSM, mapAbsentSubscriber:
			return stageAbsentSubscriber, false
		}
	}
	return stageFailed, false
}

// windowed is a submitter with an SMPP window.
type windowed interface {
	Window() (used, size int)
}

// stageFill reads the state of the gateway for the stage gauges.
func (r *Router) stageFill() stageFill {
	var f stageFill
	seen := map[Submitter]bool{}
	add := func(s Submitter) {
		w, ok := s.(windowed)
		if !ok || seen[s] {
			return
		}
		seen[s] = true
		used, size := w.Window()
		f.inflight += used
		f.capacity += size
	}
	if r.poolManager != nil {
		for _, s := range r.poolManager.Submitters() {
			add(s)
		}
	}
	f.rateLimit = r.rateCeiling()
	if r.store != nil {
		f.queues = r.store.SubmitQueues()
	}
	f.queues[queueReady] += len(r.forwardCh)
	return f
}

// rateCeiling is the sum of the submit rate limits of the bound clients, 0 if
// none is bound or one of them has no limit.
func (r *Router) rateCeiling() int {
	if r.server == nil {
		return 0
	}
	sum := 0
	seen := map[string]bool{} // a client can have several sessions
	for _, c := range r.server.boundConnections() {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		tps := r.rateLimitTPS
		if cc := c.ConnConfig(); cc != nil && cc.MaxTPS > 0 {
			tps = cc.MaxTPS
		}
		if tps <= 0 {
			return 0
		}
		sum += tps
	}
	return sum
}
