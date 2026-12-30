package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/sbi"
	"github.com/idnteq/go-smsc/smpp"
)

// MT delivery of the 5G module (TS 23.540 5.1): routing information from the
// UDM, domain selection, MtForwardSm to the IP-SM-GW or SMSF, and the answer
// turned into what a network gateway answers on SMPP (see ss7-gateway's
// docs/error-mapping.md): command_status, network_error_code,
// delivery_failure_reason, dpf_result, the SMS-DELIVER-REPORT in 0x1400 and
// the failure details in 0x1401.

// Vendor optional parameters of the responses and receipts.
const (
	tagFailureCause smpp.Tag = 0x1401 // stage, class, layer, code, detail (7 octets)
	tagDeliveryPath smpp.Tag = 0x1403 // ASCII: the node that took the message, e.g. "smsf/3gpp/<id>"
)

// Values of tagFailureCause.
const (
	stageLookup   = 1 // routing information (NRF, UDM)
	stageDelivery = 2 // MtForwardSm
	stageGateway  = 3 // go-smsc itself

	classTemporary = 1
	classPermanent = 2
	classUnknown   = 3

	layerGateway = 4
	layerSBI     = 5 // code: HTTP status; detail: the application error (sbiCauseCodes)
	layerRP      = 6 // code: RP-Cause of the handset; detail: TP-FCS, FFFF without
)

// sbiCauseCodes number the application errors in tagFailureCause.
var sbiCauseCodes = map[string]uint16{
	sbi.CauseUserNotFound: 1, sbi.CauseAbsentSubscriberSM: 2, sbi.CauseServiceNotProvisioned: 3,
	sbi.CauseServiceNotAllowed: 4, sbi.CauseContextNotFound: 5, sbi.CauseRoutingInfoNotFound: 6,
	sbi.CauseSMSPayloadMissing: 7, sbi.CauseSMSPayloadError: 8, sbi.CauseUENotReachable: 9,
	sbi.CauseNFCongestion: 10, sbi.CauseInsufficientResources: 11, sbi.CauseTargetNFNotReachable: 12,
	sbi.CauseTimedOutRequest: 13, sbi.CauseUnspecifiedNFFailure: 14,
}

// MAP errors (TS 29.002 17.6.6) reported in network_error_code (type GSM)
// for the equivalent 5G outcome, as TS 23.040 table 1 and the UDM's
// interworking (TS 29.503) relate them.
const (
	mapTeleserviceNotProv = 11
	mapCallBarred         = 13
	mapSMDeliveryFailure  = 32
	mapSystemFailure      = 34
)

// Gateway codes in tagFailureCause (layer 4), the same numbers ss7-gateway uses.
const (
	gwNotAvailable  = 301 // no node or peer could be reached
	gwNotE164       = 303
	gwDoesNotFit    = 304
	gwNoNode        = 305 // routing answer without a usable node
	gwTooMany       = 306
	gwInternalError = 399
)

// mtFailure is a failed attempt in SMPP terms.
type mtFailure struct {
	class  int
	status uint32
	dfr    int // delivery_failure_reason, -1 none
	// network_error_code: type GSM with this MAP error, else for layers SBI
	// and go-smsc type 8 (message centre specific) with code.
	mapErr       uint16
	stage, layer byte
	code, detail uint16
	text         string
	notServed    string // the GW_5G_FALLBACK_ON condition, "" if none
	awaitHandset bool   // absent or memory full: an alert can follow
	memory       bool   // the handset's memory is full
	report       []byte // the handset's SMS-DELIVER-REPORT
}

// mtResult is the end of one MT attempt.
type mtResult struct {
	path   string
	node   target
	report []byte
	fail   *mtFailure
}

func temporary(stage, layer byte, code, detail uint16, dfr int, text string) *mtFailure {
	return &mtFailure{class: classTemporary, status: smpp.StatusSysErr, dfr: dfr, stage: stage, layer: layer, code: code, detail: detail, text: text}
}

