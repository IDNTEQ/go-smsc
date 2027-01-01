package gateway

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/idnteq/go-smsc/smpp"
)

// SMSSubmitRequest is the JSON body for POST /api/v1/sms.
type SMSSubmitRequest struct {
	To                 string `json:"to"`
	From               string `json:"from"`
	Body               string `json:"body"`
	Encoding           string `json:"encoding"`               // gsm7 | ucs2 | auto (default auto)
	CallbackURL        string `json:"callback_url,omitempty"` // per-message DLR callback
	Reference          string `json:"reference,omitempty"`    // client reference
	RegisteredDelivery *bool  `json:"registered_delivery"`    // default true
	RequestAlert       *bool  `json:"request_alert"`          // ask for an alert when an absent handset is back (default: the pool's setting)
}

// SMSSubmitResponse is returned for each submitted message.
type SMSSubmitResponse struct {
	ID        string `json:"id"`
	Status    string `json:"status"` // accepted, rejected (by a filter) or failed
	To        string `json:"to"`
	Reference string `json:"reference,omitempty"`
	Reason    string `json:"reason,omitempty"` // why it was rejected
}

// restAccount is the account REST submits count as in the message log, the
// filters and the CDRs.
const restAccount = "rest-api"

// restFiltered checks a REST message against the filters. A refused message
// is logged as rejected; its id and the hit are returned.
func (r *Router) restFiltered(m *SMSSubmitRequest) (string, *FilterHit) {
	hit := r.filters.Check(restAccount, m.From, m.To, func() (string, bool) { return m.Body, true })
	if hit == nil {
		return "", nil
	}
	id := newMsgID()
	r.metrics.FilteredTotal.WithLabelValues(hit.Filter).Inc()
	r.metrics.Stage.count(stageRejected)
	if r.store != nil {
		_ = r.store.LogMessage(&MessageLogEntry{GwMsgID: id, ConnID: restAccount, SourceAddr: m.From, DestAddr: m.To, Status: "rejected", Reason: hit.Reason()})
	}
	return id, hit
}

// acceptREST stores a message from the REST API and sends it on its way.
func (r *Router) acceptREST(m *SMSSubmitRequest, key string) (string, error) {
	msg := &PendingSubmit{GwMsgID: newMsgID(), ConnID: restAccount, MSISDN: m.To, SourceAddr: m.From, RawBody: m.submitBody(), EnqueuedAt: time.Now(),
		CallbackURL: m.CallbackURL, Reference: m.Reference, KeyID: key}
	if err := r.acceptNow(msg); err != nil {
		r.metrics.Stage.count(stageFailed)
		return msg.GwMsgID, err
	}
	r.gwCorrelation.Set(msg.GwMsgID, newCorrelation(msg))
	r.enqueueForward(forwardTask{msg: msg})
	return msg.GwMsgID, nil
}

// SMSBatchRequest wraps multiple messages.
type SMSBatchRequest struct {
	Messages        []SMSSubmitRequest `json:"messages"`
	CallbackURL     string             `json:"callback_url,omitempty"`
	ReferencePrefix string             `json:"reference_prefix,omitempty"`
}

// submitBody builds the submit_sm body.
func (m *SMSSubmitRequest) submitBody() []byte {
	b := BuildSubmitSMBody(m.From, m.To, []byte(m.Body))
	if m.RequestAlert != nil {
		var v byte
		if *m.RequestAlert {
			v = 1
		}
		b = smpp.AppendTLV(b, smpp.TagSetDPF, []byte{v})
	}
	return b
}

// HandleHTTPSubmit handles POST /api/v1/sms
func (r *Router) HandleHTTPSubmit(w http.ResponseWriter, req *http.Request) {
	if r.Stopping() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the gateway is stopping"})
		return
	}
	var body SMSSubmitRequest
	if !decodeJSON(w, req, &body) {
		return
	}
	if body.To == "" || body.Body == "" {
		r.metrics.Stage.count(stageRejected)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to and body are required"})
		return
	}
	if body.CallbackURL != "" {
		if err := r.callbacks.CheckURL(req.Context(), body.CallbackURL); err != nil {
			r.metrics.Stage.count(stageRejected)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "callback_url: " + err.Error()})
			return
		}
	}
	if id, hit := r.restFiltered(&body); hit != nil {
		writeJSON(w, http.StatusUnprocessableEntity, SMSSubmitResponse{ID: id, Status: "rejected", To: body.To, Reference: body.Reference, Reason: hit.Reason()})
		return
	}

	// What is accepted must survive a crash.
	gwMsgID, err := r.acceptREST(&body, keyID(req))
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "cannot store the message"})
		return
	}
	r.metrics.SubmitTotal.WithLabelValues("rest_accepted").Inc()

	writeJSON(w, http.StatusAccepted, SMSSubmitResponse{
		ID:        gwMsgID,
		Status:    "accepted",
		To:        body.To,
		Reference: body.Reference,
	})
}

