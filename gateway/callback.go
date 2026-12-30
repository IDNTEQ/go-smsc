package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
)

// CallbackRecord tracks a pending DLR callback.
type CallbackRecord struct {
	GwMsgID     string    `json:"gw_msg_id"`
	CallbackURL string    `json:"callback_url"`
	Reference   string    `json:"reference"`
	Retries     int       `json:"retries"`
	NextAttempt time.Time `json:"next_attempt"`
	// Payload is what the first attempt sent, once there was one: a retry
	// sends the same. Records of earlier versions do not have it.
	Payload *DLRCallbackPayload `json:"payload,omitempty"`
}

// pendingMOCallback is an MO an HTTP target has not taken yet, stored under
// "mo-callback:{received}-{n}" until it does or is too old.
type pendingMOCallback struct {
	URL         string            `json:"url"`
	Payload     MOCallbackPayload `json:"payload"`
	Retries     int               `json:"retries"`
	NextAttempt time.Time         `json:"next_attempt"`
}

// DLRCallbackPayload is the JSON body POSTed to callback URLs for DLRs.
type DLRCallbackPayload struct {
	Event     string    `json:"event"`
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	To        string    `json:"to"`
	From      string    `json:"from"`
	Reference string    `json:"reference,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// MOCallbackPayload is the JSON body POSTed to callback URLs for MO messages.
type MOCallbackPayload struct {
	Event     string    `json:"event"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Body      string    `json:"body"`
	Timestamp time.Time `json:"timestamp"`
}

// deliverDLRCallback sends a DLR notification to the registered callback URL,
// or with later leaves the first attempt to RunCallbackRetryLoop.
func (r *Router) deliverDLRCallback(gwMsgID, status, destAddr, sourceAddr string, later bool) {
	if r.store == nil {
		return
	}

	var cb CallbackRecord
	if err := r.store.GetJSON("callback:"+gwMsgID, &cb); err != nil {
		return // No callback registered for this message
	}

	payload := DLRCallbackPayload{
		Event:     "dlr",
		ID:        gwMsgID,
		Status:    status,
		To:        destAddr,
		From:      sourceAddr,
		Reference: cb.Reference,
		Timestamp: time.Now(),
	}

	if later {
		cb.Payload = &payload
		r.scheduleCallback(&cb, 0)
		return
	}
	if err := r.postCallback(cb.CallbackURL, payload); err != nil {
		r.logger.Warn("DLR callback failed, enqueueing retry",
			zap.String("gw_msg_id", gwMsgID),
			zap.String("url", cb.CallbackURL),
			zap.Error(err),
		)
		cb.Payload = &payload
		r.enqueueCallbackRetry(gwMsgID, &cb)
	} else {
		r.metrics.CallbackTotal.WithLabelValues("success").Inc()
		// Callback delivered — clean up
		_ = r.store.DeleteKey("callback:" + gwMsgID)
	}
}

// deliverMOCallback sends an MO to the callback URL of its route. It reports
// whether the target took it (a 2xx answer). If not, the MO waits in the store
// for drainMOCallbacks; an error means it could not be stored either.
func (r *Router) deliverMOCallback(callbackURL, sourceAddr, destAddr string, payload []byte) (bool, error) {
	now := time.Now()
	mo := pendingMOCallback{URL: callbackURL, NextAttempt: now.Add(moCallbackDelays[0]), Payload: MOCallbackPayload{
		Event:     "mo",
		From:      sourceAddr,
		To:        destAddr,
		Body:      string(payload),
		Timestamp: now,
	}}
	err := r.postCallback(callbackURL, mo.Payload)
	if err == nil {
		r.metrics.CallbackTotal.WithLabelValues("success").Inc()
		return true, nil
	}
	r.logger.Warn("MO callback failed, it is sent again", zap.String("url", callbackURL), zap.Error(err))
	if r.store == nil {
		return false, errNotKept
	}
	if err := r.store.SetJSON(fmt.Sprintf("mo-callback:%020d-%d", now.UnixNano(), r.msgSeq.Add(1)), &mo); err != nil {
		return false, fmt.Errorf("%w: %w", errNotKept, err)
	}
	r.metrics.CallbackTotal.WithLabelValues("retry").Inc()
	return false, nil
}

// A round of drainMOCallbacks gives every target moCallbackRound and takes at
// most moCallbackBatch of its MO, so that a long queue for one target does not
// keep the others, or the receipts, waiting. The rest stays due for the next.
const (
	moCallbackRound = 5 * time.Second
	moCallbackBatch = 1000
)

// moCallbackDelays are the waits between the attempts of an MO callback; the
// last one repeats.
var moCallbackDelays = []time.Duration{5 * time.Second, 30 * time.Second, 3 * time.Minute}