func permanent(status uint32, stage, layer byte, code, detail uint16, dfr int, text string) *mtFailure {
	return &mtFailure{class: classPermanent, status: status, dfr: dfr, stage: stage, layer: layer, code: code, detail: detail, text: text}
}

// submit delivers one MT message.
func (g *FiveG) submit(body []byte) (*smpp.SubmitResponse, string, error) {
	sm, err := parseSubmitSM(body)
	if err != nil {
		g.m.mtOutcome("gateway", "refused")
		return g.response(nil, &mtResult{path: PathFiveG, fail: permanent(smpp.StatusSubmitFail, stageGateway, layerGateway, gwDoesNotFit, 0xFFFF, failurePermanentDFR, "malformed submit_sm")}, false), PathFiveG, nil
	}
	alert := false
	if tlvs, err := smpp.SubmitTLVs(body); err == nil {
		if v, ok := tlvs.GetUint8(smpp.TagSetDPF); ok {
			alert = v == 1
		}
	}
	select {
	case g.window <- struct{}{}:
	default:
		f := temporary(stageGateway, layerGateway, gwTooMany, 0xFFFF, int(failureTemporary), "too many messages in progress (GW_5G_WINDOW)")
		f.status = smpp.StatusThrottled
		return g.response(sm, &mtResult{path: PathFiveG, fail: f}, false), PathFiveG, nil
	}
	defer func() { <-g.window }()

	submitted := time.Now()
	ctx, cancel := context.WithTimeout(g.ctx, g.cfg.MTTimeout+3*g.cfg.Timeout)
	defer cancel()
	msisdn := normalizeMSISDN(sm.DestAddr)
	res := g.deliverMT(ctx, msisdn, sm, nil, alert)
	resp := g.response(sm, res, alert)
	if res.fail == nil {
		g.emitReceipt(resp.MessageID, msisdn, sm, submitted, res)
	}
	return resp, res.path, nil
}

const failurePermanentDFR = int(failurePermanent)

// deliverMT delivers an SMS-DELIVER built from sm, or the given TPDU (a status
// report), to msisdn.
func (g *FiveG) deliverMT(ctx context.Context, msisdn string, sm *submitSM, tpdu []byte, alert bool) *mtResult {
	if msisdn == "" || len(msisdn) > 15 || !allDigits(msisdn) {
		g.m.mtOutcome("gateway", "refused")
		return &mtResult{path: PathFiveG, fail: permanent(smpp.StatusInvDstAdr, stageGateway, layerGateway, gwNotE164, 0xFFFF, int(1), "destination is not an E.164 number")}
	}
	if tpdu == nil {
		var err error
		if tpdu, err = buildSMSDeliver(sm, time.Now()); err != nil {
			g.m.mtOutcome("gateway", "refused")
			status := smpp.StatusSubmitFail
			switch {
			case errors.Is(err, errMsgTooLong):
				status = smpp.StatusInvMsgLen
			case errors.Is(err, errBadDataCoding):
				status = smpp.StatusInvDCS
			}
			return &mtResult{path: PathFiveG, fail: permanent(status, stageGateway, layerGateway, gwDoesNotFit, 0xFFFF, failurePermanentDFR, err.Error())}
		}
	}
	gpsi := sbi.GPSIOf(msisdn)

	// Routing information (TS 23.540 5.1.2 steps 2-4).
	ri, f := g.routingInfo(ctx, gpsi)
	if f != nil {
		if f.awaitHandset {
			g.afterAbsence(gpsi, f, nil, alert)
		}
		return &mtResult{path: PathFiveG, fail: f}
	}
	g.ids.put(ri.SUPI, msisdn)
	targets, notSBI := g.selectTargets(ri)
	if len(targets) == 0 {
		if notSBI {
			g.m.mtOutcome("udm", "not_sbi")
			f := temporary(stageLookup, layerGateway, gwNoNode, 0xFFFF, int(failureTemporary), "the nodes serving the subscriber do not support SMS over SBI (MAP or Diameter needed)")
			f.notServed = g.condition(FallbackNotSBI)
			return &mtResult{path: PathFiveG, fail: f}
		}
		g.m.mtOutcome("udm", "absent")
		f := absent(stageLookup, layerGateway, gwNoNode, 0xFFFF, "the UDM named no node that can take SMS")
		f.notServed = g.condition(FallbackAbsent)
		g.afterAbsence(gpsi, f, nil, alert)
		return &mtResult{path: PathFiveG, fail: f}
	}

	mr := byte(g.mr.Add(1))
	rpdu, err := sbi.EncodeRPData(sbi.RPDataNetToMS, mr, g.cfg.SCAddress, 1, 1, "", 0, 0, tpdu)
	if err != nil {
		return &mtResult{path: PathFiveG, fail: permanent(smpp.StatusSubmitFail, stageGateway, layerGateway, gwDoesNotFit, 0xFFFF, failurePermanentDFR, err.Error())}
	}
	payload := rpdu
	if g.cfg.MTPayload == "cp" {
		if payload, err = sbi.EncodeCPData(0, rpdu); err != nil {
			return &mtResult{path: PathFiveG, fail: permanent(smpp.StatusSubmitFail, stageGateway, layerGateway, gwDoesNotFit, 0xFFFF, failurePermanentDFR, err.Error())}
		}
	}

	var last *mtResult
	for _, t := range targets {
		res, next := g.forward(ctx, t, ri.SUPI, gpsi, payload, mr)
		last = res
		if !next {
			break
		}
		if ctx.Err() != nil {
			break
		}
	}
	if last.fail != nil && last.fail.awaitHandset {
		g.afterAbsence(gpsi, last.fail, targets, alert)
	}
	return last
}

