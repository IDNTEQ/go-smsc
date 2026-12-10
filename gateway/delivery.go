package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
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
	failureTemporary       uint8 = 3
)

const (
	defaultDeliveryWindow  = 1000
	defaultResponseTimeout = 2 * time.Minute
	// throttleDelay is the wait after "too many messages in progress".
	throttleDelay = 5 * time.Second
	// unroutedDelay is the wait when the pool of a held message is down.
	unroutedDelay = 30 * time.Second
	// alertSpread is the time over which messages are spread after an alert.
	alertSpread = 10 * time.Second
	// maxForwardWorkers bounds the goroutines added for delivery pools.
	maxForwardWorkers = 20000
)

var defaultRetrySchedule = []int{60, 120, 300, 600, 1800, 3600}

// DeliveryPolicy says how the results of a pool with response_after_delivery
// are handled.
type DeliveryPolicy struct {
	RequestAlert  bool
	RetrySchedule []time.Duration // the last one repeats
	MaxAge        time.Duration
	AlertFallback time.Duration
	Timeout       time.Duration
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
		cfg.InterfaceVersion = "5.0" // before that a negative response has no room for the reason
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
		if reason == failureDestUnavailable || reason == failureTemporary {
			return outcomeTemporary, se
		}
		return outcomePermanent, se
	}
	if se.Transient() {
		return outcomeTemporary, se
	}
	return outcomePermanent, se
}

