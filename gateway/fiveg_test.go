package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/sbi"
	"github.com/idnteq/go-smsc/smpp"
)

// A fake 5G core for the 5G module: NRF, UDM, SMSF and IP-SM-GW, each an
// HTTP/2 (h2c) server of its own, answering from per-subscriber plans.

const (
	testSC    = "99990000001"
	smsfID    = "6c2f9a50-0000-4000-8000-00000000000f"
	ipsmgwID  = "6c2f9a50-0000-4000-8000-0000000000a1"
	udmID     = "6c2f9a50-0000-4000-8000-0000000000d1"
	supiOf    = "imsi-00101"                         // + the last 10 digits of the MSISDN
	porReport = "0000" + "00" + "f6" + "02" + "aabb" // an SMS-DELIVER-REPORT with user data
)

// smsfAnswer is how the SMSF (or IP-SM-GW) answers one MtForwardSm.
type smsfAnswer struct {
	status int    // HTTP status of an error; 0: 200 with rpdu
	cause  string // its application error
	rpdu   string // hex RPDU of the delivery report
	hang   bool   // no answer
	delay  time.Duration
}

// udmAnswer is how the UDM answers one SendRoutingInfoForSM.
type udmAnswer struct {
	status int
	cause  string
	ri     *sbi.RoutingInfoSmResponse
}

type fakeCore struct {
	t                   *testing.T
	nrf, udm, smsf, ips *httptest.Server
	smsfConns           atomic.Int64 // HTTP/2 connections to the SMSF

	mu          sync.Mutex
	registered  map[string]*sbi.NFProfile
	heartbeats  map[string]int
	deregisters int
	udmPlans    map[string][]udmAnswer  // gpsi
	mtPlans     map[string][]smsfAnswer // "smsf|supi" or "ipsmgw|gpsi"
	mts         []fakeMT
	now, peak   int               // MT requests in progress, and the most at a time
	callbacks   map[string]string // gpsi -> callbackReference
	subscribed  int
	eeSubs      map[string]sbi.EeSubscription // open subscriptions by id
	eeHold      chan struct{}                 // the next one is answered when this closes
	timer       int                           // heartBeatTimer of the NRF; 0 takes the proposed one
	nobody      bool                          // discoveries find nobody
	token       string                        // answer of the NRF to a token request; "" refuses
}

type fakeMT struct {
	node string // smsf or ipsmgw
	id   string // supi or gpsi
	rp   *sbi.RPMessage
}

// smsfStreams is what RFC 9113 6.5.2 recommends as the least.
const smsfStreams = 100