// condition returns cond if GW_5G_FALLBACK_ON lists it, else "".
func (g *FiveG) condition(cond string) string {
	if g.cfg.fallbackOn(cond) {
		return cond
	}
	return ""
}

// absent is "the handset cannot be reached now" (MAP absentSubscriberSM).
func absent(stage, layer byte, code, detail uint16, text string) *mtFailure {
	f := temporary(stage, layer, code, detail, int(failureDestUnavailable), text)
	f.mapErr = mapAbsentSubscriberSM
	f.awaitHandset = true
	return f
}

// routingInfo asks the UDM which nodes serve gpsi
// (Nudm_UECM_SendRoutingInfoForSM).
func (g *FiveG) routingInfo(ctx context.Context, gpsi string) (*sbi.RoutingInfoSmResponse, *mtFailure) {
	root, source, err := g.udmRoot(ctx, g.gmsc, sbi.ServiceNudmUECM, gpsi, "")
	if err != nil {
		g.m.mtOutcome("udm", "no_udm")
		f := temporary(stageLookup, layerGateway, gwNotAvailable, 0xFFFF, int(failureTemporary), "no UDM: "+err.Error())
		f.notServed = g.condition(FallbackNoUDM)
		return nil, f
	}
	udm := &sbi.UDM{Root: root, Client: g.client}
	start := time.Now()
	ri, err := udm.SendRoutingInfoForSM(ctx, g.gmsc, gpsi, nil)
	g.peers.seen(sbi.NFTypeUDM, "", root, source, time.Since(start), err)
	g.m.request("Nudm_UECM_SendRoutingInfoForSM", err)
	if err == nil {
		return ri, nil
	}
	e := sbi.AsError(err)
	if e == nil {
		g.m.mtOutcome("udm", "no_answer")
		f := temporary(stageLookup, layerGateway, gwNotAvailable, 0xFFFF, int(failureTemporary), err.Error())
		f.notServed = g.condition(FallbackNoUDM)
		return nil, f
	}
	code, detail := uint16(e.Status), causeCode(e.Cause())
	switch {
	case e.Status == http.StatusNotFound && e.Cause() == sbi.CauseUserNotFound:
		g.m.mtOutcome("udm", "unknown_user")
		f := permanent(smpp.StatusInvDstAdr, stageLookup, layerSBI, code, detail, 1, err.Error())
		f.mapErr = mapUnknownSubscriber
		f.notServed = g.condition(FallbackUnknownUser)
		return nil, f
	case e.Status == http.StatusNotFound && e.Cause() == sbi.CauseAbsentSubscriberSM:
		g.m.mtOutcome("udm", "absent")
		f := absent(stageLookup, layerSBI, code, detail, err.Error())
		f.notServed = g.condition(FallbackAbsent)
		return nil, f
	case e.Status == http.StatusForbidden && e.Cause() == sbi.CauseServiceNotProvisioned:
		g.m.mtOutcome("udm", "not_provisioned")
		f := permanent(smpp.StatusSubmitFail, stageLookup, layerSBI, code, detail, failurePermanentDFR, err.Error())
		f.mapErr = mapTeleserviceNotProv
		return nil, f
	case e.Status == http.StatusForbidden:
		// SERVICE_NOT_ALLOWED: barred, temporary like MAP callBarred (TS 23.040 table 1).
		g.m.mtOutcome("udm", "barred")
		f := temporary(stageLookup, layerSBI, code, detail, int(failureDestUnavailable), err.Error())
		f.mapErr = mapCallBarred
		return nil, f
	case e.Status >= 500:
		g.m.mtOutcome("udm", "error")
		f := temporary(stageLookup, layerSBI, code, detail, int(failureTemporary), err.Error())
		f.mapErr = mapSystemFailure
		f.notServed = g.condition(FallbackNoUDM)
		return nil, f
	}
	// Another 4xx, e.g. a 404 without an application error: the request did
	// not reach a UDM's resource (wrong apiRoot?). Not a subscriber state.
	g.m.mtOutcome("udm", "error")
	g.logger.Warn("UDM refused the routing request", zap.String("udm", root), zap.Error(err))
	f := temporary(stageLookup, layerSBI, code, detail, int(failureTemporary), err.Error())
	f.mapErr = mapSystemFailure
	return nil, f
}

