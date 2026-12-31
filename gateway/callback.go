package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
)

// CallbackRecord is the callback URL of a message from the REST API, stored
// under "callback:{id}" until its receipt comes.
type CallbackRecord struct {
	GwMsgID     string `json:"gw_msg_id"`
	CallbackURL string `json:"callback_url"`
	Reference   string `json:"reference"`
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

func receiptCallback(cb *CallbackRecord, status, to, from string, at time.Time) (*queuedCallback, error) {
	body, err := json.Marshal(DLRCallbackPayload{Event: "dlr", ID: cb.GwMsgID, Status: status, To: to, From: from,
		Reference: cb.Reference, Timestamp: at})
	return &queuedCallback{URL: cb.CallbackURL, GwMsgID: cb.GwMsgID, Payload: body}, err
}

// deliverDLRCallback queues the callback of a receipt, if the message has one
// (webhooks.go). An error means that it could not be stored.
func (r *Router) deliverDLRCallback(gwMsgID, status, destAddr, sourceAddr string) error {
	if r.store == nil {
		return nil
	}
	var cb CallbackRecord
	if err := r.store.GetJSON("callback:"+gwMsgID, &cb); errors.Is(err, pebble.ErrNotFound) {
		return nil
	} else if err != nil {
		return fmt.Errorf("%w: %w", errNotKept, err)
	}
	c, err := receiptCallback(&cb, status, destAddr, sourceAddr, time.Now())
	if err == nil {
		err = r.webhooks.add(c, nil, "callback:"+gwMsgID)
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
	c := &queuedCallback{URL: callbackURL, Payload: body}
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
