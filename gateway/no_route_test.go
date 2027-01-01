package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/idnteq/go-smsc/smpp"
)

// refusingSubmitter records what it gets and answers with resp.
type refusingSubmitter struct {
	stubSubmitter
	mu     sync.Mutex
	bodies [][]byte
	resp   *smpp.SubmitResponse
	down   bool
}

func (s *refusingSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodies = append(s.bodies, body)
	return s.resp, nil
}
func (s *refusingSubmitter) IsHealthy() bool { return !s.down }

// A message no MT route matches, or whose pool is down, ends with a failure
// receipt; the message log, the metrics and the receipt show why.
func TestNoWaySouthFailsVisibly(t *testing.T) {
	for _, c := range []struct {
		name, result, reason string
		routes               []*MTRoute
	}{
		{"no pools and no routes", "no_route", "no MT route matches the destination", nil},
		{"another prefix", "no_route", "no MT route matches the destination",
			[]*MTRoute{{Prefix: "27", Strategy: "failover", Pools: []RoutePool{{Name: "south"}}}}},
		{"pool down", "pool_down", "no pool of MT route * is connected",
			[]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "south"}}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			south := &refusingSubmitter{down: true}
			g := startReceiptGateway(t, ctx, Config{MaxSubmitRetries: 2, SubmitRetryInterval: 10 * time.Millisecond}, func(r *Router) {
				pm := NewPoolManager(r.HandleDeliver, r.logger)
				r.SetPoolManager(pm)
				if c.routes != nil {
					if err := pm.AddSubmitter("south", south); err != nil {
						t.Fatal(err)
					}
				}
				r.SetMTRoutes(c.routes)
				t.Cleanup(r.StopDeliveries)
				t.Cleanup(cancel)
				go r.RunSubmitRetryLoop(ctx, 20*time.Millisecond)
			})
			id := g.submit(t, testDest)
			d := g.collect(1, 10*time.Second)[id]
			if d == nil || !strings.Contains(string(d.Payload), "stat:UNDELIV") {
				t.Fatalf("receipt %v", d)
			}
			if n := testutil.ToFloat64(g.router.metrics.RouteResolutions.WithLabelValues("mt", c.result)); n != 3 {
				t.Errorf("%s counted %v, want 3 attempts", c.result, n)
			}
			if log := endedLog(t, g.router.store, 1); log[0].Status != "failed" || log[0].Reason != c.reason {
				t.Errorf("message log %+v", log[0])
			}
			if len(south.bodies) != 0 {
				t.Error("sent to a pool that is down")
			}
		})
	}
}

// A message held by a delivery policy survives a change of its route: it
// keeps its deadline whatever the route leads to now, and is seen in the
// metrics.
func TestHeldMessageKeepsItsDeadlineWhenTheRouteChanges(t *testing.T) {
	busy := &smpp.SubmitResponse{Error: &smpp.StatusError{Status: smpp.StatusSysErr}}
	setup := func(t *testing.T, south *refusingSubmitter) (*Router, *PendingSubmit) {
		r, _ := newTestRouter(t)
		r.SetServer(NewServer(Config{}, nil, newTestMetrics(), r.logger))
		if south != nil {
			routeAllTo(t, r, south)
		}
		// Held for hours: more attempts than an ordinary submit gets.
		p := &PendingSubmit{GwMsgID: gwID("GW-1"), ConnID: "engine", MSISDN: testDest, SourceAddr: "1234", Pool: "gone",
			RawBody: BuildSubmitSMBody("1234", testDest, []byte("hi")), RetryCount: r.maxSubmitRetries + 5, Deadline: time.Now().Add(20 * time.Hour)}
		storeNew(t, r.store, p)
		return r, p
	}
	held := func(t *testing.T, r *Router, routeNow string) *PendingSubmit {
		t.Helper()
		if n := testutil.ToFloat64(r.metrics.HeldRouteChanged.WithLabelValues(routeNow)); n != 1 {
			t.Errorf("%s counted %v, want 1", routeNow, n)
		}
		if n := testutil.ToFloat64(r.metrics.SyntheticDLRTotal); n != 0 {
			t.Fatal("the message was given up")
		}
		_ = r.store.Sync()
		if n := r.store.PendingSubmitRetryCount(); n != 1 {
			t.Fatalf("%d messages held, want 1", n)
		}
		if _, err := r.store.ReleaseSubmitRetries(testDest, time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		due, err := r.store.DrainSubmitRetries(10)
		if err != nil || len(due) != 1 {
			t.Fatalf("due %v %v", due, err)
		}
		return due[0]
	}

	t.Run("no route", func(t *testing.T) {
		r, p := setup(t, nil)
		r.retrySubmit(p)
		if q := held(t, r, "no_route"); !q.Deadline.Equal(p.Deadline) {
			t.Errorf("deadline %v, want %v", q.Deadline, p.Deadline)
		}
	})
	t.Run("pool down", func(t *testing.T) {
		r, p := setup(t, &refusingSubmitter{down: true})
		r.retrySubmit(p)
		held(t, r, "pool_down")
	})
	t.Run("pool without a policy fails", func(t *testing.T) {
		south := &refusingSubmitter{resp: busy}
		r, p := setup(t, south)
		r.retrySubmit(p)
		held(t, r, "pool_without_policy")
		// An SMSC that did not ask for it gets the message as submitted.
		if len(south.bodies) != 1 || string(south.bodies[0]) != string(p.RawBody) {
			t.Errorf("sent % x", south.bodies)
		}
	})
	t.Run("pool without a policy accepts", func(t *testing.T) {
		south := &refusingSubmitter{resp: &smpp.SubmitResponse{MessageID: "S-1"}}
		r, p := setup(t, south)
		r.retrySubmit(p)
		if n := outcomeTotal(r.metrics.Stage, stageForwarded); n != 1 {
			t.Errorf("forwarded %v, want 1: the SMSC reports the delivery later", n)
		}
		if n := outcomeTotal(r.metrics.Stage, stageDelivered); n != 0 {
			t.Errorf("delivered %v, want 0", n)
		}
		if _, ok := r.smscCorrelation.Get("S-1"); !ok {
			t.Error("the receipt would not find its message")
		}
	})
}