func causeCode(cause string) uint16 {
	if c, ok := sbiCauseCodes[cause]; ok {
		return c
	}
	return 0xFFFF
}

// selectTargets orders the nodes of the routing information by
// GW_5G_DOMAIN_ORDER and GW_5G_ACCESS_ORDER (operator policy, TS 23.540
// 5.1.2 step 5). notSBI: a node was named that needs MAP or Diameter.
func (g *FiveG) selectTargets(ri *sbi.RoutingInfoSmResponse) (out []target, notSBI bool) {
	for _, d := range g.cfg.DomainOrder {
		switch d {
		case DomainIMS:
			if ri.IPSMGW == nil || ri.IPSMGW.IPSMGWRegistration == nil {
				continue
			}
			r := ri.IPSMGW.IPSMGWRegistration
			if !r.IPSMGWSbiSupInd {
				notSBI = true
				continue
			}
			t := target{kind: sbi.TargetIPSMGW, instanceID: r.NFInstanceID}
			switch {
			case r.IPSMGWFqdn != "":
				t.host = r.IPSMGWFqdn
			case r.IPSMGWIPv4 != "":
				t.host = r.IPSMGWIPv4
			case r.IPSMGWIPv6 != "":
				t.host = r.IPSMGWIPv6
			}
			out = append(out, t)
		case DomainNAS:
			regs := map[string]*sbi.SmsfRegistration{"3gpp": ri.Smsf3Gpp, "non3gpp": ri.SmsfNon3Gpp}
			if ri.SMSRouter != nil {
				// The SMS Router takes the message for the SMSF (TS 23.540 5.1.3).
				any, sbiOK := false, false
				for _, r := range regs {
					if r != nil {
						any = true
						sbiOK = sbiOK || r.SmsfSbiSupInd
					}
				}
				if !any {
					continue
				}
				if !sbiOK {
					notSBI = true
					continue
				}
				t := target{kind: sbi.TargetSMSRouter, instanceID: ri.SMSRouter.NFInstanceID}
				switch {
				case ri.SMSRouter.RouterFqdn != "":
					t.host = ri.SMSRouter.RouterFqdn
				case ri.SMSRouter.RouterIPv4 != "":
					t.host = ri.SMSRouter.RouterIPv4
				case ri.SMSRouter.RouterIPv6 != "":
					t.host = ri.SMSRouter.RouterIPv6
				}
				out = append(out, t)
				continue
			}
			for _, acc := range g.cfg.AccessOrder {
				r := regs[acc]
				if r == nil {
					continue
				}
				if !r.SmsfSbiSupInd {
					notSBI = true
					continue
				}
				// The same SMSF for both accesses is tried once.
				if slices.ContainsFunc(out, func(t target) bool { return t.kind == sbi.TargetSMSF && t.instanceID == r.SmsfInstanceID }) {
					continue
				}
				out = append(out, target{kind: sbi.TargetSMSF, instanceID: r.SmsfInstanceID, access: acc})
			}
		}
	}
	return out, notSBI
}