func h2cServer(t *testing.T, h http.Handler, edit ...func(*http.Server)) *httptest.Server {
	srv := httptest.NewUnstartedServer(h)
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &p
	for _, f := range edit {
		f(srv.Config)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func newFakeCore(t *testing.T) *fakeCore {
	c := &fakeCore{t: t, timer: 1, registered: map[string]*sbi.NFProfile{}, heartbeats: map[string]int{},
		udmPlans: map[string][]udmAnswer{}, mtPlans: map[string][]smsfAnswer{}, callbacks: map[string]string{}, eeSubs: map[string]sbi.EeSubscription{}}
	nrf := http.NewServeMux()
	nrf.HandleFunc("PUT /nnrf-nfm/v1/nf-instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		var p sbi.NFProfile
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.NFInstanceID != r.PathValue("id") {
			sbi.WriteProblem(w, 400, "MANDATORY_IE_INCORRECT", fmt.Sprint(err))
			return
		}
		c.mu.Lock()
		stored := p
		c.registered[p.NFType] = &stored
		if c.timer > 0 {
			p.HeartBeatTimer = c.timer
		}
		c.mu.Unlock()
		w.Header().Set("Location", r.URL.String())
		writeJSONStatus(w, 201, p)
	})
	nrf.HandleFunc("PATCH /nnrf-nfm/v1/nf-instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != sbi.ContentTypePatch || !strings.Contains(string(b), `"/nfStatus"`) {
			sbi.WriteProblem(w, 400, "", "bad heartbeat")
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.heartbeats[r.PathValue("id")]++
		for _, p := range c.registered {
			if p.NFInstanceID == r.PathValue("id") {
				w.WriteHeader(204)
				return
			}
		}
		sbi.WriteProblem(w, 404, "RESOURCE_URI_STRUCTURE_NOT_FOUND", "unknown instance")
	})
	nrf.HandleFunc("DELETE /nnrf-nfm/v1/nf-instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.deregisters++
		c.mu.Unlock()
		w.WriteHeader(204)
	})
	nrf.HandleFunc("GET /nnrf-disc/v1/nf-instances", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var srv *httptest.Server
		id := q.Get("target-nf-instance-id")
		switch q.Get("target-nf-type") {
		case sbi.NFTypeUDM:
			srv, id = c.udm, udmID
		case sbi.NFTypeSMSF:
			if id == smsfID {
				srv = c.smsf
			}
		case sbi.NFTypeIPSMGW:
			if id == ipsmgwID {
				srv = c.ips
			}
		}
		c.mu.Lock()
		if c.nobody {
			srv = nil
		}
		c.mu.Unlock()
		res := sbi.SearchResult{ValidityPeriod: 60, NFInstances: []sbi.NFProfile{}}
		if srv != nil {
			u, _ := url.Parse(srv.URL)
			host, port, _ := net.SplitHostPort(u.Host)
			p, _ := strconv.Atoi(port)
			res.NFInstances = append(res.NFInstances, sbi.NFProfile{NFInstanceID: id, NFType: q.Get("target-nf-type"), NFStatus: "REGISTERED",
				IPv4Addresses: []string{host}, NFServiceList: map[string]sbi.NFService{"1": {ServiceInstanceID: "1",
					ServiceName: q.Get("service-names"), Scheme: "http", NFServiceStatus: "REGISTERED",
					IPEndPoints: []sbi.IPEndPoint{{IPv4Address: host, Port: p}}}}})
		}
		writeJSONStatus(w, 200, res)
	})
	nrf.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.token == "" {
			writeJSONStatus(w, 400, map[string]string{"error": "invalid_client"})
			return
		}
		writeJSONStatus(w, 200, sbi.AccessTokenRsp{AccessToken: c.token, TokenType: "Bearer", ExpiresIn: 60})
	})
	c.nrf = h2cServer(t, nrf)

	udm := http.NewServeMux()
	udm.HandleFunc("POST /nudm-uecm/v1/{gpsi}/registrations/send-routing-info-sm", func(w http.ResponseWriter, r *http.Request) {
		a := c.next(c.udmPlans, r.PathValue("gpsi"), udmAnswer{status: 404, cause: sbi.CauseUserNotFound})
		if a.status != 0 {
			sbi.WriteProblem(w, a.status, a.cause, "")
			return
		}
		writeJSONStatus(w, 200, a.ri)
	})
	udm.HandleFunc("POST /nudm-ee/v1/{gpsi}/ee-subscriptions", func(w http.ResponseWriter, r *http.Request) {
		var s sbi.EeSubscription
		_ = json.NewDecoder(r.Body).Decode(&s)
		if s.MonitoringConfigurations["2"].EventType != sbi.EventUEMemoryAvailableForSM || s.ReportingOptions == nil || s.ReportingOptions.MaxNumOfReports != 1 {
			sbi.WriteProblem(w, 400, "", "unexpected subscription")
			return
		}
		c.mu.Lock()
		c.callbacks[r.PathValue("gpsi")] = s.CallbackReference
		c.subscribed++
		id := fmt.Sprintf("sub-%d", c.subscribed)
		c.eeSubs[id] = s
		hold := c.eeHold
		c.eeHold = nil
		c.mu.Unlock()
		if hold != nil {
			<-hold
		}
		w.Header().Set("Location", c.udm.URL+"/nudm-ee/v1/"+r.PathValue("gpsi")+"/ee-subscriptions/"+id)
		writeJSONStatus(w, 201, sbi.CreatedEeSubscription{EeSubscription: s})
	})
	udm.HandleFunc("DELETE /nudm-ee/v1/{gpsi}/ee-subscriptions/{id}", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if _, ok := c.eeSubs[r.PathValue("id")]; !ok {
			sbi.WriteProblem(w, 404, sbi.CauseSubscriptionNotFound, "")
			return
		}
		delete(c.eeSubs, r.PathValue("id"))
		w.WriteHeader(204)
	})
	udm.HandleFunc("GET /nudm-sdm/v2/{supi}/am-data", func(w http.ResponseWriter, r *http.Request) {
		supi := r.PathValue("supi")
		if !strings.HasPrefix(supi, supiOf) {
			sbi.WriteProblem(w, 404, sbi.CauseUserNotFound, "")
			return
		}
		writeJSONStatus(w, 200, sbi.AccessAndMobilitySubscriptionData{GPSIs: []string{"msisdn-999" + strings.TrimPrefix(supi, supiOf)}})
	})
	c.udm = h2cServer(t, udm)

	mt := func(node string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("supi") + r.PathValue("gpsi")
			body, _ := io.ReadAll(r.Body)
			mp, err := sbi.ParseMultipart(r.Header.Get("Content-Type"), body)
			var sd sbi.SmsData
			if err == nil {
				err = json.Unmarshal(mp.JSON, &sd)
			}
			p, ok := mp.Part(&sd.SmsPayload)
			if err != nil || !ok || p.ContentType != sbi.ContentTypeSMS {
				sbi.WriteProblem(w, 400, sbi.CauseSMSPayloadMissing, fmt.Sprint(err))
				return
			}
			rp, err := sbi.DecodeRP(p.Data)
			if err != nil || rp.MTI != sbi.RPDataNetToMS || rp.OA != testSC || rp.DA != "" {
				sbi.WriteProblem(w, 400, sbi.CauseSMSPayloadError, fmt.Sprint(err))
				return
			}
			c.mu.Lock()
			c.mts = append(c.mts, fakeMT{node: node, id: id, rp: rp})
			c.now++
			c.peak = max(c.peak, c.now)
			c.mu.Unlock()
			defer func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				c.now--
			}()
			a := c.nextMT(node + "|" + id)
			time.Sleep(a.delay)
			switch {
			case a.hang:
				<-r.Context().Done()
				return
			case a.status != 0:
				sbi.WriteProblem(w, a.status, a.cause, "")
				return
			}
			report, _ := hex.DecodeString(strings.ReplaceAll(a.rpdu, "MR", fmt.Sprintf("%02x", rp.MR)))
			jb, _ := json.Marshal(sbi.SmsDeliveryData{SmsPayload: sbi.RefToBinaryData{ContentID: "dr"}})
			ct, out, _ := sbi.EncodeMultipart(jb, sbi.ContentTypeSMS, "dr", report)
			w.Header().Set("Content-Type", ct)
			_, _ = w.Write(out)
		}
	}
	smsf := http.NewServeMux()
	smsf.HandleFunc("POST /nsmsf-sms/v2/ue-contexts/{supi}/send-mt-sms", mt("smsf"))
	c.smsf = h2cServer(t, smsf, func(s *http.Server) {
		s.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: smsfStreams}
		s.ConnState = func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				c.smsfConns.Add(1)
			}
		}
	})
	ips := http.NewServeMux()
	ips.HandleFunc("POST /nipsmgw-smservice/v1/mt-sm-infos/{gpsi}/sendsms", mt("ipsmgw"))
	c.ips = h2cServer(t, ips)
	return c
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (c *fakeCore) next(plans map[string][]udmAnswer, key string, def udmAnswer) udmAnswer {
	c.mu.Lock()
	defer c.mu.Unlock()
	plan := plans[key]
	if len(plan) == 0 {
		return def
	}
	if len(plan) > 1 {
		plans[key] = plan[1:]
	}
	return plan[0]
}

