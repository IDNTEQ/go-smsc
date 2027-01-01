package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// Most SMSCs accept a message first and report the delivery in a receipt. An
// SMSC or protocol gateway without a message store can also answer submit_sm
// only when the delivery has ended. Its response then is the result, and
// everything an SMSC does with a result is ours: try again later, give up, or
// leave it alone because nobody knows whether the handset got the message.
// A pool with response_after_delivery is treated that way (docs/delivery-retry.md).

// statusOutcomeUnknown is the command_status, from the range SMPP reserves for
// SMSC vendors, for "sent to the handset, but no answer came back".
const statusOutcomeUnknown uint32 = 0x00000400

// Optional parameter delivery_failure_reason (SMPP 5.0 4.8.4.19).
const (
	failureDestUnavailable uint8 = 0
	failurePermanent       uint8 = 2
	failureTemporary       uint8 = 3
)

const (
	defaultDeliveryWindow  = 5000
	defaultResponseTimeout = 2 * time.Minute
	// throttleDelay is the wait after "too many messages in progress".
	throttleDelay = 5 * time.Second
	// unroutedDelay is the wait when a held message has no way south: its pool
	// is down or no route matches.
	unroutedDelay = 30 * time.Second
	// alertSpread is the time over which messages are spread after an alert.
	alertSpread = 10 * time.Second
	// busyDelay is the wait when too many handsets of a pool are being retried.
	busyDelay = 15 * time.Second
	// minRetrying is how many handsets can always be retried at the same time.
	minRetrying = 64
)

// heldPolicy is the delivery policy of a held message whose route no longer
// leads to a pool with one of its own (keepHeld): the default schedule, up to
// the deadline the message already has.
var heldPolicy = func() *DeliveryPolicy {
	p := (&SouthboundPoolConfig{ResponseAfterDelivery: true}).policy()
	p.ReceiptLater = true
	return p
}()

var defaultRetrySchedule = []int{60, 120, 300, 600, 1800, 3600}

// DeliveryPolicy says how the results of a pool with response_after_delivery
// are handled.
type DeliveryPolicy struct {
	RequestAlert  bool
	RetrySchedule []time.Duration // the last one repeats
	MaxAge        time.Duration
	AlertFallback time.Duration
	Timeout       time.Duration
	// ReceiptLater: the pool is an SMSC that answers before the delivery and
	// reports the result in a receipt (heldPolicy). It is not asked for alerts.
	ReceiptLater bool
}

// policy returns the pool's delivery policy, nil for an SMSC that answers
// before the delivery.
func (cfg *SouthboundPoolConfig) policy() *DeliveryPolicy {
	if !cfg.ResponseAfterDelivery {
		return nil
	}
	p := &DeliveryPolicy{
		RequestAlert:  cfg.RequestAlert,
		MaxAge:        time.Duration(cmp.Or(cfg.RetryMaxAgeMin, 24*60)) * time.Minute,
		AlertFallback: time.Duration(cmp.Or(cfg.AlertFallbackMin, 60)) * time.Minute,
		Timeout:       cmp.Or(time.Duration(cfg.ResponseTimeoutSec)*time.Second, defaultResponseTimeout),
	}
	schedule := cfg.RetryScheduleSec
	if len(schedule) == 0 {
		schedule = defaultRetrySchedule
	}
	for _, s := range schedule {
		p.RetrySchedule = append(p.RetrySchedule, time.Duration(s)*time.Second)
	}
	return p
}

// validateDelivery checks the settings for response_after_delivery and fills
// in the defaults that depend on it.
func (cfg *SouthboundPoolConfig) validateDelivery() error {
	if !cfg.ResponseAfterDelivery {
		if cfg.RequestAlert || cfg.RetryScheduleSec != nil || cfg.RetryMaxAgeMin != 0 || cfg.AlertFallbackMin != 0 {
			return fmt.Errorf("pool %q: request_alert, retry_schedule_sec, retry_max_age_min and alert_fallback_min need response_after_delivery", cfg.Name)
		}
		return nil
	}
	for _, s := range cfg.RetryScheduleSec {
		if s <= 0 {
			return fmt.Errorf("pool %q: retry_schedule_sec must be positive", cfg.Name)
		}
	}
	if cfg.RetryMaxAgeMin < 0 || cfg.AlertFallbackMin < 0 || cfg.ResponseTimeoutSec < 0 {
		return fmt.Errorf("pool %q: negative time", cfg.Name)
	}
	if cfg.InterfaceVersion == "" {
		cfg.InterfaceVersion = "5.0"
	}
	if cfg.InterfaceVersion != "5.0" {
		// In 3.4 a negative submit_sm_resp has no body, so no reason.
		return fmt.Errorf("pool %q: response_after_delivery needs interface_version 5.0", cfg.Name)
	}
	if cfg.WindowSize <= 0 {
		cfg.WindowSize = defaultDeliveryWindow
	}
	return nil
}