// pathOf is the stage metrics path of a target.
func pathOf(k sbi.MTTarget) string {
	return [...]string{PathSMSF, PathIPSMGW, PathSMSRouter}[k]
}

// forward sends the payload to one target. next: the failure was in the
// network, not at the handset, so the next target may be tried.
func (g *FiveG) forward(ctx context.Context, t target, supi, gpsi string, payload []byte, mr byte) (*mtResult, bool) {
	res := &mtResult{path: pathOf(t.kind), node: t}
	kind := t.kind.String()
	if t.kind == sbi.TargetSMSF && supi == "" {
		g.m.mtOutcome(kind, "no_supi")
		res.fail = temporary(stageLookup, layerGateway, gwNoNode, 0xFFFF, int(failureTemporary), "the routing answer has no SUPI for the SMSF")
		return res, true
	}
	root, source, err := g.peerRoot(ctx, t)
	if err != nil {
		g.m.mtOutcome(kind, "no_peer")
		res.fail = temporary(stageLookup, layerGateway, gwNotAvailable, 0xFFFF, int(failureTemporary), fmt.Sprintf("%s: %v", t, err))
		return res, true
	}
	g.inflight[t.kind].Add(1)
	start := time.Now()
	report, err := sbi.MtForwardSm(ctx, g.client, g.gmsc, t.kind, root, supi, gpsi, payload, g.cfg.MTTimeout)
	g.inflight[t.kind].Add(-1)
	g.peers.seen(t.kind.NFType(), t.instanceID, root, source, time.Since(start), err)
	g.m.request(t.kind.Op(), err)
	if err == nil {
		return g.deliveryReport(res, report, mr)
	}
	if e := sbi.AsError(err); e != nil {
		// Only answers that say the message did not go to the UE allow the
		// next node or a later attempt. A gateway error (500, 502, 504 without
		// a UE cause) may come after the UE got it: the outcome is unknown.
		code, detail := uint16(e.Status), causeCode(e.Cause())
		switch {
		case e.Status == http.StatusBadRequest:
			g.m.mtOutcome(kind, "refused")
			res.fail = permanent(smpp.StatusSubmitFail, stageDelivery, layerSBI, code, detail, failurePermanentDFR, err.Error())
			return res, false
		case e.Status == http.StatusNotFound:
			// CONTEXT_NOT_FOUND, USER_NOT_FOUND, ROUTING_INFO_NOT_FOUND: the
			// node does not have the UE (any more).
			g.m.mtOutcome(kind, "absent")
			res.fail = absent(stageDelivery, layerSBI, code, detail, err.Error())
			return res, true
		case e.Status == http.StatusForbidden:
			g.m.mtOutcome(kind, "barred")
			res.fail = temporary(stageDelivery, layerSBI, code, detail, int(failureDestUnavailable), err.Error())
			res.fail.mapErr = mapCallBarred
			return res, true
		case e.Status == http.StatusGatewayTimeout && ueNotReached(e.Cause()):
			// The AMF could not reach the UE (paging failed).
			g.m.mtOutcome(kind, "absent")
			res.fail = absent(stageDelivery, layerSBI, code, detail, err.Error())
			return res, true
		case e.Status == http.StatusServiceUnavailable, e.Status == http.StatusTooManyRequests:
			// Overload: refused before it was processed.
			g.m.mtOutcome(kind, "overload")
			res.fail = temporary(stageDelivery, layerSBI, code, detail, int(failureTemporary), err.Error())
			res.fail.mapErr = mapSystemFailure
			return res, true
		case e.Status < 500:
			g.m.mtOutcome(kind, "error")
			res.fail = temporary(stageDelivery, layerSBI, code, detail, int(failureTemporary), err.Error())
			res.fail.mapErr = mapSystemFailure
			return res, true
		}
		g.m.mtOutcome(kind, "unknown")
		res.fail = &mtFailure{class: classUnknown, status: statusOutcomeUnknown, dfr: -1, stage: stageDelivery, layer: layerSBI, code: code, detail: detail, text: err.Error()}
		return res, false
	}
	var te *sbi.TransportError
	if errors.As(err, &te) && !te.Sent {
		g.m.mtOutcome(kind, "not_sent")
		res.fail = temporary(stageDelivery, layerGateway, gwNotAvailable, 0xFFFF, int(failureTemporary), err.Error())
		return res, true
	}
	// Sent, and no usable answer: the handset may have it. Not again.
	g.m.mtOutcome(kind, "unknown")
	res.fail = &mtFailure{class: classUnknown, status: statusOutcomeUnknown, dfr: -1, stage: stageDelivery, layer: layerGateway, code: gwInternalError, detail: 0xFFFF, text: err.Error()}
	return res, false
}