func (c *fakeCore) nextMT(key string) smsfAnswer {
	c.mu.Lock()
	defer c.mu.Unlock()
	plan := c.mtPlans[key]
	if len(plan) == 0 {
		return smsfAnswer{status: 404, cause: sbi.CauseContextNotFound}
	}
	if len(plan) > 1 {
		c.mtPlans[key] = plan[1:]
	}
	return plan[0]
}

func (c *fakeCore) received(node, id string) []fakeMT {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []fakeMT
	for _, m := range c.mts {
		if m.node == node && m.id == id {
			out = append(out, m)
		}
	}
	return out
}

// testSupi is the SUPI of a test MSISDN 999xxxxxxxx.
func testSupi(msisdn string) string { return supiOf + strings.TrimPrefix(msisdn, "999") }

// smsfOnly is routing information with an SBI-capable SMSF for 3GPP access.
func smsfOnly(msisdn string) *sbi.RoutingInfoSmResponse {
	return &sbi.RoutingInfoSmResponse{SUPI: testSupi(msisdn), Smsf3Gpp: &sbi.SmsfRegistration{SmsfInstanceID: smsfID, SmsfSbiSupInd: true}}
}

type fiveGHarness struct {
	*receiptGateway
	core  *fakeCore
	g     *FiveG
	ss7   *deliveringSMSC
	ctx   context.Context
	route func(pools ...string)
}

// startFiveG starts go-smsc with the 5G module against the fake core and a
// MAP pool ("ss7", a fake ss7-gateway) behind it in the catch-all route.
func startFiveG(t *testing.T, edit func(*FiveGConfig)) *fiveGHarness {
	t.Helper()
	return startFiveGOn(t, newFakeCore(t), edit)
}

func startFiveGOn(t *testing.T, core *fakeCore, edit func(*FiveGConfig)) *fiveGHarness {
	t.Helper()
	ss7 := startDeliveringSMSC(t)
	ctx, cancel := context.WithCancel(context.Background())
	h := &fiveGHarness{core: core, ss7: ss7, ctx: ctx}
	cfg := FiveGConfig{
		SBIAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)), SCAddress: testSC, PLMN: "001-01",
		NRFURI: core.nrf.URL, PeerScheme: "http", DomainOrder: []string{DomainIMS, DomainNAS},
		AccessOrder: []string{"3gpp", "non3gpp"}, FallbackOn: fallbackConditions, MTPayload: "rp",
		Heartbeat: 10 * time.Second, Timeout: 2 * time.Second, MTTimeout: time.Second, Window: 16, ReportStatus: "never",
		AlertTTL: time.Hour, MOReport: true, RequestAlert: true, RetryScheduleSec: []int{1}, SBIOpen: true,
	}
	if edit != nil {
		edit(&cfg)
	}
	h.receiptGateway = startReceiptGateway(t, ctx, Config{MaxSubmitRetries: 3, RejectReceiptWaitMs: 200}, func(r *Router) {
		pm := NewPoolManager(r.HandleDeliver, r.logger)
		r.SetPoolManager(pm)
		g, err := NewFiveG(cfg, r.store, r.HandleDeliver, r.RouteMO, nil, zaptest.NewLogger(t))
		if err != nil {
			t.Fatal(err)
		}
		g.SetAlertHandler(r.HandleAlert)
		if err := pm.AddPolicySubmitter(FiveGPoolName, g.Submitter(), g.Policy(), g.Slots()); err != nil {
			t.Fatal(err)
		}
		pool := SouthboundPoolConfig{Name: "ss7", Host: "127.0.0.1", Port: ss7.ln.Addr().(*net.TCPAddr).Port, SystemID: "gw",
			Password: "pw", Connections: 1, ResponseAfterDelivery: true, RetryScheduleSec: []int{1}, Path: PathMAP}
		if err := pm.Add(ctx, &pool); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.StopDeliveries)
		t.Cleanup(cancel)
		t.Cleanup(g.Stop)
		t.Cleanup(pm.Close)
		h.route = func(pools ...string) {
			var rp []RoutePool
			for _, p := range pools {
				rp = append(rp, RoutePool{Name: p})
			}
			r.SetMTRoutes([]*MTRoute{{Prefix: "*", Strategy: "failover", Pools: rp}})
		}
		h.route(FiveGPoolName, "ss7")
		if err := g.Start(); err != nil {
			t.Fatal(err)
		}
		h.g = g
		go r.RunSubmitRetryLoop(ctx, 50*time.Millisecond)
	})
	return h
}

func (h *fiveGHarness) receipt(t *testing.T, id string, wait time.Duration) *smpp.Deliver {
	t.Helper()
	got := h.collect(1, wait)
	d := got[id]
	if d == nil {
		t.Fatalf("no receipt for %s (got %d others)", id, len(got))
	}
	return d
}

func stat(d *smpp.Deliver) string {
	r := smpp.ParseDLRReceipt(string(d.Payload))
	if r == nil {
		return ""
	}
	return r.Status
}