// outcome is the result of one delivery attempt.
type outcome int

const (
	outcomeDelivered outcome = iota
	outcomeTemporary
	outcomeThrottled
	outcomePermanent
	outcomeUnknown
)

func (o outcome) String() string {
	return [...]string{"delivered", "temporary", "throttled", "permanent", "unknown"}[o]
}

// deliveryOutcome classifies the result of SubmitRaw on a pool whose
// responses come after the delivery.
func deliveryOutcome(resp *smpp.SubmitResponse, err error) (outcome, *smpp.StatusError) {
	if errors.Is(err, smpp.ErrResponseTimeout) {
		return outcomeUnknown, nil
	}
	if err != nil {
		return outcomeTemporary, nil // not sent
	}
	if resp.Error == nil {
		return outcomeDelivered, nil
	}
	var se *smpp.StatusError
	if !errors.As(resp.Error, &se) {
		return outcomeUnknown, nil
	}
	switch {
	case se.ConnectionLost, se.Status == statusOutcomeUnknown:
		return outcomeUnknown, se
	case se.Status == smpp.StatusThrottled, se.Status == smpp.StatusMsgQFull:
		return outcomeThrottled, se
	}
	if reason, ok := se.TLVs.GetUint8(smpp.TagDeliveryFailureReason); ok {
		switch reason {
		case failureDestUnavailable, failureTemporary:
			return outcomeTemporary, se
		case failurePermanent:
			return outcomePermanent, se
		}
		// The status decides about the rest. "Destination address invalid" is
		// also for a handset without SMS, which TS 23.040 calls temporary.
	}
	if se.Transient() {
		return outcomeTemporary, se
	}
	return outcomePermanent, se
}

