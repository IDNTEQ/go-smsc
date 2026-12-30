package gateway

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/idnteq/go-smsc/smpp"
)

func failureCause(stage, class, layer byte, code uint16) smpp.TLVSet {
	return smpp.TLVSet{tagFailureCause: {stage, class, layer, byte(code >> 8), byte(code), 0xFF, 0xFF}}
}

// The results of ss7-gateway and diameter-gateway (their
// docs/error-mapping.md) and the condition each one meets.
func TestLookupFallback(t *testing.T) {
	const temp, perm, unknown = classTemporary, classPermanent, classUnknown
	for _, c := range []struct {
		name                string
		path                string
		stage, class, layer byte
		code                uint16
		want                string
	}{
		{"MSC only", PathDiameter, 1, temp, 4, 315, FallbackNotDiameter},
		{"315 is not a MAP cause", PathMAP, 1, temp, 4, 315, ""},
		{"HSS: unknown user", PathDiameter, 1, perm, 6, 5001, FallbackUnknownUser},
		{"HSS: absent user", PathDiameter, 1, temp, 6, 5550, FallbackAbsent},
		{"HSS: barred", PathDiameter, 1, temp, 6, 5557, ""},
		{"HSS: no answer", PathDiameter, 1, temp, 7, 101, FallbackNoLookup},
		{"HSS: too busy", PathDiameter, 1, temp, 5, 3004, FallbackNoLookup},
		{"HSS: realm not served", PathDiameter, 1, perm, 5, 3003, ""},
		{"no Diameter peer", PathDiameter, 1, temp, 4, 301, FallbackNoLookup},
		{"draining", PathDiameter, 3, temp, 4, 301, FallbackNoLookup},
		{"too many in progress", PathDiameter, 3, temp, 4, 306, ""},
		{"does not fit", PathDiameter, 3, perm, 4, 304, ""},
		{"HLR: unknown subscriber", PathMAP, 1, perm, 1, 1, FallbackUnknownUser},
		{"HLR: absent", PathMAP, 1, temp, 1, 6, FallbackAbsent},
		{"HLR: absent, MAP v2", PathMAP, 1, temp, 1, 27, FallbackAbsent},
		{"HLR: system failure", PathMAP, 1, temp, 1, 34, ""},
		{"HLR: no answer", PathMAP, 1, temp, 2, 101, FallbackNoLookup},
		{"MSC: absent", PathMAP, 2, temp, 1, 6, ""},
		{"MSC: unknown subscriber", PathMAP, 2, perm, 1, 1, ""},
		{"MSC: no answer", PathMAP, 2, unknown, 2, 101, ""},
		{"MSC: dialogue not opened", PathMAP, 4, temp, 2, 101, ""},
		{"MME: absent", PathDiameter, 2, temp, 6, 5550, ""},
		{"MME: no peer", PathDiameter, 2, temp, 4, 301, ""},
		{"unknown at the lookup", PathDiameter, 1, unknown, 7, 101, ""},
	} {
		se := &smpp.StatusError{Status: smpp.StatusSysErr, TLVs: failureCause(c.stage, c.class, c.layer, c.code)}
		if got := lookupFallback(c.path, se); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	msc := failureCause(1, temp, 4, 315)
	for name, se := range map[string]*smpp.StatusError{
		"no failure cause": {Status: smpp.StatusSysErr},
		"status unknown":   {Status: statusOutcomeUnknown, TLVs: msc},
		"connection lost":  {Status: smpp.StatusSysErr, ConnectionLost: true, TLVs: msc},
	} {
		if got := lookupFallback(PathDiameter, se); got != "" {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestFallbackOnValidation(t *testing.T) {
	for _, c := range []struct {
		path, list, bad string
	}{
		{PathDiameter, "not_diameter,no_lookup,unknown_user,absent", ""},
		{PathMAP, "unknown_user", ""},
		{PathMAP, "not_diameter", "needs path diameter"},
		{PathDiameter, "not_sbi", "is not one of"},
		{PathDiameter, "absent,absent", "listed twice"},
		{PathSMPP, "absent", "needs path map or diameter"},
	} {
		cfg := &SouthboundPoolConfig{Name: "a", Host: "h", Port: 1, Path: c.path, ResponseAfterDelivery: true, FallbackOn: strings.Split(c.list, ",")}
		err := cfg.validate()
		if (c.bad == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.bad)) {
			t.Errorf("%s on %s: %v", c.list, c.path, err)
		}
	}
}

// Diameter first, MAP behind it. A subscriber whose HSS names only an MSC goes
// over MAP in the same attempt when the Diameter pool says so in fallback_on.
// Without the setting, or when the message may have reached the handset, the
// MAP pool gets nothing.
func TestFallbackFromDiameterToMAP(t *testing.T) {
	mscOnly := answer{status: smpp.StatusSysErr, tlvs: failureCause(1, classTemporary, 4, 315)}
	all := []string{FallbackNotDiameter, FallbackNoLookup, FallbackUnknownUser, FallbackAbsent}
	for _, c := range []struct {
		name     string
		on       []string
		answer   answer
		overMAP  int
		stat     string
		fallback float64
	}{
		{"handed over", []string{FallbackNotDiameter}, mscOnly, 1, "DELIVRD", 1},
		{"not set", nil, mscOnly, 0, "EXPIRED", 0},
		{"another condition set", []string{FallbackUnknownUser}, mscOnly, 0, "EXPIRED", 0},
		{"outcome unknown", all, answer{status: statusOutcomeUnknown, tlvs: failureCause(2, classUnknown, 7, 101)}, 0, "UNKNOWN", 0},
		{"connection lost", all, answer{hangUp: true}, 0, "UNKNOWN", 0},
		{"no response", all, answer{silent: true}, 0, "UNKNOWN", 0},
		{"refused by the handset", all, answer{status: smpp.StatusSubmitFail, tlvs: failureCause(2, classPermanent, 6, 5555)}, 0, "UNDELIV", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dia, ss7 := startDeliveringSMSC(t), startDeliveringSMSC(t)
			dia.plans[testDest] = []answer{c.answer}
			g := deliveryGateway(t, dia, SouthboundPoolConfig{Path: PathDiameter, FallbackOn: c.on, ResponseTimeoutSec: 1,
				RetryScheduleSec: []int{3600}, RetryMaxAgeMin: 1})
			pm := g.router.poolManager
			if err := pm.Add(context.Background(), &SouthboundPoolConfig{Name: "ss7", Path: PathMAP, Host: "127.0.0.1",
				Port: ss7.ln.Addr().(*net.TCPAddr).Port, SystemID: "gw", Connections: 1, ResponseAfterDelivery: true}); err != nil {
				t.Fatal(err)
			}
			g.router.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: []RoutePool{{Name: "sb"}, {Name: "ss7"}}}})
			id := g.submit(t, testDest)
			d := g.collect(1, 10*time.Second)[id]
			if d == nil || !strings.Contains(string(d.Payload), "stat:"+c.stat) {
				t.Errorf("receipt %v, want %s", d, c.stat)
			}
			if n := len(dia.submits(testDest)); n != 1 {
				t.Errorf("%d attempts over Diameter", n)
			}
			if n := len(ss7.submits(testDest)); n != c.overMAP {
				t.Errorf("%d attempts over MAP, want %d", n, c.overMAP)
			}
			if v := testutil.ToFloat64(g.router.metrics.PathFallback.WithLabelValues("sb", "ss7", FallbackNotDiameter)); v != c.fallback {
				t.Errorf("fallback counted %v", v)
			}
		})
	}
}
