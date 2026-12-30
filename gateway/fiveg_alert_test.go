package gateway

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/idnteq/go-smsc/sbi"
)

// openSubs returns the reachability configurations of each open subscription
// at the fake UDM ("nas", "ip"), and their callbacks.
func (c *fakeCore) openSubs() (reach [][]string, callbacks []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.eeSubs {
		var r []string
		for _, m := range s.MonitoringConfigurations {
			switch m.ReachabilityForSmsCfg {
			case sbi.ReachabilityForSMSOverNAS:
				r = append(r, "nas")
			case sbi.ReachabilityForSMSOverIP:
				r = append(r, "ip")
			}
		}
		slices.Sort(r)
		reach = append(reach, r)
		callbacks = append(callbacks, s.CallbackReference)
	}
	return reach, callbacks
}

func ipsmgwOnly(msisdn string) *sbi.RoutingInfoSmResponse {
	return &sbi.RoutingInfoSmResponse{SUPI: testSupi(msisdn), IPSMGW: &sbi.IPSMGWInfo{
		IPSMGWRegistration: &sbi.IPSMGWRegistration{NFInstanceID: ipsmgwID, IPSMGWSbiSupInd: true}}}
}

func notify(t *testing.T, url string, refs ...int) {
	t.Helper()
	var rep []sbi.MonitoringReport
	for _, r := range refs {
		rep = append(rep, sbi.MonitoringReport{ReferenceID: r, EventType: sbi.EventUEReachabilityForSMS, TimeStamp: time.Now().UTC().Format(time.RFC3339)})
	}
	if _, err := sbi.NewClient(sbi.ClientOptions{}).JSON(context.Background(), &sbi.Request{Op: "notify", Method: http.MethodPost, URL: url}, rep, nil); err != nil {
		t.Fatal(err)
	}
}

// A subscriber that only the IP-SM-GW serves is away; when the UDM reports it
// reachable over IP the message is delivered, long before the timer, and the
// rest of the subscription is removed at the UDM.
func TestFiveG_AlertOverIP(t *testing.T) {
	h := startFiveG(t, nil)
	h.route(FiveGPoolName)
	const dest = "99910000250"
	h.core.udmPlans["msisdn-"+dest] = []udmAnswer{{ri: ipsmgwOnly(dest)}}
	h.core.mtPlans["ipsmgw|msisdn-"+dest] = []smsfAnswer{{status: 504, cause: sbi.CauseUENotReachable}, {rpdu: "02MR"}}
	id := h.submit(t, dest)
	waitUntil(t, "the message waits for the handset", func() bool { return h.router.stageFill().queues[queueCoverage] == 1 })
	reach, callbacks := h.core.openSubs()
	if len(reach) != 1 || !slices.Equal(reach[0], []string{"ip", "nas"}) {
		t.Fatalf("subscriptions %v, want one for IP and NAS", reach)
	}
	notify(t, callbacks[0], 3)
	if d := h.receipt(t, id, alertSpread+10*time.Second); stat(d) != "DELIVRD" {
		t.Fatalf("receipt %q", d.Payload)
	}
	waitUntil(t, "the subscription is removed at the UDM", func() bool { r, _ := h.core.openSubs(); return len(r) == 0 })
}