// deliverSouth sends a message to a pool with a delivery policy and handles
// the result.
func (r *Router) deliverSouth(sub Submitter, pol *DeliveryPolicy, p *PendingSubmit) {
	// The alert request is this pool's (or the message's, or the account's):
	// p keeps the body as submitted, so another pool decides anew.
	body := p.RawBody
	if !pol.ReceiptLater {
		body = r.withAlertRequest(p, pol)
	}
	p.setDeadline(pol)
	if time.Now().After(p.Deadline) {
		r.metrics.Stage.count(stageFailed)
		r.giveUp(p, "EXPIRED", p.LastError, "validity period over")
		return
	}
	defer r.handing(p)()
	start := r.startAttempt(p.MSISDN)
	resp, path, release, err := r.submitSouth(sub, p, body)
	if r.notOurs(p, err) {
		release()
		r.endAttempt(p.MSISDN, start)
		return
	}
	// The pool provably did not take the message: the next one gets it now.
	var ns *notServedError
	why := ""
	switch {
	case r.neverSent(err):
		why = reasonNotConnected
	case err == nil && resp.Error != nil && errors.As(resp.Error, &ns):
		why = ns.Reason
	}
	if why == reasonNotConnected && r.passOn(p) {
		release()
		r.endAttempt(p.MSISDN, start)
		return
	}
	if why != "" {
		if next, npol, ok := r.nextSouth(p, why); ok {
			release()
			alerted := r.endAttempt(p.MSISDN, start)
			if p.inLane && !alerted && r.handOver(p) {
				return
			}
			if npol == nil {
				npol = heldPolicy // it keeps its deadline
			}
			if !r.passOn(p) {
				r.deliverSouth(next, npol, p)
			}
			if alerted {
				// The handset came back during the first leg: what the next
				// pool held for it is due.
				r.releaseHeld(p.MSISDN)
			}
			return
		}
	}
	defer release()
	result, se := deliveryOutcome(resp, err)
	if ns != nil && result == outcomePermanent {
		if down := r.downPool(p); down != "" {
			// The final word belongs to a pool that cannot be asked now.
			alerted := r.endAttempt(p.MSISDN, start)
			r.noSouth(pol, p, &noWay{"pool_down", fmt.Sprintf("pool %s does not serve the destination (%s) and pool %s is not connected",
				p.Pool, ns.Reason, down)})
			if alerted {
				r.releaseHeld(p.MSISDN)
			}
			return
		}
	}
	_ = r.metrics.Stage.attempt(resp, err, !pol.ReceiptLater, path) // back-pressure is outcomeThrottled below
	if err != nil && result == outcomeTemporary && r.Stopping() {
		r.endAttempt(p.MSISDN, start)
		r.putBack(p)
		return
	}

	if result == outcomeDelivered {
		r.endAttempt(p.MSISDN, start)
		sent := *p
		sent.SmscMsgID, sent.DeliveredAt = resp.MessageID, time.Now()
		if sm, err := parseSubmitSM(p.RawBody); err == nil {
			sent.ReceiptDue = !pol.ReceiptLater && wantsReceipt(sm.RegisteredDelivery, true)
		}
		r.delivered(&sent)
		return
	}

	reason := ""
	switch {
	case se != nil:
		reason = se.Error()
	case err != nil:
		reason = err.Error()
	default:
		reason = resp.Error.Error()
	}
	r.metrics.SubmitTotal.WithLabelValues("failed_" + result.String()).Inc()
	r.logger.Info("delivery failed",
		zap.String("gw_msg_id", p.GwMsgID),
		zap.String("dest", p.MSISDN),
		zap.Stringer("outcome", result),
		zap.String("reason", reason),
	)

	delay := throttleDelay
	p.AwaitHandset = false
	switch result {
	case outcomePermanent:
		r.giveUp(p, "UNDELIV", se, reason)
	case outcomeUnknown:
		// A second copy of a SIM OTA packet is a replay, and a second copy of a
		// text annoys. The sender decides.
		r.giveUp(p, "UNKNOWN", se, reason)
	case outcomeTemporary:
		delay = pol.RetrySchedule[min(p.RetryCount, len(pol.RetrySchedule)-1)]
		p.RetryCount++
		if se != nil {
			p.LastError, p.Attempted = se, p.Attempted || !notTaken(resp, err)
			dfr, ok := se.TLVs.GetUint8(smpp.TagDeliveryFailureReason)
			p.AwaitHandset = ok && dfr == failureDestUnavailable
			if set, _ := se.TLVs.GetUint8(smpp.TagDPFResult); set == 1 {
				// The network tells us when the handset is back. The timer is
				// only there for an alert that gets lost.
				delay = max(delay, pol.AlertFallback)
			}
		}
		fallthrough
	case outcomeThrottled:
		r.holdSubmit(p, delay, reason, result == outcomeThrottled)
	}
	if r.endAttempt(p.MSISDN, start) {
		// The handset came back while this attempt was still running.
		r.releaseHeld(p.MSISDN)
	}
}

// delivered handles the success of a message.
func (r *Router) delivered(p *PendingSubmit) {
	corr, ok := r.gwCorrelation.Get(p.GwMsgID)
	if !ok {
		corr = newCorrelation(p)
	}
	if p.ReceiptDue {
		corr.receiptDue.Store(time.Now().UnixNano())
	}
	r.forwarded(corr, p.SmscMsgID, p)
}

// giveUp ends a message that was not delivered, or maybe not, with a receipt.
func (r *Router) giveUp(p *PendingSubmit, stat string, se *smpp.StatusError, reason string) {
	r.finish(p, failureReceipt(stat, se, reason))
}

// finish ends a message with a receipt of the gateway.
func (r *Router) finish(p *PendingSubmit, f finalReceipt) {
	if r.setFinal(p, f) {
		r.sendFinalReceipt(p, f)
	}
}