// deliveryReport reads the handset's answer: RP-ACK, or RP-ERROR with its
// cause; either may carry the SMS-DELIVER-REPORT (the proof of receipt of an
// OTA command).
func (g *FiveG) deliveryReport(res *mtResult, payload []byte, mr byte) (*mtResult, bool) {
	kind := res.node.kind.String()
	rpdu, _, _, err := sbi.UnwrapRPDU(payload)
	var rp *sbi.RPMessage
	if err == nil {
		rp, err = sbi.DecodeRP(rpdu)
	}
	switch {
	case err != nil:
	case !rp.IsAck() && !rp.IsError():
		err = fmt.Errorf("RP-MTI %d is neither RP-ACK nor RP-ERROR", rp.MTI)
	case rp.MR != mr:
		// TS 24.011 8.2.3: the reference ties the answer to the RP-DATA.
		err = fmt.Errorf("RP-MR %d answers another message than %d", rp.MR, mr)
	}
	if err != nil {
		g.m.mtOutcome(kind, "unknown")
		res.fail = &mtFailure{class: classUnknown, status: statusOutcomeUnknown, dfr: -1, stage: stageDelivery, layer: layerGateway, code: gwInternalError, detail: 0xFFFF, text: "delivery report does not decode: " + err.Error()}
		return res, false
	}
	if rp.IsAck() {
		g.m.mtOutcome(kind, "delivered")
		res.report = rp.UserData
		return res, false
	}
	fcs, hasFCS := tpFCS(rp.UserData)
	detail := uint16(0xFFFF)
	if hasFCS {
		detail = uint16(fcs)
	}
	text := fmt.Sprintf("RP-ERROR cause %d from the handset", rp.Cause)
	var f *mtFailure
	switch {
	case rp.Cause == rpCauseMemoryExceeded:
		g.m.mtOutcome(kind, "memory_full")
		f = temporary(stageDelivery, layerRP, uint16(rp.Cause), detail, int(failureDestUnavailable), text+" (memory capacity exceeded)")
		f.awaitHandset, f.memory = true, true
	case hasFCS:
		g.m.mtOutcome(kind, "refused_by_handset")
		if fcsPermanent(fcs) {
			f = permanent(smpp.StatusSubmitFail, stageDelivery, layerRP, uint16(rp.Cause), detail, failurePermanentDFR, fmt.Sprintf("%s, TP-FCS 0x%02X", text, fcs))
		} else {
			f = temporary(stageDelivery, layerRP, uint16(rp.Cause), detail, int(failureTemporary), fmt.Sprintf("%s, TP-FCS 0x%02X", text, fcs))
		}
	default:
		g.m.mtOutcome(kind, "error_in_handset")
		f = temporary(stageDelivery, layerRP, uint16(rp.Cause), detail, int(failureTemporary), text)
	}
	f.mapErr = mapSMDeliveryFailure
	f.report = rp.UserData
	res.fail = f
	// The handset answered: another node would reach the same handset.
	return res, false
}