// MT via SMSF: the RP-DATA carries the service centre and the SMS-DELIVER;
// the RP-ACK's RP-User-Data (an OTA proof of receipt) reaches the sender in
// 0x1400, the node in 0x1403.
func TestFiveG_MTViaSMSFWithProofOfReceipt(t *testing.T) {
	h := startFiveG(t, nil)
	const dest = "99910000201"
	h.core.udmPlans["msisdn-"+dest] = []udmAnswer{{ri: smsfOnly(dest)}}
	h.core.mtPlans["smsf|"+testSupi(dest)] = []smsfAnswer{{rpdu: "02MR41" + fmt.Sprintf("%02x", len(porReport)/2) + porReport}}
	id := h.submit(t, dest)
	d := h.receipt(t, id, 10*time.Second)
	if stat(d) != "DELIVRD" {
		t.Fatalf("receipt %q", d.Payload)
	}
	if por, _ := hex.DecodeString(porReport); !bytes.Equal(d.TLVs[tagDeliverReport], por) {
		t.Errorf("0x1400 % x, want the RP-User-Data % x", d.TLVs[tagDeliverReport], por)
	}
	if p := string(d.TLVs[tagDeliveryPath]); p != "smsf/3gpp/"+smsfID {
		t.Errorf("0x1403 %q", p)
	}
	mts := h.core.received("smsf", testSupi(dest))
	if len(mts) != 1 {
		t.Fatalf("SMSF got %d MtForwardSm", len(mts))
	}
	tpdu := mts[0].rp.UserData
	if tpdu[0]&0x03 != 0 || !bytes.Contains(tpdu, []byte{0xe8, 0x32, 0x9b, 0xfd, 0x06}) {
		t.Errorf("TPDU % x is not the SMS-DELIVER of \"hello\"", tpdu)
	}
	if n := outcomeTotal(h.router.metrics.Stage, stageDelivered); n != 1 {
		t.Errorf("delivered %v", n)
	}
	if v := testutil.ToFloat64(h.router.metrics.Stage.messages.WithLabelValues(stageDelivered, PathSMSF)); v != 1 {
		t.Errorf("delivered on path smsf: %v", v)
	}
}

// MT via IMS first; the IP-SM-GW does not have the UE, so the SMSF (NAS)
// takes it in the same attempt.
func TestFiveG_IMSThenNAS(t *testing.T) {
	h := startFiveG(t, nil)
	const dest = "99910000202"
	ri := smsfOnly(dest)
	ri.IPSMGW = &sbi.IPSMGWInfo{IPSMGWRegistration: &sbi.IPSMGWRegistration{NFInstanceID: ipsmgwID, IPSMGWSbiSupInd: true}}
	h.core.udmPlans["msisdn-"+dest] = []udmAnswer{{ri: ri}}
	h.core.mtPlans["ipsmgw|msisdn-"+dest] = []smsfAnswer{{status: 404, cause: sbi.CauseRoutingInfoNotFound}}
	h.core.mtPlans["smsf|"+testSupi(dest)] = []smsfAnswer{{rpdu: "02MR"}}
	id := h.submit(t, dest)
	if d := h.receipt(t, id, 10*time.Second); stat(d) != "DELIVRD" || string(d.TLVs[tagDeliveryPath]) != "smsf/3gpp/"+smsfID {
		t.Fatalf("receipt %q %q", d.Payload, d.TLVs[tagDeliveryPath])
	}
	if len(h.core.received("ipsmgw", "msisdn-"+dest)) != 1 || len(h.core.received("smsf", testSupi(dest))) != 1 {
		t.Fatalf("IP-SM-GW then SMSF: %+v", h.core.mts)
	}
	// IMS delivers when it can; NAS is not tried then.
	const dest2 = "99910000203"
	ri2 := smsfOnly(dest2)
	ri2.IPSMGW = ri.IPSMGW
	h.core.udmPlans["msisdn-"+dest2] = []udmAnswer{{ri: ri2}}
	h.core.mtPlans["ipsmgw|msisdn-"+dest2] = []smsfAnswer{{rpdu: "02MR"}}
	id = h.submit(t, dest2)
	if d := h.receipt(t, id, 10*time.Second); stat(d) != "DELIVRD" || !strings.HasPrefix(string(d.TLVs[tagDeliveryPath]), "ipsmgw/") {
		t.Fatalf("receipt %q %q", d.Payload, d.TLVs[tagDeliveryPath])
	}
	if len(h.core.received("smsf", testSupi(dest2))) != 0 {
		t.Error("the SMSF was tried after the IP-SM-GW delivered")
	}
}

// A subscriber the UDM does not know goes to the route's next pool, the MAP
// path, in the same attempt.
func TestFiveG_UnknownInUDMFallsBackToMAP(t *testing.T) {
	h := startFiveG(t, nil)
	const dest = "99910000204"
	id := h.submit(t, dest) // the fake UDM answers USER_NOT_FOUND by default
	if d := h.receipt(t, id, 10*time.Second); stat(d) != "DELIVRD" {
		t.Fatalf("receipt %q", d.Payload)
	}
	if len(h.ss7.submits(dest)) != 1 {
		t.Fatalf("ss7-gateway got %d", len(h.ss7.submits(dest)))
	}
	if v := testutil.ToFloat64(h.router.metrics.PathFallback.WithLabelValues(FiveGPoolName, "ss7", FallbackUnknownUser)); v != 1 {
		t.Errorf("fallback counted %v", v)
	}
	if v := testutil.ToFloat64(h.router.metrics.Stage.messages.WithLabelValues(stageDelivered, PathMAP)); v != 1 {
		t.Errorf("delivered on path map: %v", v)
	}

	// Without a next pool the UDM's answer is the result: unknown subscriber.
	h.route(FiveGPoolName)
	const dest2 = "99910000205"
	id = h.submit(t, dest2)
	d := h.receipt(t, id, 10*time.Second)
	if stat(d) != "UNDELIV" || !bytes.Equal(d.TLVs[smpp.TagNetworkErrorCode], []byte{3, 0, 1}) {
		t.Fatalf("receipt %q %v", d.Payload, d.TLVs)
	}
	cause := d.TLVs[tagFailureCause]
	if len(cause) != 7 || cause[0] != stageLookup || cause[1] != classPermanent || cause[2] != layerSBI || binary.BigEndian.Uint16(cause[3:]) != 404 {
		t.Errorf("0x1401 % x", cause)
	}
}