// setFinal stores the result of a message before its client hears of it. It
// returns false when the store is closed: then the message ends at the next
// start.
func (r *Router) setFinal(p *PendingSubmit, f finalReceipt) bool {
	if r.store == nil {
		return true
	}
	ended := *p
	ended.Final = &f
	err := r.store.SetFinal(&ended)
	if err != nil {
		r.logger.Error("cannot store the result of a message", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
	}
	return !errors.Is(err, errStoreClosed)
}

// setDeadline sets, on the first attempt, until when the message is retried:
// the end of its validity_period, but not longer than the pool allows. A
// relative validity_period runs from when the message was accepted: it may
// have waited since, e.g. for its paused account.
func (p *PendingSubmit) setDeadline(pol *DeliveryPolicy) {
	if !p.Deadline.IsZero() {
		return
	}
	now := time.Now()
	p.Deadline = now.Add(pol.MaxAge)
	accepted := now
	if !p.EnqueuedAt.IsZero() && p.EnqueuedAt.Before(now) {
		accepted = p.EnqueuedAt
	}
	if end, ok := smpp.ValidityEnd(p.RawBody, accepted); ok && end.Before(p.Deadline) {
		p.Deadline = end
	}
}

// holdSubmit queues a message for its next attempt after about delay, or ends
// it if that is past its deadline. noOutcome: the last attempt counted no stage
// outcome (back-pressure), so ending the message counts it as failed.
func (r *Router) holdSubmit(p *PendingSubmit, delay time.Duration, reason string, noOutcome bool) {
	p.NextAttempt = time.Now().Add(delay + rand.N(delay/5+1))
	end := func(stat string) {
		if noOutcome {
			r.metrics.Stage.count(stageFailed)
		}
		r.giveUp(p, stat, p.LastError, reason)
	}
	if r.store == nil || p.NextAttempt.After(p.Deadline) {
		end("EXPIRED")
		return
	}
	p.Reason = reason
	// An alert that comes now must find it.
	if err := r.store.Wait(p); errors.Is(err, errStoreClosed) {
		return
	} else if err != nil {
		r.logger.Error("cannot store a message for its next attempt", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
		end("UNDELIV")
		return
	}
	r.logger.Info("message held for its next attempt",
		zap.String("gw_msg_id", p.GwMsgID),
		zap.Int("attempts", p.RetryCount),
		zap.Time("next_attempt", p.NextAttempt),
	)
}

// withAlertRequest returns the message with set_dpf according to the first of
// these that says something: the message itself, the account, the pool.
func (r *Router) withAlertRequest(p *PendingSubmit, pol *DeliveryPolicy) []byte {
	tlvs, err := smpp.SubmitTLVs(p.RawBody)
	if err != nil || tlvs.Has(smpp.TagSetDPF) {
		return p.RawBody
	}
	want := pol.RequestAlert
	if r.server != nil {
		if c := r.server.GetConnection(p.ConnID); c != nil && c.ConnConfig() != nil && c.ConnConfig().RequestAlert != nil {
			want = *c.ConnConfig().RequestAlert
		}
	}
	var v byte
	if want {
		v = 1
	}
	return smpp.AppendTLV(p.RawBody, smpp.TagSetDPF, []byte{v})
}

// HandleAlert is called for an alert_notification: the handset can be reached
// again, so the messages held for it are due.
func (r *Router) HandleAlert(a *smpp.Alert) {
	if !a.Available || r.store == nil {
		return
	}
	trying := r.handsetBack(a.SourceAddr)
	r.store.tell(noteAlert, a.SourceAddr)
	result := "released"
	if r.releaseHeld(a.SourceAddr) == 0 && !trying {
		result = "nothing_held"
	}
	r.metrics.AlertTotal.WithLabelValues(result).Inc()
}

// handsetBack notes an alert for the attempts that are going on, which look at
// it at their end. It returns false if there are none here.
func (r *Router) handsetBack(msisdn string) bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	h := r.handsets[waitKeyDigits(msisdn)]
	if h != nil {
		h.alertAt = time.Now()
	}
	return h != nil
}

// releaseHeld makes the messages held for a handset due within alertSpread.
func (r *Router) releaseHeld(msisdn string) int {
	n, err := r.store.ReleaseSubmitRetries(msisdn, time.Now().Add(rand.N(alertSpread)))
	if err != nil {
		r.logger.Error("alert: cannot release held messages", zap.String("msisdn", msisdn), zap.Error(err))
	}
	r.logger.Info("handset is back", zap.String("msisdn", msisdn), zap.Int("messages", n))
	return n
}

// handset is a handset that messages are being delivered to.
type handset struct {
	attempts int
	retrying bool             // retryHeld works on its messages
	due      []*PendingSubmit // the next of them
	alertAt  time.Time        // last alert
}

// handsetLocked returns the state of a handset. The caller holds stateMu.
func (r *Router) handsetLocked(msisdn string) *handset {
	key := waitKeyDigits(msisdn)
	h := r.handsets[key]
	if h == nil {
		if r.handsets == nil {
			r.handsets = map[string]*handset{}
		}
		h = &handset{}
		r.handsets[key] = h
	}
	return h
}

// dropHandsetLocked forgets a handset that nothing is going on with.
func (r *Router) dropHandsetLocked(msisdn string, h *handset) {
	if h.attempts == 0 && !h.retrying {
		delete(r.handsets, waitKeyDigits(msisdn))
	}
}

func (r *Router) startAttempt(msisdn string) time.Time {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.handsetLocked(msisdn).attempts++
	return time.Now()
}

// endAttempt returns whether an alert came since the attempt started.
func (r *Router) endAttempt(msisdn string, start time.Time) bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	h := r.handsetLocked(msisdn)
	h.attempts--
	r.dropHandsetLocked(msisdn, h)
	return !h.alertAt.Before(start)
}

