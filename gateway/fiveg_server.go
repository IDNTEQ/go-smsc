package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/sbi"
	"github.com/idnteq/go-smsc/smpp"
)

// The SBI server of the 5G module: Niwmsc_SMService_MoForwardSm (TS 29.579)
// for the SMSF and IP-SM-GW, and the callback of the UDM's event
// notifications.

// eeCallbackPath is where the UDM notifies a subscription; the last segment
// is a random token per subscription.
const eeCallbackPath = "/sms-gmsc-callbacks/v1/ee-notify/"

// maxSBIBody bounds a request body.
const maxSBIBody = 64 << 10

func (g *FiveG) routes() http.Handler {
	mux := http.NewServeMux()
	var mo http.Handler = http.HandlerFunc(g.handleMO)
	if g.tokens != nil {
		mo = g.tokens.Protect(sbi.ServiceNiwmscSMS, g.cfg.sbiRoot()+"/"+sbi.ServiceNiwmscSMS+"/v1", mo, func(r *http.Request, err error) {
			g.m.moOutcome("unauthorized")
			g.logger.Warn("5G MO refused: access token", zap.String("remote", r.RemoteAddr),
				zap.String("user_agent", r.UserAgent()), zap.Error(err))
		})
	}
	mux.Handle("POST "+sbi.MOURLPath, mo)
	// A notification carries no access token (TS 29.500 6.7.3): the random
	// token of the subscription in its path stands for it.
	mux.HandleFunc("POST "+eeCallbackPath+"{token}", g.handleEENotify)
	return mux
}

// handleMO is MoForwardSm: an RP-DATA (or a CP-DATA around it) with an
// SMS-SUBMIT from the UE goes north as an MO deliver_sm. The answer is the
// delivery report: RP-ACK, or an application error the SMSF turns into
// RP-ERROR (TS 23.540 table 5.3.2-2).
func (g *FiveG) handleMO(w http.ResponseWriter, r *http.Request) {
	supi := r.PathValue("supi")
	fail := func(status int, cause, outcome, detail string) {
		g.m.moOutcome(outcome)
		g.logger.Info("5G MO refused", zap.String("supi", supi), zap.String("cause", cause), zap.String("detail", detail))
		sbi.WriteProblem(w, status, cause, detail)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSBIBody))
	if err != nil {
		fail(http.StatusRequestEntityTooLarge, sbi.CauseSMSPayloadError, "malformed", "body too long")
		return
	}
	mp, err := sbi.ParseMultipart(r.Header.Get("Content-Type"), body)
	if err != nil {
		fail(http.StatusBadRequest, sbi.CauseSMSPayloadError, "malformed", err.Error())
		return
	}
	var sd sbi.SmsData
	if err := json.Unmarshal(mp.JSON, &sd); err != nil {
		fail(http.StatusBadRequest, sbi.CauseSMSPayloadError, "malformed", "SmsData: "+err.Error())
		return
	}
	part, ok := mp.Part(&sd.SmsPayload)
	if sd.SmsPayload.ContentID == "" || !ok || len(part.Data) == 0 {
		fail(http.StatusBadRequest, sbi.CauseSMSPayloadMissing, "malformed", "no SMS payload")
		return
	}
	rpdu, wrapped, ti, err := sbi.UnwrapRPDU(part.Data)
	var rp *sbi.RPMessage
	if err == nil {
		rp, err = sbi.DecodeRP(rpdu)
	}
	if err == nil && rp.MTI != sbi.RPDataMSToNet {
		err = errors.New("not an RP-DATA from the UE")
	}
	if err != nil {
		fail(http.StatusBadRequest, sbi.CauseSMSPayloadError, "malformed", err.Error())
		return
	}
	if rp.DA != g.cfg.SCAddress {
		fail(http.StatusForbidden, sbi.CauseUnknownSCAddress, "unknown_sc", "service centre "+rp.DA+" is not "+g.cfg.SCAddress)
		return
	}
	tpdu := rp.UserData
	if len(tpdu) > 0 && tpdu[0]&0x03 == 0x02 {
		fail(http.StatusForbidden, sbi.CauseFacilityNotSupported, "command", "SMS-COMMAND is not supported")
		return
	}
	sub, err := parseSMSSubmit(tpdu)
	if err != nil {
		fail(http.StatusBadRequest, sbi.CauseSMSPayloadError, "malformed", err.Error())
		return
	}
	// The sender is the subscriber of the resource's SUPI. RP-OA of an
	// RP-DATA from the UE is empty (TS 24.011 7.3.1.2) and is not trusted.
	ctx, cancel := context.WithTimeout(r.Context(), g.cfg.Timeout)
	msisdn, err := g.msisdnOf(ctx, supi)
	cancel()
	if err != nil {
		fail(http.StatusForbidden, sbi.CauseUserNotServiceCenter, "unknown_user", "no MSISDN for "+supi+": "+err.Error())
		return
	}
	d, err := smpp.ParseDeliver(buildMODeliverSM(msisdn, sub))
	if err != nil || g.mo == nil {
		fail(http.StatusForbidden, sbi.CauseFacilityNotSupported, "refused", "cannot build the MO deliver_sm")
		return
	}
	// Answered with RP-ACK only when a client took the MO or it is stored.
	delivered, err := g.mo(d)
	if err != nil {
		fail(http.StatusForbidden, sbi.CauseSCCongestion, "congestion", err.Error())
		return
	}
	ack, _ := sbi.EncodeRPAck(sbi.RPAckNetToMS, rp.MR, nil)
	if wrapped {
		// The answer belongs to the UE's transaction: TI flag set (TS 24.007 11.2.3.1.3).
		ack, _ = sbi.EncodeCPData(ti^0x08, ack)
	}
	jb, _ := json.Marshal(sbi.SmsDeliveryData{SmsPayload: sbi.RefToBinaryData{ContentID: sbi.SMSContentID}})
	ct, out, err := sbi.EncodeMultipart(jb, sbi.ContentTypeSMS, sbi.SMSContentID, ack)
	if err != nil {
		fail(http.StatusInternalServerError, sbi.CauseUnspecifiedNFFailure, "error", err.Error())
		return
	}
	outcome := "forwarded"
	if !delivered {
		outcome = "queued"
	}
	g.m.moOutcome(outcome)
	g.logger.Info("5G MO", zap.String("supi", supi), zap.String("msisdn", msisdn), zap.String("dest", sub.DestAddr), zap.Bool("delivered", delivered))
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)

	if sub.SRR && delivered && g.cfg.MOReport && len(tpdu) > 1 {
		g.statusReport(msisdn, tpdu[1], sub)
	}
}