// HandleHTTPBatchSubmit handles POST /api/v1/sms/batch
func (r *Router) HandleHTTPBatchSubmit(w http.ResponseWriter, req *http.Request) {
	if r.Stopping() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the gateway is stopping"})
		return
	}
	var batch SMSBatchRequest
	if !decodeJSON(w, req, &batch) {
		return
	}
	if len(batch.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "messages array is empty"})
		return
	}
	if len(batch.Messages) > 1000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max 1000 messages per batch"})
		return
	}

	// Every callback URL is checked before any message is accepted.
	var urls []string
	for i := range batch.Messages {
		if u := cmp.Or(batch.Messages[i].CallbackURL, batch.CallbackURL); u != "" {
			urls = append(urls, u)
		}
	}
	if err := r.callbacks.CheckURLs(req.Context(), urls); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errCallbackLookup) {
			status = http.StatusServiceUnavailable
		}
		r.metrics.Stage.count(stageRejected)
		writeJSON(w, status, map[string]string{"error": "callback_url: " + err.Error() + "; no message was accepted"})
		return
	}

	// Side by side, so that they share a transaction.
	results := make([]SMSSubmitResponse, len(batch.Messages))
	var wg sync.WaitGroup
	for i, msg := range batch.Messages {
		if msg.CallbackURL == "" {
			msg.CallbackURL = batch.CallbackURL
		}
		if msg.Reference == "" && batch.ReferencePrefix != "" {
			msg.Reference = fmt.Sprintf("%s-%d", batch.ReferencePrefix, i)
		}
		wg.Go(func() {
			if id, hit := r.restFiltered(&msg); hit != nil {
				results[i] = SMSSubmitResponse{ID: id, Status: "rejected", To: msg.To, Reference: msg.Reference, Reason: hit.Reason()}
				return
			}
			id, err := r.acceptREST(&msg, keyID(req))
			results[i] = SMSSubmitResponse{ID: id, Status: "accepted", To: msg.To, Reference: msg.Reference}
			if err != nil {
				results[i].Status = "failed"
			}
		})
	}
	wg.Wait()

	accepted := 0
	for _, res := range results {
		if res.Status == "accepted" {
			accepted++
		}
	}
	r.metrics.SubmitTotal.WithLabelValues("rest_accepted").Add(float64(accepted))
	writeJSON(w, http.StatusAccepted, results)
}

// HandleHTTPQuery handles GET /api/v1/sms/{id}
func (r *Router) HandleHTTPQuery(w http.ResponseWriter, req *http.Request) {
	id := req.PathValue("id") // Go 1.22+ pattern matching
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}

	// Only the key that sent a message can read it.
	if r.store != nil {
		e, err := r.store.GetMessage(id)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the database does not answer"})
			return
		}
		if e != nil && e.keyID != "" && e.keyID == keyID(req) {
			status := e.Status
			if e.waiting {
				status = "waiting" // for its next attempt
			}
			resp := map[string]any{"id": id, "status": status, "to": e.DestAddr}
			for k, v := range map[string]string{"from": e.SourceAddr, "reference": e.reference, "dlr_status": e.DLRStatus, "reason": e.Reason, "smsc_msg_id": e.SmscMsgID} {
				if v != "" {
					resp[k] = v
				}
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}

	writeJSON(w, http.StatusNotFound, map[string]string{"error": "message not found"})
}

// keyID is the ID of the API key of a REST request.
func keyID(req *http.Request) string {
	if k := GetAPIKey(req); k != nil {
		return k.ID
	}
	return ""
}

// RegisterRESTRoutes mounts the REST API endpoints.
func (r *Router) RegisterRESTRoutes(mux *http.ServeMux, keyStore *APIKeyStore) {
	auth := APIKeyAuthMiddleware(keyStore)
	mux.Handle("POST /api/v1/sms", auth(http.HandlerFunc(r.HandleHTTPSubmit)))
	mux.Handle("POST /api/v1/sms/batch", auth(http.HandlerFunc(r.HandleHTTPBatchSubmit)))
	mux.Handle("GET /api/v1/sms/{id}", auth(http.HandlerFunc(r.HandleHTTPQuery)))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