// Reasons in smscgw_path_fallback_total besides the conditions of fallback_on:
// the pool is as good as down, which every route strategy skips.
const (
	reasonNotConnected = "not_connected" // the connection was gone before the message was sent
	reasonNotReady     = "not_ready"     // the network gateway stops or has no network, and refused it
)

// neverSent reports whether a submit failed before it was sent, other than by
// the stop of this gateway.
func (r *Router) neverSent(err error) bool {
	return errors.Is(err, smpp.ErrNotBound) && !r.Stopping()
}

// hasOtherPool reports whether the route of a message has a connected pool
// besides its own that it can go to in this attempt.
func (r *Router) hasOtherPool(p *PendingSubmit) bool {
	if r.poolManager == nil || r.mtRoutes == nil {
		return false
	}
	route := r.mtRoutes.Match(p.MSISDN)
	return route != nil && slices.ContainsFunc(route.Pools, func(rp RoutePool) bool {
		return rp.Name != p.Pool && !p.Tried[rp.Name] && r.poolManager.Health(rp.Name).Healthy
	})
}

// nextSouth finds the next pool of the route for a message that its pool did
// not take or does not serve (reason says why), in the same attempt.
func (r *Router) nextSouth(p *PendingSubmit, reason string) (Submitter, *DeliveryPolicy, bool) {
	if r.poolManager == nil || r.mtRoutes == nil {
		return nil, nil, false
	}
	from := p.Pool
	if p.Tried == nil {
		p.Tried = map[string]bool{}
	}
	p.Tried[from] = true
	sub, via, err := r.mtRoutes.resolveVia(p.MSISDN, r.poolManager, p.Tried)
	if err != nil || sub == nil {
		return nil, nil, false
	}
	p.Route, p.Pool = via.Route, via.Pool
	r.metrics.PathFallback.WithLabelValues(from, via.Pool, reason).Inc()
	r.logger.Info("the pool did not take the message, next pool of the route",
		zap.String("gw_msg_id", p.GwMsgID), zap.String("dest", p.MSISDN),
		zap.String("from", from), zap.String("to", via.Pool), zap.String("reason", reason))
	return sub, r.poolManager.Policy(via.Pool), true
}

// downPool returns a pool of the message's route that was not asked in this
// attempt because it is not connected, "" for none.
func (r *Router) downPool(p *PendingSubmit) string {
	if r.poolManager == nil || r.mtRoutes == nil {
		return ""
	}
	route := r.mtRoutes.Match(p.MSISDN)
	if route == nil {
		return ""
	}
	known := r.poolManager.Names()
	for _, rp := range route.Pools {
		if !p.Tried[rp.Name] && slices.Contains(known, rp.Name) && !r.poolManager.Health(rp.Name).Healthy {
			return rp.Name
		}
	}
	return ""
}