// drainMOCallbacks sends the due MO callbacks again. An MO stays in the store
// until its target took it, so a crash can send it twice but not lose it. The
// targets are served in parallel; one that fails is left alone until the next
// round, so that it does not hold up its queue one time-out at a time.
func (r *Router) drainMOCallbacks(maxAge time.Duration) {
	type item struct {
		key string
		mo  pendingMOCallback
	}
	now := time.Now()
	byURL := map[string][]item{}
	err := r.store.ScanPrefix("mo-callback:", func(key string, data []byte) error {
		it := item{key: key}
		if err := json.Unmarshal(data, &it.mo); err != nil {
			r.logger.Error("a stored MO callback does not decode", zap.String("key", key), zap.Error(err))
			return nil
		}
		if !it.mo.NextAttempt.After(now) && len(byURL[it.mo.URL]) < moCallbackBatch {
			byURL[it.mo.URL] = append(byURL[it.mo.URL], it)
		}
		return nil
	})
	if err != nil {
		r.logger.Error("cannot read the MO callbacks that wait", zap.Error(err))
	}
	var wg sync.WaitGroup
	for url, items := range byURL {
		wg.Go(func() {
			var failed error
			for _, it := range items {
				if failed == nil {
					if time.Since(now) > moCallbackRound {
						return
					}
					failed = r.postCallback(url, it.mo.Payload)
					if failed == nil {
						r.metrics.CallbackTotal.WithLabelValues("success").Inc()
						_ = r.store.DeleteKey(it.key)
						continue
					}
					r.logger.Warn("MO callback failed again", zap.String("url", url), zap.Int("waiting", len(items)), zap.Error(failed))
				}
				if now.Sub(it.mo.Payload.Timestamp) > maxAge {
					r.logger.Error("MO given up: its HTTP target did not take it", zap.String("url", url),
						zap.String("source", it.mo.Payload.From), zap.String("dest", it.mo.Payload.To), zap.Error(failed))
					r.metrics.CallbackTotal.WithLabelValues("failed").Inc()
					_ = r.store.DeleteKey(it.key)
					continue
				}
				it.mo.Retries++
				it.mo.NextAttempt = time.Now().Add(moCallbackDelays[min(it.mo.Retries, len(moCallbackDelays)-1)])
				if err := r.store.SetJSON(it.key, &it.mo); err != nil {
					r.logger.Error("cannot store an MO callback for its next attempt", zap.Error(err))
				}
				r.metrics.CallbackTotal.WithLabelValues("retry").Inc()
			}
		})
	}
	wg.Wait()
}

// postCallback POSTs a JSON payload to the given URL.
func (r *Router) postCallback(url string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	resp, err := r.callbackClient.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("callback returned status %d", resp.StatusCode)
}

// enqueueCallbackRetry schedules a callback for retry with exponential backoff.
func (r *Router) enqueueCallbackRetry(gwMsgID string, cb *CallbackRecord) {
	if cb.Retries >= 3 {
		r.logger.Warn("callback retries exhausted",
			zap.String("gw_msg_id", gwMsgID),
			zap.String("url", cb.CallbackURL),
		)
		r.metrics.CallbackTotal.WithLabelValues("failed").Inc()
		_ = r.store.DeleteKey("callback:" + gwMsgID)
		return
	}
	r.metrics.CallbackTotal.WithLabelValues("retry").Inc()

	// Exponential backoff: 5s, 30s, 180s
	delays := []time.Duration{5 * time.Second, 30 * time.Second, 180 * time.Second}
	delay := delays[cb.Retries]

	cb.Retries++
	r.scheduleCallback(cb, delay)
}

// scheduleCallback stores a callback for its next attempt after delay.
func (r *Router) scheduleCallback(cb *CallbackRecord, delay time.Duration) {
	cb.NextAttempt = time.Now().Add(delay)
	// The callback: record first: the retry reads it.
	_ = r.store.SetJSON("callback:"+cb.GwMsgID, cb)
	_ = r.store.SetJSON(fmt.Sprintf("callback-retry:%d:%s", cb.NextAttempt.UnixNano(), cb.GwMsgID), cb)
}

// RunCallbackRetryLoop sends due callbacks again. An MO that its target has not
// taken after maxAge is given up.
func (r *Router) RunCallbackRetryLoop(ctx context.Context, interval, maxAge time.Duration) {
	if r.store == nil {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			r.drainCallbackRetries()
			r.drainMOCallbacks(maxAge)
		case <-ctx.Done():
			return
		}
	}
}

func (r *Router) drainCallbackRetries() {
	now := time.Now()
	var toProcess []struct {
		key string
		cb  CallbackRecord
	}

	_ = r.store.ScanPrefix("callback-retry:", func(key string, data []byte) error {
		var cb CallbackRecord
		if err := json.Unmarshal(data, &cb); err != nil {
			return nil
		}
		if cb.NextAttempt.Before(now) {
			toProcess = append(toProcess, struct {
				key string
				cb  CallbackRecord
			}{key: key, cb: cb})
		}
		return nil
	})

	for _, item := range toProcess {
		_ = r.store.DeleteKey(item.key) // Remove retry marker

		// Load the DLR callback info
		var cb CallbackRecord
		if err := r.store.GetJSON("callback:"+item.cb.GwMsgID, &cb); err != nil {
			continue
		}

		if cb.Payload == nil {
			// Stored by an earlier version: the result is in the message status.
			st, err := r.store.GetMessageStatus(item.cb.GwMsgID)
			if err != nil || st == nil || st.DLRStatus == "" {
				r.logger.Error("callback given up: the result of the message is unknown",
					zap.String("gw_msg_id", item.cb.GwMsgID), zap.Error(err))
				r.metrics.CallbackTotal.WithLabelValues("failed").Inc()
				_ = r.store.DeleteKey("callback:" + item.cb.GwMsgID)
				continue
			}
			cb.Payload = &DLRCallbackPayload{Event: "dlr", ID: item.cb.GwMsgID, Status: st.DLRStatus, To: st.To, From: st.From,
				Reference: cb.Reference, Timestamp: st.UpdatedAt}
		}

		if err := r.postCallback(cb.CallbackURL, cb.Payload); err != nil {
			r.enqueueCallbackRetry(cb.GwMsgID, &cb)
		} else {
			r.metrics.CallbackTotal.WithLabelValues("success").Inc()
			_ = r.store.DeleteKey("callback:" + cb.GwMsgID)
		}
	}
}