// statusReport sends the UE an SMS-STATUS-REPORT for an SMS-SUBMIT that asked
// for one (TP-SRR) once a client took it: "short message received by the SME"
// (TS 23.040 9.2.2.3, TP-ST 0). One attempt; a failure is logged.
func (g *FiveG) statusReport(msisdn string, mr byte, sub *smsSubmit) {
	ra, err := encodeAddress(sub.DestAddr, sub.DestTON, sub.DestNPI)
	if err != nil {
		return
	}
	now := time.Now()
	tpdu := []byte{0x06, mr} // TP-MTI SMS-STATUS-REPORT, TP-MMS: no more messages, TP-SRQ 0
	tpdu = append(tpdu, ra...)
	tpdu = append(tpdu, encodeSCTS(now)...) // TP-SCTS
	tpdu = append(tpdu, encodeSCTS(now)...) // TP-DT
	tpdu = append(tpdu, 0x00)               // TP-ST: received by the SME
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		ctx, cancel := context.WithTimeout(g.ctx, g.cfg.MTTimeout+3*g.cfg.Timeout)
		defer cancel()
		select {
		case g.window <- struct{}{}:
			defer func() { <-g.window }()
		default:
			g.logger.Info("5G status report not sent: too many messages in progress", zap.String("msisdn", msisdn))
			return
		}
		res := g.deliverMT(ctx, msisdn, nil, tpdu, false)
		if res.fail != nil {
			g.logger.Info("5G status report not delivered", zap.String("msisdn", msisdn), zap.String("reason", res.fail.text))
			return
		}
		g.logger.Info("5G status report delivered", zap.String("msisdn", msisdn), zap.Stringer("node", res.node))
	}()
}

// ---- event exposure (alerts) ----

// eeSubscriptions are the UDM subscriptions for handsets that are away.
type eeSubscriptions struct {
	mu      sync.Mutex
	byGPSI  map[string]*eeSub
	byToken map[string]*eeSub
}

type eeSub struct {
	gpsi, id, token, root string
	expires               time.Time
	overIP                bool     // it covers reachability over IP too
	refs                  []string // its monitoring configurations
	// retired: no longer wanted while the UDM still has it. Set before its id
	// was known, the request that creates it removes it.
	retired bool
}

func (s *eeSubscriptions) has(gpsi string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byGPSI[gpsi]
	return ok && time.Now().Before(e.expires)
}

func (s *eeSubscriptions) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byGPSI)
}

func (s *eeSubscriptions) remove(e *eeSub) {
	if s.byGPSI[e.gpsi] == e {
		delete(s.byGPSI, e.gpsi)
	}
	delete(s.byToken, e.token)
}