// noWay says why a message cannot go south now.
type noWay struct {
	result string // result label of smscgw_route_resolutions_total and smscgw_held_route_changed_total
	reason string // for the message log and the receipt's log entry
}

// resolveSouth finds the way south for a destination by the MT routes and
// records it in p (route and pool, for the message log and the CDRs). Without
// one, sub is nil, why says what is missing, and pol is the policy of the
// route's pools: a message for a pool that is down waits under it.
func (r *Router) resolveSouth(p *PendingSubmit) (sub Submitter, pol *DeliveryPolicy, why *noWay) {
	var route *MTRoute
	if r.poolManager != nil {
		s, via, err := r.mtRoutes.resolveVia(p.MSISDN, r.poolManager, p.Tried)
		if err == nil {
			p.Route, p.Pool = via.Route, via.Pool
			return s, r.poolManager.Policy(via.Pool), nil
		}
		route = r.mtRoutes.Match(p.MSISDN)
	}
	if route == nil {
		why = &noWay{"no_route", "no MT route matches the destination"}
	} else {
		why = &noWay{"pool_down", "no pool of MT route " + route.Prefix + " is connected"}
		for _, rp := range route.Pools {
			if pol = r.poolManager.Policy(rp.Name); pol != nil {
				break
			}
		}
	}
	r.metrics.RouteResolutions.WithLabelValues("mt", why.result).Inc()
	r.logger.Error("no way south for a message", zap.String("gw_msg_id", p.GwMsgID),
		zap.String("dest", p.MSISDN), zap.String("reason", why.reason))
	return nil, pol, why
}

// keepHeld returns the policy for a message that waits under a delivery policy
// while its route no longer leads to a pool with one: an operator changed or
// deleted the route or the pool. The message is not lost (it can have used up
// the few retries of an ordinary submit long ago) and an unknown outcome does
// not lead to a second copy. Every such attempt is logged and counted, because
// it can also mean that a route was changed by mistake.
func (r *Router) keepHeld(p *PendingSubmit, why *noWay) *DeliveryPolicy {
	now := "pool_without_policy"
	if why != nil {
		now = why.result
	}
	r.metrics.HeldRouteChanged.WithLabelValues(now).Inc()
	r.logger.Warn("the route of a held message changed: it keeps its deadline and the default retry schedule",
		zap.String("gw_msg_id", p.GwMsgID), zap.String("dest", p.MSISDN), zap.String("route_now", now),
		zap.String("pool", p.Pool), zap.Time("deadline", p.Deadline))
	return heldPolicy
}

// retryHeld runs the due messages in the background: a delivery can take
// minutes. Messages to one handset go one after the other, because it takes
// one at a time. What cannot start now, because too many handsets of the pool
// are being sent to, goes back into the queue.
func (r *Router) retryHeld(due []*PendingSubmit) {
	perHandset := map[string][]*PendingSubmit{}
	for _, p := range due {
		key := waitKeyDigits(p.MSISDN)
		perHandset[key] = append(perHandset[key], p)
	}
	for msisdn, list := range perHandset {
		pool := list[0].Pool // of the last attempt
		start, room := r.startRetrying(msisdn, pool, list)
		if !room {
			for _, p := range list {
				p.NextAttempt = time.Now().Add(busyDelay + rand.N(busyDelay))
				r.waitSoon(p, func(err error) { r.sendUndelivered(p, err.Error()) })
			}
			continue
		}
		if !start {
			continue
		}
		go func() {
			for p := r.nextRetry(msisdn, pool); p != nil; p = r.nextRetry(msisdn, pool) {
				if !r.beginDelivery() {
					return // still recorded as active, RecoverDeliveries takes it up
				}
				if !r.parkPaused(p) {
					r.retrySubmit(p)
				}
				r.deliveries.Done()
			}
		}()
	}
}

// startRetrying adds messages to those of their handset. start: nobody works on
// that handset yet, so the caller must. room is false if too many handsets of the
// pool are being worked on.
func (r *Router) startRetrying(msisdn, pool string, list []*PendingSubmit) (start, room bool) {
	limit := minRetrying
	if l := r.lane(pool); l != nil {
		limit = max(limit, l.slots)
	}
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	h := r.handsetLocked(msisdn)
	if h.retrying {
		h.due = append(h.due, list...)
		return false, true
	}
	if r.retrying[pool] >= limit {
		r.dropHandsetLocked(msisdn, h)
		return false, false
	}
	h.retrying, h.due = true, list
	if r.retrying == nil {
		r.retrying = map[string]int{}
	}
	r.retrying[pool]++
	return true, true
}