// deliverSouth sends a message to a pool with a delivery policy and handles
// the result.
func (r *Router) deliverSouth(sub Submitter, pol *DeliveryPolicy, p *PendingSubmit) {
	p.RawBody = r.withAlertRequest(p, pol)
	p.setDeadline(pol)
	if r.store != nil {
		if err := r.store.StartDelivery(p); err != nil {
			r.logger.Error("cannot record a delivery", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
		}
	}
	resp, release, err := r.submitSouth(sub, p.MSISDN, p.RawBody)
	defer release()
	result, se := deliveryOutcome(resp, err)

	if result == outcomeDelivered {
		corr, ok := r.gwCorrelation.Get(p.GwMsgID)
		if !ok {
			corr = &correlation{GwMsgID: p.GwMsgID, NorthConnID: p.ConnID, MSISDN: p.MSISDN, SubmittedAt: time.Now()}
		}
		r.forwarded(corr, resp.MessageID, p.SourceAddr, p.RawBody)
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

	var delay time.Duration
	switch result {
	case outcomePermanent:
		if se.TLVs == nil && r.rejectReceiptWait > 0 {
			// no details here: the SMSC may send them in a receipt
			r.awaitRejectReceipt(p.GwMsgID, p.ConnID, p.MSISDN, p.SourceAddr, se.Status)
			return
		}
		r.sendFinalReceipt(p.ConnID, p.GwMsgID, p.MSISDN, p.SourceAddr, failureReceipt("UNDELIV", se, reason))
		return
	case outcomeUnknown:
		// A second copy of a SIM OTA packet is a replay, and a second copy of a
		// text annoys. The sender decides.
		r.sendFinalReceipt(p.ConnID, p.GwMsgID, p.MSISDN, p.SourceAddr, failureReceipt("UNKNOWN", se, reason))
		return
	case outcomeThrottled:
		delay = throttleDelay
	default:
		delay = pol.RetrySchedule[min(p.RetryCount, len(pol.RetrySchedule)-1)]
		p.RetryCount++
		if se != nil {
			if set, _ := se.TLVs.GetUint8(smpp.TagDPFResult); set == 1 {
				// The network tells us when the handset is back. The timer is
				// only there for an alert that gets lost.
				delay = max(delay, pol.AlertFallback)
			}
		}
	}
	r.holdSubmit(p, delay, se, reason)
}

// setDeadline sets, on the first attempt, until when the message is retried:
// the end of its validity_period, but not longer than the pool allows.
func (p *PendingSubmit) setDeadline(pol *DeliveryPolicy) {
	if !p.Deadline.IsZero() {
		return
	}
	now := time.Now()
	p.Deadline = now.Add(pol.MaxAge)
	if end, ok := smpp.ValidityEnd(p.RawBody, now); ok && end.Before(p.Deadline) {
		p.Deadline = end
	}
}

// holdSubmit queues a message for its next attempt after about delay, or ends
// it if that is past its deadline.
func (r *Router) holdSubmit(p *PendingSubmit, delay time.Duration, se *smpp.StatusError, reason string) {
	p.NextAttempt = time.Now().Add(delay + rand.N(delay/5+1))
	if r.store == nil || p.NextAttempt.After(p.Deadline) {
		r.sendFinalReceipt(p.ConnID, p.GwMsgID, p.MSISDN, p.SourceAddr, failureReceipt("EXPIRED", se, reason))
		return
	}
	if err := r.store.EnqueueSubmitRetry(p); err != nil {
		r.logger.Error("cannot store a message for its next attempt", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
		r.sendFinalReceipt(p.ConnID, p.GwMsgID, p.MSISDN, p.SourceAddr, failureReceipt("UNDELIV", se, reason))
		return
	}
	_ = r.store.UpdateMessageLog(p.GwMsgID, func(e *MessageLogEntry) { e.Reason = reason })
	if p.ConnID == "rest-api" {
		_ = r.store.UpdateMessageStatus(p.GwMsgID, func(st *MessageStatus) { st.Status, st.Reason = "waiting", reason })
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
	start := time.Now().Add(rand.N(alertSpread))
	n, err := r.store.ReleaseSubmitRetries(a.SourceAddr, start)
	if err != nil {
		r.logger.Error("alert: cannot release held messages", zap.String("msisdn", a.SourceAddr), zap.Error(err))
	}
	result := "released"
	if n == 0 {
		result = "nothing_held"
	}
	r.metrics.AlertTotal.WithLabelValues(result).Inc()
	r.logger.Info("handset is back", zap.String("msisdn", a.SourceAddr), zap.Int("messages", n))
}

// resolveSouth finds the way south for a destination. The policy is also
// returned when the pool that should take the message is down (sub is nil).
func (r *Router) resolveSouth(dest string) (sub Submitter, pol *DeliveryPolicy) {
	if r.poolManager != nil && r.mtRoutes != nil {
		if s, name, err := r.mtRoutes.Resolve(dest, r.poolManager); err == nil && s != nil {
			return s, r.poolManager.Policy(name)
		}
		for _, name := range r.mtRoutes.PoolsFor(dest) {
			if pol = r.poolManager.Policy(name); pol != nil {
				break
			}
		}
	}
	return r.southbound, pol
}

// retryHeld runs the due messages in the background: a delivery can take
// minutes. Messages to one handset go one after the other, because it takes
// one at a time.
func (r *Router) retryHeld(due []*PendingSubmit) {
	perHandset := map[string][]*PendingSubmit{}
	for _, p := range due {
		perHandset[p.MSISDN] = append(perHandset[p.MSISDN], p)
	}
	for _, list := range perHandset {
		go func() {
			for _, p := range list {
				if !r.beginDelivery() {
					return // still recorded as active, RecoverDeliveries takes it up
				}
				r.retrySubmit(p)
				r.deliveries.Done()
			}
		}()
	}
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
}

// RecoverDeliveries ends what was in progress when the gateway stopped without
// StopDeliveries: a message that was not sent yet is queued again, and the
// outcome of one that was sent is unknown. Call it before the first delivery.
func (r *Router) RecoverDeliveries() error {
	active, err := r.store.ActiveDeliveries()
	for _, p := range active {
		if p.Sent {
			r.sendFinalReceipt(p.ConnID, p.GwMsgID, p.MSISDN, p.SourceAddr,
				failureReceipt("UNKNOWN", nil, "the SMSC gateway restarted during the delivery"))
			r.store.EndDelivery(p)
			continue
		}
		if err := r.store.EnqueueSubmitRetry(p); err != nil {
			return err
		}
	}
	return err
}

// addForwardWorkers makes room for the messages a delivery pool can have in
// progress: each one keeps a forward worker busy until its response comes.
func (r *Router) addForwardWorkers(n int) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	n = min(n, maxForwardWorkers-r.deliveryWorkers)
	if n <= 0 {
		return
	}
	r.deliveryWorkers += n
	r.StartForwardWorkers(n)
}

// finalReceipt is the content of a receipt the router makes itself.
type finalReceipt struct {
	stat   string
	err    string // three characters
	reason string
	tlvs   smpp.TLVSet
}

// failureReceipt builds the receipt for a message that is given up. se is the
// last response, if there was one.
func failureReceipt(stat string, se *smpp.StatusError, reason string) finalReceipt {
	f := finalReceipt{stat: stat, err: "001", reason: reason}
	if se == nil {
		return f
	}
	f.err = fmt.Sprintf("%03X", se.Status&0xFFF)
	if nec, ok := se.TLVs[smpp.TagNetworkErrorCode]; ok && len(nec) == 3 {
		f.err = fmt.Sprintf("%03d", (int(nec[1])<<8|int(nec[2]))%1000)
	}
	// What is also defined for a receipt goes on to the engine: the network
	// error and the vendor parameters, e.g. the handset's SMS-DELIVER-REPORT.
	f.tlvs = smpp.TLVSet{}
	for tag, v := range se.TLVs {
		if tag == smpp.TagNetworkErrorCode || (tag >= 0x1400 && tag <= 0x3FFF) {
			f.tlvs[tag] = v
		}
	}
	return f
}

// waitKeyDigits is the form in which handset numbers are compared: an SMSC may
// write the same number with or without a plus sign.
func waitKeyDigits(msisdn string) string { return strings.TrimPrefix(msisdn, "+") }

// deliveryState is embedded in Router.
type deliveryState struct {
	stateMu         sync.Mutex
	deliveryWorkers int
	stopped         bool
	deliveries      sync.WaitGroup
}