// The handset's memory is full: the message waits, the module subscribes at
// the UDM, and the notification releases it.
func TestFiveG_MemoryFullAlertFromUDM(t *testing.T) {
	h := startFiveG(t, nil)
	const dest = "99910000206"
	h.core.udmPlans["msisdn-"+dest] = []udmAnswer{{ri: smsfOnly(dest)}}
	h.core.mtPlans["smsf|"+testSupi(dest)] = []smsfAnswer{{rpdu: "04MR0116"}, {rpdu: "02MR"}}
	id := h.submit(t, dest)
	waitUntil(t, "the message waits for the handset", func() bool { return h.router.stageFill().queues[queueCoverage] == 1 })
	h.core.mu.Lock()
	cb := h.core.callbacks["msisdn-"+dest]
	h.core.mu.Unlock()
	if cb == "" || !h.g.subs.has("msisdn-"+dest) {
		t.Fatal("no subscription at the UDM")
	}
	if v := testutil.ToFloat64(h.router.metrics.Stage.messages.WithLabelValues(stageFailed, PathSMSF)); v != 1 {
		t.Errorf("failed on path smsf: %v", v)
	}
	// The UDM notifies the callback over HTTP/2.
	c := sbi.NewClient(sbi.ClientOptions{})
	rep := []sbi.MonitoringReport{{ReferenceID: 2, EventType: sbi.EventUEMemoryAvailableForSM, TimeStamp: time.Now().UTC().Format(time.RFC3339)}}
	if _, err := c.JSON(context.Background(), &sbi.Request{Op: "notify", Method: http.MethodPost, URL: cb, Consumer: sbi.Consumer{NFType: sbi.NFTypeUDM}}, rep, nil); err != nil {
		t.Fatal(err)
	}
	if d := h.receipt(t, id, alertSpread+10*time.Second); stat(d) != "DELIVRD" {
		t.Fatalf("receipt %q", d.Payload)
	}
	if h.g.subs.has("msisdn-" + dest) {
		t.Error("the subscription is still open after its report")
	}
	// A second notification for the same subscription is unknown.
	if _, err := c.JSON(context.Background(), &sbi.Request{Op: "notify", Method: http.MethodPost, URL: cb}, rep, nil); sbi.AsError(err) == nil || sbi.AsError(err).Status != 404 {
		t.Errorf("repeated notification: %v", err)
	}
}

// Errors: a payload the SMSF refuses is permanent; a delivery without an
// answer is unknown and not sent again; an absent subscriber without a
// next pool waits and is retried; a SIM data download error is permanent
// and its report (the PoR) reaches the sender.
func TestFiveG_Errors(t *testing.T) {
	h := startFiveG(t, func(c *FiveGConfig) { c.RequestAlert = false })
	h.route(FiveGPoolName)
	plan := func(dest string, a ...smsfAnswer) {
		h.core.udmPlans["msisdn-"+dest] = []udmAnswer{{ri: smsfOnly(dest)}}
		h.core.mtPlans["smsf|"+testSupi(dest)] = a
	}
	const refused, silent, away, simErr = "99910000210", "99910000211", "99910000212", "99910000213"
	const gwTimeout, otherMR = "99910000214", "99910000215"
	plan(refused, smsfAnswer{status: 400, cause: sbi.CauseSMSPayloadError})
	plan(silent, smsfAnswer{hang: true})
	plan(away, smsfAnswer{status: 504, cause: sbi.CauseUENotReachable}, smsfAnswer{rpdu: "02MR"})
	plan(simErr, smsfAnswer{rpdu: "04MR016f" + "4103" + "00d5aa"})
	plan(gwTimeout, smsfAnswer{status: 504, cause: sbi.CauseTimedOutRequest}, smsfAnswer{rpdu: "02MR"})
	plan(otherMR, smsfAnswer{rpdu: "02ff"}, smsfAnswer{rpdu: "02MR"})
	ids := map[string]string{}
	for _, d := range []string{refused, silent, away, simErr, gwTimeout, otherMR} {
		ids[d] = h.submit(t, d)
	}
	got := h.collect(6, 20*time.Second)
	check := func(dest, want string) *smpp.Deliver {
		d := got[ids[dest]]
		if d == nil || stat(d) != want {
			t.Errorf("%s: receipt %v, want %s", dest, d, want)
			return nil
		}
		return d
	}
	if d := check(refused, "UNDELIV"); d != nil {
		if c := d.TLVs[tagFailureCause]; len(c) != 7 || c[0] != stageDelivery || c[2] != layerSBI || binary.BigEndian.Uint16(c[3:]) != 400 {
			t.Errorf("0x1401 % x", c)
		}
	}
	check(silent, "UNKNOWN")
	if n := len(h.core.received("smsf", testSupi(silent))); n != 1 {
		t.Errorf("an unknown outcome was sent %d times", n)
	}
	check(away, "DELIVRD")
	// A gateway timeout without a UE cause and an RP-ACK for another
	// RP-DATA may come after the UE got the message: unknown, never again.
	for _, d := range []string{gwTimeout, otherMR} {
		check(d, "UNKNOWN")
		if n := len(h.core.received("smsf", testSupi(d))); n != 1 {
			t.Errorf("%s sent %d times", d, n)
		}
	}
	if n := len(h.core.received("smsf", testSupi(away))); n != 2 {
		t.Errorf("absent: %d attempts, want 2", n)
	}
	if d := check(simErr, "UNDELIV"); d != nil {
		if !bytes.Equal(d.TLVs[tagDeliverReport], []byte{0x00, 0xd5, 0xaa}) {
			t.Errorf("PoR of the failure % x", d.TLVs[tagDeliverReport])
		}
		if c := d.TLVs[tagFailureCause]; len(c) != 7 || c[2] != layerRP || binary.BigEndian.Uint16(c[3:]) != 111 || binary.BigEndian.Uint16(c[5:]) != 0xd5 {
			t.Errorf("0x1401 % x", c)
		}
	}
}