// nextRetry returns the next message for a handset, or nil and ends the work on
// it.
func (r *Router) nextRetry(msisdn, pool string) *PendingSubmit {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	h := r.handsetLocked(msisdn)
	if len(h.due) > 0 {
		p := h.due[0]
		h.due = h.due[1:]
		return p
	}
	h.retrying = false
	if r.retrying[pool]--; r.retrying[pool] == 0 {
		delete(r.retrying, pool)
	}
	r.dropHandsetLocked(msisdn, h)
	return nil
}

// retryingNumbers returns the handsets whose messages retryHeld works on.
func (r *Router) retryingNumbers() []string {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	var list []string
	for msisdn, h := range r.handsets {
		if h.retrying {
			list = append(list, msisdn)
		}
	}
	return list
}

// beginDelivery counts a delivery in. It returns false when the gateway stops.
func (r *Router) beginDelivery() bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.stopped {
		return false
	}
	r.deliveries.Add(1)
	return true
}

// StopDeliveries starts no more deliveries and waits for the results of those
// in progress to be stored. Close the pools first and the store afterwards.
func (r *Router) StopDeliveries() {
	r.stateMu.Lock()
	r.stopped = true
	r.stateMu.Unlock()
	r.deliveries.Wait()
	<-r.answers.idle() // a closed session ends them
	r.webhooks.end()
	r.endWorkers.Do(func() {
		close(r.workersEnd)
		r.laneMu.RLock()
		defer r.laneMu.RUnlock()
		for _, l := range r.lanes {
			l.close()
		}
	})
}

// RecoverDeliveries ends what was in progress when the gateway stopped without
// StopDeliveries; what was not sent yet waits again. Call it before the first
// message can arrive. From then on the same is done for other instances that are
// gone.
func (r *Router) RecoverDeliveries() error {
	var failed error
	started := false
	r.store.watch(storeHooks{
		retrying: r.retryingNumbers,
		taken: func(list []*PendingSubmit) {
			if !started { // in the call of watch
				failed = r.recover(list)
				started = true
				return
			}
			go func() {
				if !r.beginDelivery() {
					return // they are this one's, for who takes over from it
				}
				defer r.deliveries.Done()
				if err := r.recover(list); err != nil {
					r.logger.Error("cannot recover the deliveries of another instance", zap.Error(err))
				}
			}()
		},
		look: r.lookAtStore,
		note: r.noted,
		cut: func() {
			if r.poolManager != nil {
				r.poolManager.cutOff()
			}
		},
	})
	r.lookAtStore(r.store.seen())
	return failed
}

// lookAtStore starts what there is to do in the store, whoever put it there. The
// retry loops look by themselves.
func (r *Router) lookAtStore(v *view) {
	r.webhooks.look(v.targets)
	r.trustClients(v)
	if r.poolManager != nil {
		r.poolManager.balance(v)
	}
	if r.server != nil {
		r.server.look(v)
	}
	if r.devices != nil {
		r.devices.look(v)
	}
	r.store.followSettings(v)
}

// noted handles a note of another instance.
func (r *Router) noted(kind, arg string) {
	switch kind {
	case noteLane:
		to, device := laneInstance(arg)
		if r.lane(arg) != nil || device && to == r.store.id {
			r.store.expect(func(v *view) { v.lanes = append(slices.Clone(v.lanes), arg) })
			r.refillLanes()
		}
	case noteClient:
		if r.server != nil && r.server.canReceive(arg) {
			r.store.expect(func(v *view) { v.clients = append(slices.Clone(v.clients), arg) })
			r.redelivery.pokeSoon()
		}
	case noteMO:
		if r.server != nil && (r.server.canReceive(arg) || r.mayGoToAny(arg)) {
			r.store.expect(func(v *view) {
				v.clients, v.movers = append(slices.Clone(v.clients), arg), append(slices.Clone(v.movers), arg)
			})
			r.redelivery.pokeSoon()
		}
	case noteDevice:
		if r.devices != nil {
			go r.devices.connectedElsewhere(arg)
		}
	case noteAlert:
		r.handsetBack(arg)
	}
}