// overIP reports whether the return of a subscriber over SMS over IP matters:
// an IP-SM-GW serves it, or the UDM named no node at all and an IMS
// registration may be how it comes back (never when GW_5G_DOMAIN_ORDER leaves
// IMS out). For a subscriber with only an SMSF it does not: that event tells of
// a reachable UE "regardless of an SMSF being registered" (TS 29.503
// 6.4.6.3.8), too early for SMS over NAS.
func (g *FiveG) overIP(targets []target) bool {
	if len(targets) == 0 {
		return slices.Contains(g.cfg.DomainOrder, DomainIMS)
	}
	return slices.ContainsFunc(targets, func(t target) bool { return t.kind == sbi.TargetIPSMGW })
}

// monitoring is what a subscription asks for: memory available, reachable for
// SMS over NAS (through an SMSF) and over IP (through an IP-SM-GW).
func (g *FiveG) monitoring(overIP bool) map[string]sbi.MonitoringConfiguration {
	m := map[string]sbi.MonitoringConfiguration{"2": {EventType: sbi.EventUEMemoryAvailableForSM}}
	if slices.Contains(g.cfg.DomainOrder, DomainNAS) {
		m["1"] = sbi.MonitoringConfiguration{EventType: sbi.EventUEReachabilityForSMS, ReachabilityForSmsCfg: sbi.ReachabilityForSMSOverNAS}
	}
	if overIP {
		m["3"] = sbi.MonitoringConfiguration{EventType: sbi.EventUEReachabilityForSMS, ReachabilityForSmsCfg: sbi.ReachabilityForSMSOverIP}
	}
	return m
}

// subscribe asks the UDM to tell when the UE is reachable for SMS or has
// memory again (TS 23.540 5.1.5 step 11, 5.1.8), unless a subscription for it
// is open. overIP: also when it is reachable over SMS over IP; an open
// subscription without that is replaced. It reports whether one is open now.
func (g *FiveG) subscribe(ctx context.Context, gpsi string, overIP bool) bool {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return false
	}
	token := hex.EncodeToString(b)
	expires := time.Now().Add(g.cfg.AlertTTL)
	// One subscription per subscriber; its token is known before the UDM
	// can use it, so an early notification finds it.
	monitoring := g.monitoring(overIP)
	e := &eeSub{gpsi: gpsi, token: token, expires: expires, overIP: overIP, refs: slices.Collect(maps.Keys(monitoring))}
	g.subs.mu.Lock()
	old, ok := g.subs.byGPSI[gpsi]
	if ok && !time.Now().Before(old.expires) {
		g.subs.remove(old)
		old = nil
	}
	if old != nil && (old.overIP || !overIP) {
		g.subs.mu.Unlock()
		return true
	}
	// An old one that lacks something stays known by its token until the new
	// one is there.
	g.subs.byGPSI[gpsi] = e
	g.subs.byToken[token] = e
	g.subs.mu.Unlock()
	drop := func() {
		g.subs.mu.Lock()
		if g.subs.byToken[token] == e {
			g.subs.remove(e)
			if old != nil && g.subs.byToken[old.token] == old {
				g.subs.byGPSI[gpsi] = old
			}
		}
		g.subs.mu.Unlock()
	}
	sub := &sbi.EeSubscription{
		CallbackReference:        g.cfg.sbiRoot() + eeCallbackPath + token,
		MonitoringConfigurations: monitoring,
		ReportingOptions:         &sbi.ReportingOptions{MaxNumOfReports: 1, Expiry: expires.UTC().Format(time.RFC3339)},
	}
	root, source, err := g.udmRoot(ctx, g.gmsc, sbi.ServiceNudmEE, gpsi, "")
	if err != nil {
		drop()
		g.logger.Info("no UDM for the alert subscription", zap.String("gpsi", gpsi), zap.Error(err))
		return false
	}
	start := time.Now()
	id, _, err := (&sbi.UDM{Root: root, Client: g.client}).CreateEeSubscription(ctx, g.gmsc, gpsi, sub)
	g.peers.seen(sbi.NFTypeUDM, "", root, source, time.Since(start), err)
	g.m.request("Nudm_EventExposure_Subscribe", err)
	if err != nil {
		drop()
		g.logger.Info("alert subscription refused", zap.String("gpsi", gpsi), zap.Error(err))
		return false
	}
	g.subs.mu.Lock()
	e.id, e.root = id, root
	var ended []eeSub
	if e.retired {
		ended = append(ended, *e) // reported or replaced before the answer came
	}
	if old != nil && g.subs.byToken[old.token] == old {
		g.subs.remove(old)
		old.retired = true
		if old.id != "" {
			ended = append(ended, *old)
		}
	}
	n := len(g.subs.byGPSI)
	g.subs.mu.Unlock()
	for _, s := range ended {
		g.unsubscribe(ctx, s)
	}
	g.m.subscriptions.Set(float64(n))
	g.logger.Info("alert subscription at the UDM", zap.String("gpsi", gpsi), zap.String("subscription", id), zap.Bool("over_ip", overIP))
	return true
}