// ueNotReached reports whether a 504's application error says that the UE
// was not reached (paging failed), so the message did not get there.
func ueNotReached(cause string) bool {
	return cause == sbi.CauseUENotReachable || cause == "UE_NOT_RESPONDING"
}

// RP-Cause "memory capacity exceeded" (TS 24.011 8.2.5.4).
const rpCauseMemoryExceeded = 22

// tpFCS returns the TP-FCS of an SMS-DELIVER-REPORT for RP-ERROR (TS 23.040
// 9.2.2.1a: TP-MTI 0, then TP-FCS).
func tpFCS(report []byte) (byte, bool) {
	if len(report) < 2 || report[0]&0x03 != 0 {
		return 0, false
	}
	return report[1], true
}

// fcsPermanent: the TP-FCS values a repeat cannot cure (the classes of
// ss7-gateway's docs/error-mapping.md).
func fcsPermanent(fcs byte) bool {
	switch {
	case fcs == 0xD0, fcs == 0xD2, fcs == 0xD3, fcs == 0xD4, fcs == 0xFF:
		return false
	case fcs >= 0x80 && fcs <= 0xFE:
		return fcs == 0x81 || fcs == 0x82 || fcs == 0x8F || fcs == 0x91 || fcs == 0x9F || fcs == 0xB0 || fcs == 0xD1 || fcs == 0xD5 || fcs >= 0xE0
	}
	return false
}

// response turns the result into the submit_sm_resp a network gateway sends.
func (g *FiveG) response(sm *submitSM, res *mtResult, alert bool) *smpp.SubmitResponse {
	if res.fail == nil {
		return &smpp.SubmitResponse{MessageID: g.idPrefix + fmt.Sprint(g.seq.Add(1))}
	}
	f := res.fail
	tlvs := smpp.TLVSet{}
	tlvs[smpp.TagAdditionalStatusInfoText] = append([]byte(truncate(f.text, 250)), 0)
	switch {
	case f.mapErr != 0:
		tlvs[smpp.TagNetworkErrorCode] = []byte{networkTypeGSM, byte(f.mapErr >> 8), byte(f.mapErr)}
	case f.layer == layerSBI || f.layer == layerGateway:
		tlvs[smpp.TagNetworkErrorCode] = []byte{8, byte(f.code >> 8), byte(f.code)}
	}
	if f.dfr >= 0 {
		tlvs[smpp.TagDeliveryFailureReason] = []byte{byte(f.dfr)}
	}
	if alert && f.dfr == int(failureDestUnavailable) {
		dpf := byte(0)
		if f.awaitHandset && g.subs.has(sbi.GPSIOf(destOf(sm))) {
			dpf = 1
		}
		tlvs[smpp.TagDPFResult] = []byte{dpf}
	}
	if len(f.report) > 0 {
		tlvs[tagDeliverReport] = f.report
	}
	cause := make([]byte, 7)
	cause[0], cause[1], cause[2] = f.stage, byte(f.class), f.layer
	binary.BigEndian.PutUint16(cause[3:], f.code)
	binary.BigEndian.PutUint16(cause[5:], f.detail)
	tlvs[tagFailureCause] = cause
	if p := res.node.String(); res.path != PathFiveG && p != "" {
		tlvs[tagDeliveryPath] = []byte(p)
	}
	se := &smpp.StatusError{Command: "submit_sm", Status: f.status, TLVs: tlvs}
	if f.notServed != "" {
		return &smpp.SubmitResponse{Error: &notServedError{StatusError: se, Reason: f.notServed}}
	}
	return &smpp.SubmitResponse{Error: se}
}