// recover ends deliveries that an instance left behind when it ended. If the
// result was known it is reported, possibly for the second time. The outcome of
// any other message that was sent is unknown. A message whose receipt was on its
// way gets one a little later (lost_receipts.go).
func (r *Router) recover(active []*PendingSubmit) error {
	// Side by side: each waits for its transaction, and thousands one after the
	// other would hold up the start for minutes.
	var wg sync.WaitGroup
	var lost []*PendingSubmit
	for _, p := range active {
		if p.Final == nil && p.SmscMsgID != "" && p.ReceiptDue && p.Pool != DevicePoolName {
			corr := newCorrelation(p)
			corr.recovered = true
			r.gwCorrelation.Set(p.GwMsgID, corr)
			lost = append(lost, p)
		}
	}
	var failed error
	var once sync.Once
	slots := make(chan struct{}, recoverParallel)
	for _, p := range active {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := r.recoverDelivery(p); err != nil {
				once.Do(func() { failed = err })
			}
		})
	}
	wg.Wait()
	if len(lost) > 0 {
		r.logger.Warn("receipts were on their way when the gateway stopped", zap.Int("messages", len(lost)))
		time.AfterFunc(r.lostReceiptWait, func() { r.endLostReceipts(lost) })
	}
	return failed
}

// recoverParallel is how many deliveries recover ends at a time.
const recoverParallel = 256

func (r *Router) recoverDelivery(p *PendingSubmit) error {
	switch {
	case p.Final != nil:
		r.sendFinalReceipt(p, *p.Final)
	case p.Pool == DevicePoolName && p.Sent:
		// Its answer went to the gateway that had the connection.
		r.giveUp(p, "UNKNOWN", nil, "the SMSC gateway restarted before the device answered")
	case p.SmscMsgID != "":
		if corr, ok := r.gwCorrelation.Get(p.GwMsgID); ok {
			r.correlate(p.SmscMsgID, corr)
		}
	case p.Sent:
		r.giveUp(p, "UNKNOWN", nil, "the SMSC gateway restarted during the delivery")
	default:
		return r.store.Wait(p)
	}
	return nil
}

// finalReceipt is the content of a receipt the router makes itself.
type finalReceipt struct {
	Stat   string
	Err    string // three characters
	Reason string
	TLVs   smpp.TLVSet
	Done   time.Time `json:"done,omitzero"` // zero: not known
}

// failureReceipt builds the receipt for a message that is given up. se is the
// last response, if there was one.
func failureReceipt(stat string, se *smpp.StatusError, reason string) finalReceipt {
	f := finalReceipt{Stat: stat, Err: "001", Reason: reason}
	if se == nil {
		return f
	}
	f.Err = fmt.Sprintf("%03X", se.Status&0xFFF)
	if nec, ok := se.TLVs[smpp.TagNetworkErrorCode]; ok && len(nec) == 3 {
		f.Err = fmt.Sprintf("%03d", (int(nec[1])<<8|int(nec[2]))%1000)
	}
	// What is also defined for a receipt goes on to the engine: the network
	// error and the vendor parameters, e.g. the handset's SMS-DELIVER-REPORT.
	f.TLVs = smpp.TLVSet{}
	for tag, v := range se.TLVs {
		if tag == smpp.TagNetworkErrorCode || (tag >= 0x1400 && tag <= 0x3FFF) {
			f.TLVs[tag] = v
		}
	}
	return f
}

// waitKeyDigits is the form in which handset numbers are compared: an SMSC may
// write the same number with or without a plus sign.
func waitKeyDigits(msisdn string) string { return strings.TrimPrefix(msisdn, "+") }

// deliveryState is embedded in Router.
type deliveryState struct {
	stateMu sync.Mutex
	stopped bool

	southMu    sync.Mutex
	south      map[*PendingSubmit]handedOver // what is with a pool now (shutdown.go)
	deliveries sync.WaitGroup
	handsets   map[string]*handset // by waitKeyDigits
	retrying   map[string]int      // handsets with retrying set, by the pool of their last attempt
}
