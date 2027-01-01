package gateway

import (
	"testing"
	"time"
)

// The dashboard of each instance shows what all of them do together.
func TestInstances_Status(t *testing.T) {
	sc := startDeliveringSMSC(t)
	a, b := twoGateways(t, sc, SouthboundPoolConfig{Connections: 2})
	api := func(g *receiptGateway) *AdminAPI {
		store := g.router.store
		return NewAdminAPI(g.router, g.router.poolManager, NewRouteConfigStore(store, nil), NewAPIKeyStore(store), NewAdminUserStore(store, []byte("secret")),
			NewConnectionConfigStore(store), newTestMetrics(), g.srv, testLogger(t))
	}
	one, two := api(a), api(b)
	a.submit(t, testDest)
	a.submit(t, testDest)
	b.submit(t, testDest)
	a.collect(2, 5*time.Second)
	b.collect(1, 5*time.Second)
	waitUntil(t, "both connections", func() bool { _, ua := share(a); _, ub := share(b); return ua == 1 && ub == 1 })
	one.live.build()
	two.live.build()
	s := one.live.build()
	if len(s.Instances) != 2 || s.Instances[0].Name != "a" || !s.Instances[0].Answers || s.Instances[1].Name != "b" || s.Instances[1].Sessions != 1 {
		t.Errorf("instances %+v", s.Instances)
	}
	if len(s.ESMEs) != 1 || s.ESMEs[0].Sessions != 2 || s.ESMEs[0].SubmitsTotal != 3 {
		t.Errorf("clients %+v", s.ESMEs)
	}
	if len(s.Elements) != 1 || s.Elements[0].Active != 2 || s.Elements[0].Connections != 2 || !s.Elements[0].Healthy {
		t.Errorf("pools %+v", s.Elements)
	}
	if len(s.Throttle.Accounts) != 1 {
		t.Errorf("throttling %+v", s.Throttle.Accounts)
	}
	only := LiveSnapshot{}
	only.add(&s)
	if len(only.Throttle.Accounts) != 1 || only.Throttle.Accounts[0].ID != s.ESMEs[0].ID {
		t.Errorf("throttling of a client that is only elsewhere: %+v", only.Throttle.Accounts)
	}
	if list := one.sessionsOfAll(); len(list) != 2 || list[0].Instance != "a" || list[1].Instance != "b" {
		t.Errorf("sessions %+v", list)
	}
	if p := one.poolsOfAll(); len(p) != 1 || p[0].ActiveConnections != 2 {
		t.Errorf("pools %+v", p)
	}
	b.router.store.abandon()
	waitUntil(t, "a alone", func() bool { s = one.live.build(); return len(s.Instances) == 0 && s.ESMEs[0].Sessions == 1 })
}