func destOf(sm *submitSM) string {
	if sm == nil {
		return ""
	}
	return normalizeMSISDN(sm.DestAddr)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// emitReceipt sends the delivery receipt of a delivered message to the
// router, as ss7-gateway does: when registered_delivery asks for one, or
// always when the handset added data (the proof of receipt is its only copy).
// The receipt carries the SMS-DELIVER-REPORT in 0x1400 and the node in 0x1403.
func (g *FiveG) emitReceipt(msgID, msisdn string, sm *submitSM, submitted time.Time, res *mtResult) {
	if !wantsReceipt(sm.RegisteredDelivery, true) && len(res.report) == 0 {
		return
	}
	body := buildDeviceReceipt(msgID, msisdn, sm, submitted, time.Now(), receiptOutcome{Delivered: true, Report: res.report})
	body = smpp.AppendTLV(body, tagDeliveryPath, []byte(res.node.String()))
	d, err := smpp.ParseDeliver(body)
	if err != nil {
		g.logger.Error("5G receipt does not parse", zap.Error(err))
		return
	}
	if g.receipts == nil {
		return
	}
	// After SubmitPath returned: the router holds a receipt that overtakes
	// its response until the message id is stored.
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		if err := g.receipts(d); err != nil {
			g.logger.Warn("5G receipt not taken", zap.String("smsc_msg_id", msgID), zap.Error(err))
		}
	}()
}

// afterAbsence subscribes at the UDM for the handset's return when the
// sender asked for an alert, and reports the delivery status if configured.
// targets are the nodes the UDM named, none when it had none.
func (g *FiveG) afterAbsence(gpsi string, f *mtFailure, targets []target, alert bool) {
	if alert {
		ctx, cancel := context.WithTimeout(g.ctx, g.cfg.Timeout)
		g.subscribe(ctx, gpsi, g.overIP(targets))
		cancel()
	}
	if g.cfg.ReportStatus == "failure" {
		report := "ABSENT_SUBSCRIBER"
		if f.memory {
			report = "MEMORY_CAPACITY_EXCEEDED"
		}
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			ctx, cancel := context.WithTimeout(g.ctx, g.cfg.Timeout)
			defer cancel()
			root, _, err := g.udmRoot(ctx, g.gmsc, sbi.ServiceNudmRSDS, gpsi, "")
			if err == nil {
				err = (&sbi.UDM{Root: root, Client: g.client}).ReportSMDeliveryStatus(ctx, g.gmsc, gpsi, report)
			}
			g.m.request("Nudm_ReportSMDeliveryStatus", err)
			if err != nil {
				g.logger.Info("delivery status not reported to the UDM", zap.String("gpsi", gpsi), zap.Error(err))
			}
		}()
	}
}

// msisdnOf returns the MSISDN of a SUPI: learnt from routing answers, else
// from the UDM's subscription data (Nudm_SDM_Get am-data, gpsis).
func (g *FiveG) msisdnOf(ctx context.Context, supi string) (string, error) {
	if m, ok := g.ids.get(supi); ok {
		return m, nil
	}
	root, source, err := g.udmRoot(ctx, g.iwmsc, sbi.ServiceNudmSDM, "", supi)
	if err != nil {
		return "", err
	}
	start := time.Now()
	am, err := (&sbi.UDM{Root: root, Client: g.client}).GetAmData(ctx, g.iwmsc, supi)
	g.peers.seen(sbi.NFTypeUDM, "", root, source, time.Since(start), err)
	g.m.request("Nudm_SDM_Get", err)
	if err != nil {
		return "", err
	}
	m := sbi.MSISDNOf(am.GPSIs...)
	if m == "" {
		return "", errors.New("the UDM has no MSISDN for the subscriber")
	}
	g.ids.put(supi, m)
	return m, nil
}
