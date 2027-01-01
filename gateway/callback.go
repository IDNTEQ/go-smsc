package gateway

import (
	"encoding/json"
	"fmt"
	"time"
)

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

// receiptCallback is the callback for the receipt of a message, nil if the
// message has no callback URL.
func receiptCallback(url, gwMsgID, reference, status, to, from string) *queuedCallback {
	if url == "" {
		return nil
	}
	body, _ := json.Marshal(DLRCallbackPayload{Event: "dlr", ID: gwMsgID, Status: status, To: to, From: from, Reference: reference, Timestamp: time.Now()})
	return newCallback(url, gwMsgID, body)
}

// endWithCallback moves a message from the REST API to the log and queues its
// callback in the same transaction. An error means that neither is stored.
func (r *Router) endWithCallback(res result) error {
	if res.http != nil {
		r.webhooks.coming(res.http, nil)
	}
	done := make(chan error, 1)
	r.store.End(res, func(err error) { done <- err })
	err := <-done
	if res.http != nil {
		r.webhooks.stored(res.http, err)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errNotKept, err)
	}
	return nil
}

// deliverMOCallback queues an MO for the callback URL of its route. It waits up
// to wait for the first attempt and reports whether the target took the MO with
// it. An error means that the MO could not be stored either.
func (r *Router) deliverMOCallback(callbackURL, sourceAddr, destAddr string, payload []byte, wait time.Duration) (bool, error) {
	body, err := json.Marshal(MOCallbackPayload{Event: "mo", From: sourceAddr, To: destAddr, Body: string(payload), Timestamp: time.Now()})
	if err != nil {
		return false, err
	}
	if r.store == nil {
		if err := postCallback(r.webhooks.ctx, r.webhooks.client, callbackURL, body); err != nil {
			return false, fmt.Errorf("%w: %w", errNotKept, err)
		}
		r.metrics.CallbackTotal.WithLabelValues("success").Inc()
		return true, nil
	}
	first := make(chan error, 1)
	c := newCallback(callbackURL, "", body)
	if err := r.webhooks.add(c, first); err != nil {
		return false, fmt.Errorf("%w: %w", errNotKept, err)
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case err := <-first:
		return err == nil, nil
	case <-t.C:
		r.webhooks.notWaiting(c)
		return false, nil
	}
}