// handleEENotify takes the UDM's notification (an array of MonitoringReport):
// the handset can take SMS again, so the messages held for it are due.
func (g *FiveG) handleEENotify(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSBIBody))
	if err != nil {
		sbi.WriteProblem(w, http.StatusRequestEntityTooLarge, sbi.CauseMandatoryIEIncorrect, "body too long")
		return
	}
	var reports []sbi.MonitoringReport
	if err := json.Unmarshal(body, &reports); err != nil || len(reports) == 0 {
		sbi.WriteProblem(w, http.StatusBadRequest, sbi.CauseMandatoryIEIncorrect, "an array of MonitoringReport is expected")
		return
	}
	g.subs.mu.Lock()
	e := g.subs.byToken[token]
	var ended *eeSub
	if e != nil {
		// The first report is enough: the messages are released. maxNumOfReports
		// counts per event (TS 29.503 5.5.2.2.2), so the UDM keeps the
		// subscription while others are open, and we remove it.
		g.subs.remove(e)
		e.retired = slices.ContainsFunc(e.refs, func(ref string) bool {
			return !slices.ContainsFunc(reports, func(r sbi.MonitoringReport) bool { return strconv.Itoa(r.ReferenceID) == ref })
		})
		if e.retired && e.id != "" {
			c := *e
			ended = &c
		}
	}
	n := len(g.subs.byGPSI)
	g.subs.mu.Unlock()
	g.m.subscriptions.Set(float64(n))
	if e == nil {
		sbi.WriteProblem(w, http.StatusNotFound, sbi.CauseSubscriptionNotFound, "no such subscription")
		return
	}
	for _, rep := range reports {
		g.m.notifications.WithLabelValues(rep.EventType).Inc()
		g.m.inc("notify|" + rep.EventType)
	}
	w.WriteHeader(http.StatusNoContent)
	if ended != nil {
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			ctx, cancel := context.WithTimeout(g.ctx, g.cfg.Timeout)
			defer cancel()
			g.unsubscribe(ctx, *ended)
		}()
	}
	msisdn := strings.TrimPrefix(e.gpsi, "msisdn-")
	g.logger.Info("UDM: handset reachable for SMS", zap.String("msisdn", msisdn), zap.String("event", reports[0].EventType))
	if f := g.alert.Load(); f != nil {
		go (*f)(&smpp.Alert{SourceAddr: msisdn, Available: true})
	}
}

// sweepLoop drops expired subscriptions.
func (g *FiveG) sweepLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-t.C:
			now := time.Now()
			g.subs.mu.Lock()
			for _, e := range g.subs.byGPSI {
				if now.After(e.expires) {
					g.subs.remove(e)
				}
			}
			n := len(g.subs.byGPSI)
			g.subs.mu.Unlock()
			g.m.subscriptions.Set(float64(n))
		}
	}
}

// unsubscribeAll removes the open subscriptions at the UDM (at stop: their
// callbacks would find no one).
func (g *FiveG) unsubscribeAll(ctx context.Context) {
	g.subs.mu.Lock()
	all := make([]eeSub, 0, len(g.subs.byGPSI))
	for _, e := range g.subs.byGPSI {
		all = append(all, *e)
	}
	clear(g.subs.byGPSI)
	clear(g.subs.byToken)
	g.subs.mu.Unlock()
	for _, e := range all {
		if ctx.Err() != nil {
			return
		}
		if e.id == "" {
			continue // still being created; it expires at the UDM
		}
		g.unsubscribe(ctx, e)
	}
}

// unsubscribe removes a subscription at the UDM. One that fails expires there.
func (g *FiveG) unsubscribe(ctx context.Context, e eeSub) {
	err := (&sbi.UDM{Root: e.root, Client: g.client}).DeleteEeSubscription(ctx, g.gmsc, e.gpsi, e.id)
	g.m.request("Nudm_EventExposure_Unsubscribe", err)
	if err != nil {
		g.logger.Info("alert subscription not removed at the UDM", zap.String("gpsi", e.gpsi), zap.Error(err))
	}
}