// What a subscription covers follows the nodes that serve the subscriber and
// the configured domains.
func TestFiveG_AlertDomains(t *testing.T) {
	absentAtUDM := udmAnswer{status: 404, cause: sbi.CauseAbsentSubscriberSM}
	const dest = "99910000251"
	for _, c := range []struct {
		name    string
		domains []string
		answer  udmAnswer
		want    []string
	}{
		{"SMSF only", []string{DomainIMS, DomainNAS}, udmAnswer{ri: smsfOnly(dest)}, []string{"nas"}},
		{"no node at all", []string{DomainIMS, DomainNAS}, absentAtUDM, []string{"ip", "nas"}},
		{"no node, NAS only", []string{DomainNAS}, absentAtUDM, []string{"nas"}},
		{"no node, IMS only", []string{DomainIMS}, absentAtUDM, []string{"ip"}},
		{"IP-SM-GW, IMS only", []string{DomainIMS}, udmAnswer{ri: ipsmgwOnly(dest)}, []string{"ip"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := startFiveG(t, func(f *FiveGConfig) { f.DomainOrder = c.domains })
			h.route(FiveGPoolName)
			h.core.udmPlans["msisdn-"+dest] = []udmAnswer{c.answer}
			h.submit(t, dest) // the nodes answer CONTEXT_NOT_FOUND by default
			waitUntil(t, "the message waits for the handset", func() bool { return h.router.stageFill().queues[queueCoverage] == 1 })
			if reach, _ := h.core.openSubs(); len(reach) != 1 || !slices.Equal(reach[0], c.want) {
				t.Errorf("subscriptions %v, want %v", reach, c.want)
			}
		})
	}
}

// An open subscription for NAS only is replaced when the return over IP
// matters too, and stays when it does not.
func TestFiveG_SubscriptionIsReplacedForIP(t *testing.T) {
	h := startFiveG(t, nil)
	const gpsi = "msisdn-99910000252"
	check := func(step string, overIP bool, total int, want ...string) {
		t.Helper()
		if !h.g.subscribe(context.Background(), gpsi, overIP) {
			t.Fatalf("%s: not subscribed", step)
		}
		reach, _ := h.core.openSubs()
		h.core.mu.Lock()
		n := h.core.subscribed
		h.core.mu.Unlock()
		if len(reach) != 1 || !slices.Equal(reach[0], want) || n != total || h.g.subs.count() != 1 {
			t.Fatalf("%s: open %v, %d made in all, want %v and %d", step, reach, n, want, total)
		}
	}
	check("NAS", false, 1, "nas")
	check("NAS again", false, 1, "nas")
	check("IP too", true, 2, "ip", "nas")
	check("NAS is covered", false, 2, "ip", "nas")

	// All events reported: the UDM has removed it, nothing is left to remove.
	_, cb := h.core.openSubs()
	notify(t, cb[0], 1, 2, 3)
	if h.g.subs.count() != 0 {
		t.Error("still open after its report")
	}
}

// A subscription that is replaced, or reported, before the UDM answered the
// request that made it is removed once its id is known.
func TestFiveG_SubscriptionRetiredBeforeItsAnswer(t *testing.T) {
	h := startFiveG(t, nil)
	hold := func() (release func()) {
		ch := make(chan struct{})
		h.core.mu.Lock()
		h.core.eeHold = ch
		h.core.mu.Unlock()
		return func() { close(ch) }
	}
	slow := func(gpsi string, total int) (done chan bool) {
		done = make(chan bool, 1)
		go func() { done <- h.g.subscribe(context.Background(), gpsi, false) }()
		waitUntil(t, "the request is at the UDM", func() bool {
			h.core.mu.Lock()
			defer h.core.mu.Unlock()
			return h.core.subscribed == total
		})
		return done
	}

	release := hold()
	done := slow("msisdn-99910000253", 1)
	if !h.g.subscribe(context.Background(), "msisdn-99910000253", true) {
		t.Fatal("no replacement")
	}
	release()
	<-done
	if reach, _ := h.core.openSubs(); len(reach) != 1 || !slices.Equal(reach[0], []string{"ip", "nas"}) {
		t.Errorf("replaced early: open at the UDM %v, want the replacement only", reach)
	}
	_, cb := h.core.openSubs()
	notify(t, cb[0], 1, 2, 3)
	h.core.mu.Lock()
	clear(h.core.eeSubs) // all events reported: the UDM drops it
	h.core.mu.Unlock()

	release = hold()
	done = slow("msisdn-99910000254", 3)
	_, cb = h.core.openSubs()
	notify(t, cb[0], 1)
	release()
	<-done
	if reach, _ := h.core.openSubs(); len(reach) != 0 || h.g.subs.count() != 0 {
		t.Errorf("reported early: open at the UDM %v, %d here", reach, h.g.subs.count())
	}
}