// MO: an RP-DATA with an SMS-SUBMIT goes north as deliver_sm from the UE's
// MSISDN (from the UDM by SUPI); the answer is the RP-ACK. TP-SRR brings an
// SMS-STATUS-REPORT back to the UE through the SMSF.
func TestFiveG_MO(t *testing.T) {
	h := startFiveG(t, nil)
	const ue = "99910000220"
	supi := testSupi(ue)
	h.core.udmPlans["msisdn-"+ue] = []udmAnswer{{ri: smsfOnly(ue)}}
	h.core.mtPlans["smsf|"+supi] = []smsfAnswer{{rpdu: "02MR"}}
	// SMS-SUBMIT, TP-SRR, MR 0x2a, to 1234, 7-bit "hi". RP-OA names another
	// number, which must not become the sender.
	submit, _ := hex.DecodeString("21" + "2a" + "048121430000" + "02" + "e834")
	rpdu, _ := sbi.EncodeRPData(sbi.RPDataMSToNet, 5, "99911112222", 1, 1, testSC, 1, 1, submit)
	cp, _ := sbi.EncodeCPData(0, rpdu)
	mo := func(supi string, payload []byte) (*sbi.Response, error) {
		jb, _ := json.Marshal(sbi.SmsData{SmsPayload: sbi.RefToBinaryData{ContentID: "mo"}})
		ct, body, _ := sbi.EncodeMultipart(jb, sbi.ContentTypeSMS, "mo", payload)
		return sbi.NewClient(sbi.ClientOptions{}).Do(context.Background(), &sbi.Request{Op: "MoForwardSm", Method: http.MethodPost,
			URL: h.g.cfg.sbiRoot() + "/niwmsc-smservice/v1/mo-sm-infos/" + supi + "/sendsms", ContentType: ct, Body: body,
			Consumer: sbi.Consumer{NFType: sbi.NFTypeSMSF}})
	}
	resp, err := mo(supi, cp)
	if err != nil {
		t.Fatal(err)
	}
	report, err := sbi.DeliveryReport(resp.Header.Get("Content-Type"), resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	rp, wrapped, ti, err := sbi.UnwrapRPDU(report)
	if err != nil || !wrapped || ti != 0x08 || !bytes.Equal(rp, []byte{sbi.RPAckNetToMS, 5}) {
		t.Fatalf("delivery report % x (%v %d %v)", report, wrapped, ti, err)
	}
	select {
	case d := <-h.got:
		if d.SourceAddr != ue || d.DestAddr != "1234" || string(d.Payload) != "hi" || smpp.IsDLR(d.ESMClass) {
			t.Fatalf("MO deliver_sm from %s to %s %q", d.SourceAddr, d.DestAddr, d.Payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no MO at the engine")
	}
	waitUntil(t, "the status report reaches the UE", func() bool { return len(h.core.received("smsf", supi)) == 1 })
	sr := h.core.received("smsf", supi)[0].rp.UserData
	if sr[0]&0x03 != 0x02 || sr[1] != 0x2a || sr[len(sr)-1] != 0x00 {
		t.Errorf("SMS-STATUS-REPORT % x", sr)
	}

	// Errors of MoForwardSm (TS 29.579 6.1.7.3).
	other, _ := sbi.EncodeRPData(sbi.RPDataMSToNet, 6, "", 0, 0, "12345", 1, 1, submit)
	cases := []struct {
		name, supi string
		payload    []byte
		status     int
		cause      string
	}{
		{"other service centre", supi, other, 403, sbi.CauseUnknownSCAddress},
		{"not an RP-DATA", supi, []byte{sbi.RPAckMSToNet, 1}, 400, sbi.CauseSMSPayloadError},
		{"unknown SUPI", "imsi-999990000000001", rpdu, 403, sbi.CauseUserNotServiceCenter},
		{"command", supi, mustRP(t, "02"+"2a"+"00"+"00"+"04"+"048121430000"), 403, sbi.CauseFacilityNotSupported},
	}
	for _, c := range cases {
		_, err := mo(c.supi, c.payload)
		if e := sbi.AsError(err); e == nil || e.Status != c.status || e.Cause() != c.cause {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// No binary part at all.
	_, err = sbi.NewClient(sbi.ClientOptions{}).JSON(context.Background(), &sbi.Request{Op: "MoForwardSm", Method: http.MethodPost,
		URL: h.g.cfg.sbiRoot() + "/niwmsc-smservice/v1/mo-sm-infos/" + supi + "/sendsms"}, sbi.SmsData{SmsPayload: sbi.RefToBinaryData{ContentID: "x"}}, nil)
	if e := sbi.AsError(err); e == nil || e.Status != 400 || e.Cause() != sbi.CauseSMSPayloadMissing {
		t.Errorf("missing payload: %v", err)
	}
}

func mustRP(t *testing.T, tpduHex string) []byte {
	tpdu, _ := hex.DecodeString(tpduHex)
	b, err := sbi.EncodeRPData(sbi.RPDataMSToNet, 7, "", 0, 0, testSC, 1, 1, tpdu)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Both NF instances register with the NRF, send heartbeats at the NRF's
// timer, discover the UDM and SMSF there, and deregister at stop.
func TestFiveG_NRF(t *testing.T) {
	h := startFiveG(t, nil)
	waitUntil(t, "two registrations and heartbeats", func() bool {
		h.core.mu.Lock()
		defer h.core.mu.Unlock()
		return len(h.core.registered) == 2 && h.core.heartbeats[h.g.cfg.GMSCInstanceID] > 0 && h.core.heartbeats[h.g.cfg.IWMSCInstanceID] > 0
	})
	h.core.mu.Lock()
	iw := h.core.registered[sbi.NFTypeSMSIWMSC]
	h.core.mu.Unlock()
	svc := iw.Services()
	if len(svc) != 1 || svc[0].ServiceName != sbi.ServiceNiwmscSMS || len(svc[0].IPEndPoints) != 1 || iw.IwmscInfo == nil || iw.IwmscInfo.ScNumber != testSC || len(iw.IPv4Addresses) != 1 {
		t.Fatalf("SMS-IWMSC profile %+v", iw)
	}
	for _, s := range h.g.nfStates() {
		if !s.Registered {
			t.Errorf("%s not registered: %+v", s.NFType, s)
		}
	}
	h.g.Stop()
	h.core.mu.Lock()
	defer h.core.mu.Unlock()
	if h.core.deregisters != 2 {
		t.Errorf("deregistrations %d", h.core.deregisters)
	}
}

// restartNRF empties the NRF's register, as a restart does.
func (c *fakeCore) restartNRF() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.registered)
	clear(c.heartbeats)
}

func (c *fakeCore) instances() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.registered)
}

// An NRF that restarted gets both instances again: at the next heartbeat at
// the latest, whose time go-smsc proposes; at once when a request to the NRF
// fails or finds nobody. Many such requests make few heartbeats.
func TestFiveG_NRFRestart(t *testing.T) {
	registered := func(h *fiveGHarness) {
		t.Helper()
		waitUntil(t, "two registrations", func() bool { return h.core.instances() == 2 })
		waitUntil(t, "the module knows", func() bool {
			for _, s := range h.g.nfStates() {
				if !s.Registered || s.HeartbeatSec == 0 {
					return false
				}
			}
			return true
		})
	}
	t.Run("heartbeat", func(t *testing.T) {
		core := newFakeCore(t)
		core.timer = 0
		h := startFiveGOn(t, core, func(c *FiveGConfig) { c.Heartbeat = 2 * time.Second })
		registered(h)
		core.restartNRF()
		start := time.Now()
		waitUntil(t, "registered again", func() bool { return core.instances() == 2 })
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("registered again after %s, the heartbeat is 2 s", d)
		}
	})
	for name, ask := range map[string]func(h *fiveGHarness) error{
		"discovery finds nobody": func(h *fiveGHarness) error {
			_, _, err := h.g.discover(h.ctx, h.g.gmsc, sbi.NFTypeUDM, "nudm-uecm", "", "msisdn-1", "")
			return err
		},
		"token refused": func(h *fiveGHarness) error {
			_, err := h.g.client.Do(h.ctx, &sbi.Request{Op: "x", Method: http.MethodGet, URL: h.core.udm.URL, Consumer: h.g.gmsc,
				TargetNFType: sbi.NFTypeUDM, Scope: "nudm-uecm"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			core := newFakeCore(t)
			core.timer, core.nobody = 600, true // no heartbeat in this test but the ones asked for
			h := startFiveGOn(t, core, func(c *FiveGConfig) {
				if name == "token refused" {
					_, file := nrfKeyFile(t)
					c.OAuth2, c.NRFKeys, c.SBIOpen = true, file, false
				}
			})
			registered(h)
			core.restartNRF()
			start := time.Now()
			for core.instances() < 2 && time.Since(start) < 5*time.Second {
				if ask(h) == nil {
					t.Fatal("the request to the NRF worked")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("registered again after %s", d)
			}
			for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				_ = ask(h)
			}
			core.mu.Lock()
			defer core.mu.Unlock()
			if n := core.heartbeats[h.g.cfg.GMSCInstanceID]; n < 1 || n > 5 {
				t.Errorf("%d heartbeats", n)
			}
		})
	}
}

// Configuration errors stop the start.
func TestFiveG_ConfigValidation(t *testing.T) {
	ok := FiveGConfig{SBIAddr: "127.0.0.1:7777", SCAddress: testSC, UDMURI: "http://127.0.0.1:1", PeerScheme: "https",
		DomainOrder: []string{"ims", "nas"}, AccessOrder: []string{"3gpp"}, FallbackOn: []string{"no_udm"}, MTPayload: "rp",
		Heartbeat: 10 * time.Second, Timeout: time.Second, MTTimeout: time.Second, AlertTTL: time.Hour, Window: 1, ReportStatus: "never", SBIOpen: true}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*FiveGConfig){
		"no SC":             func(c *FiveGConfig) { c.SCAddress = "" },
		"no UDM":            func(c *FiveGConfig) { c.UDMURI = "" },
		"oauth without NRF": func(c *FiveGConfig) { c.OAuth2, c.NRFKeys, c.SBIOpen = true, "nrf.pem", false },
		"oauth without key": func(c *FiveGConfig) { c.OAuth2, c.NRFURI, c.SBIOpen = true, "http://127.0.0.1:1", false },
		"oauth and open":    func(c *FiveGConfig) { c.OAuth2, c.NRFURI, c.NRFKeys = true, "http://127.0.0.1:1", "nrf.pem" },
		"mTLS and open":     func(c *FiveGConfig) { c.TLSCertFile, c.TLSKeyFile, c.ClientCAFile = "a", "b", "c" },
		"key without oauth": func(c *FiveGConfig) { c.NRFKeys = "nrf.pem" },
		"not protected":     func(c *FiveGConfig) { c.SBIOpen = false },
		"wildcard no URI":   func(c *FiveGConfig) { c.SBIAddr = ":7777" },
		"bad domain":        func(c *FiveGConfig) { c.DomainOrder = []string{"ims", "cs"} },
		"twice":             func(c *FiveGConfig) { c.DomainOrder = []string{"nas", "nas"} },
		"bad fallback":      func(c *FiveGConfig) { c.FallbackOn = []string{"always"} },
		"none with others":  func(c *FiveGConfig) { c.FallbackOn = []string{"none", "absent"} },
		"payload":           func(c *FiveGConfig) { c.MTPayload = "tpdu" },
		"instance id":       func(c *FiveGConfig) { c.GMSCInstanceID = "gmsc-1" },
		"same instance ids": func(c *FiveGConfig) { c.GMSCInstanceID, c.IWMSCInstanceID = smsfID, smsfID },
		"cert without key":  func(c *FiveGConfig) { c.TLSCertFile = "x.pem" },
		"retry schedule":    func(c *FiveGConfig) { c.RetryScheduleSec = []int{0} },
		"report":            func(c *FiveGConfig) { c.ReportStatus = "always" },
		"PLMN":              func(c *FiveGConfig) { c.PLMN = "00101" },
		"heartbeat":         func(c *FiveGConfig) { c.NRFURI, c.Heartbeat = "http://127.0.0.1:1", 500*time.Millisecond },
		"NRF URI":           func(c *FiveGConfig) { c.NRFURI = "nrf:7777" },
	} {
		c := ok
		c.DomainOrder = append([]string(nil), ok.DomainOrder...)
		edit(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, edit := range map[string]func(*FiveGConfig){
		"OAuth2":     func(c *FiveGConfig) { c.OAuth2, c.NRFURI, c.NRFKeys = true, "http://127.0.0.1:1", "nrf.pem" },
		"mutual TLS": func(c *FiveGConfig) { c.TLSCertFile, c.TLSKeyFile, c.ClientCAFile = "a", "b", "c" },
	} {
		c := ok
		c.SBIOpen = false
		edit(&c)
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := parseStaticPeer("SMSF/" + smsfID + "=http://127.0.0.1:7777"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"SMSF", "AMF=http://x", "SMSF=ftp://x", "SMSF=http://x?a=1"} {
		if _, err := parseStaticPeer(bad); err == nil {
			t.Errorf("peer %q accepted", bad)
		}
	}
	// h2c on a public address is refused.
	g := &FiveG{cfg: ok}
	g.cfg.SBIAddr = "192.0.2.1:7777"
	if err := g.checkPlaintext(); err == nil {
		t.Error("h2c on a public address")
	}
	g.cfg.PlaintextCIDRs = []string{"192.0.2.0/24"}
	if err := g.checkPlaintext(); err != nil {
		t.Error(err)
	}
}

// Domain selection follows the configured order, skips nodes without SBI
// support and reports them.
func TestFiveG_SelectTargets(t *testing.T) {
	g := &FiveG{cfg: FiveGConfig{DomainOrder: []string{DomainNAS, DomainIMS}, AccessOrder: []string{"non3gpp", "3gpp"}}}
	ri := &sbi.RoutingInfoSmResponse{
		Smsf3Gpp:    &sbi.SmsfRegistration{SmsfInstanceID: "a", SmsfSbiSupInd: true},
		SmsfNon3Gpp: &sbi.SmsfRegistration{SmsfInstanceID: "b", SmsfSbiSupInd: true},
		IPSMGW:      &sbi.IPSMGWInfo{IPSMGWRegistration: &sbi.IPSMGWRegistration{IPSMGWFqdn: "ipsmgw.example", IPSMGWSbiSupInd: true}},
	}
	ts, notSBI := g.selectTargets(ri)
	var got []string
	for _, t := range ts {
		got = append(got, t.String())
	}
	if strings.Join(got, " ") != "smsf/non3gpp/b smsf/3gpp/a ipsmgw/ipsmgw.example" || notSBI {
		t.Fatalf("targets %v %v", got, notSBI)
	}
	ri.Smsf3Gpp.SmsfSbiSupInd, ri.SmsfNon3Gpp.SmsfSbiSupInd, ri.IPSMGW.IPSMGWRegistration.IPSMGWSbiSupInd = false, false, false
	if ts, notSBI = g.selectTargets(ri); len(ts) != 0 || !notSBI {
		t.Fatalf("legacy nodes: %v %v", ts, notSBI)
	}
	ri = &sbi.RoutingInfoSmResponse{Smsf3Gpp: &sbi.SmsfRegistration{SmsfInstanceID: "a", SmsfSbiSupInd: true}, SMSRouter: &sbi.SMSRouterInfo{RouterFqdn: "router.example"}}
	if ts, _ = g.selectTargets(ri); len(ts) != 1 || ts[0].kind != sbi.TargetSMSRouter {
		t.Fatalf("SMS Router: %v", ts)
	}
}

// Parallel failures for one subscriber make one subscription at the UDM.
func TestFiveG_OneSubscriptionPerSubscriber(t *testing.T) {
	h := startFiveG(t, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			h.g.subscribe(ctx, "msisdn-99910000230", true)
		}()
	}
	wg.Wait()
	h.core.mu.Lock()
	n := h.core.subscribed
	h.core.mu.Unlock()
	if n != 1 || h.g.subs.count() != 1 {
		t.Fatalf("%d subscriptions at the UDM, %d here", n, h.g.subs.count())
	}
}

// An MO that no client takes and that cannot be stored is not acknowledged.
func TestRouteMO_NotKeptIsAnError(t *testing.T) {
	r := NewRouter(nil, newTestMetrics(), Config{}, zaptest.NewLogger(t))
	r.SetServer(NewServer(Config{}, nil, newTestMetrics(), zaptest.NewLogger(t)))
	d, err := smpp.ParseDeliver(buildMODeliverSM("99910000231", &smsSubmit{DestAddr: "1234", DestTON: 1, DestNPI: 1, UserData: []byte("hi")}))
	if err != nil {
		t.Fatal(err)
	}
	if delivered, err := r.RouteMO(d); delivered || err == nil {
		t.Fatalf("delivered %v err %v", delivered, err)
	}
}
