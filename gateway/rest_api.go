package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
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
	Status    string `json:"status"`
	To        string `json:"to"`
	Reference string `json:"reference,omitempty"`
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

	// Generate gateway message ID
	gwMsgID := r.nextMsgID()

	// Build submit_sm PDU body
	rawBody := body.submitBody()

	// Store correlation
	corr := &correlation{
		GwMsgID:     gwMsgID,
		NorthConnID: "rest-api", // Special marker for REST submissions
		MSISDN:      body.To,
		SubmittedAt: time.Now(),
	}
	r.gwCorrelation.Set(gwMsgID, corr)

	// What is accepted must survive a crash.
	stored := &PendingSubmit{GwMsgID: gwMsgID, ConnID: "rest-api", MSISDN: body.To, SourceAddr: body.From, RawBody: rawBody, EnqueuedAt: time.Now()}
	if err := r.recordDelivery(stored); err != nil {
		r.metrics.Stage.count(stageFailed)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "cannot store the message"})
		return
	}

	// Write durable status for REST query lifecycle tracking.
	if r.store != nil {
		_ = r.store.SetMessageStatus(&MessageStatus{
			GwMsgID:   gwMsgID,
			To:        body.To,
			From:      body.From,
			Reference: body.Reference,
			Status:    "accepted",
			KeyID:     keyID(req),
			UpdatedAt: time.Now(),
		})
	}

	// Store callback record if callback URL provided
	callbackURL := body.CallbackURL
	if callbackURL != "" && r.store != nil {
		_ = r.store.SetJSON("callback:"+gwMsgID, &CallbackRecord{
			GwMsgID:     gwMsgID,
			CallbackURL: callbackURL,
			Reference:   body.Reference,
			Retries:     0,
		})
	}

	// Enqueue for southbound forwarding
	r.enqueueForward(forwardTask{msg: stored})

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
	checked := map[string]bool{}
	for i := range batch.Messages {
		u := batch.Messages[i].CallbackURL
		if u == "" {
			u = batch.CallbackURL
		}
		if u == "" || checked[u] {
			continue
		}
		if err := r.callbacks.CheckURL(req.Context(), u); err != nil {
			r.metrics.Stage.count(stageRejected)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "callback_url: " + err.Error()})
			return
		}
		checked[u] = true
	}

	results := make([]SMSSubmitResponse, 0, len(batch.Messages))
	for i, msg := range batch.Messages {
		if msg.CallbackURL == "" {
			msg.CallbackURL = batch.CallbackURL
		}
		if msg.Reference == "" && batch.ReferencePrefix != "" {
			msg.Reference = fmt.Sprintf("%s-%d", batch.ReferencePrefix, i)
		}

		gwMsgID := r.nextMsgID()
		rawBody := msg.submitBody()

		corr := &correlation{
			GwMsgID: gwMsgID, NorthConnID: "rest-api",
			MSISDN: msg.To, SubmittedAt: time.Now(),
		}
		r.gwCorrelation.Set(gwMsgID, corr)

		stored := &PendingSubmit{GwMsgID: gwMsgID, ConnID: "rest-api", MSISDN: msg.To, SourceAddr: msg.From, RawBody: rawBody, EnqueuedAt: time.Now()}
		if err := r.recordDelivery(stored); err != nil {
			r.metrics.Stage.count(stageFailed)
			results = append(results, SMSSubmitResponse{ID: gwMsgID, Status: "failed", To: msg.To, Reference: msg.Reference})
			continue
		}

		// Write durable status for REST query lifecycle tracking.
		if r.store != nil {
			_ = r.store.SetMessageStatus(&MessageStatus{
				GwMsgID:   gwMsgID,
				To:        msg.To,
				From:      msg.From,
				Reference: msg.Reference,
				Status:    "accepted",
				KeyID:     keyID(req),
				UpdatedAt: time.Now(),
			})
		}

		if msg.CallbackURL != "" && r.store != nil {
			_ = r.store.SetJSON("callback:"+gwMsgID, &CallbackRecord{
				GwMsgID: gwMsgID, CallbackURL: msg.CallbackURL,
				Reference: msg.Reference,
			})
		}

		r.enqueueForward(forwardTask{msg: stored})

		results = append(results, SMSSubmitResponse{ID: gwMsgID, Status: "accepted", To: msg.To, Reference: msg.Reference})
	}

	r.metrics.SubmitTotal.WithLabelValues("rest_accepted").Add(float64(len(results)))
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
		st, err := r.store.GetMessageStatus(id)
		if err == nil && st != nil && st.KeyID != "" && st.KeyID == keyID(req) {
			resp := map[string]any{
				"id":     id,
				"status": st.Status,
				"to":     st.To,
			}
			if st.From != "" {
				resp["from"] = st.From
			}
			if st.Reference != "" {
				resp["reference"] = st.Reference
			}
			if st.DLRStatus != "" {
				resp["dlr_status"] = st.DLRStatus
			}
			if st.Reason != "" {
				resp["reason"] = st.Reason
			}
			if st.SmscMsgID != "" {
				resp["smsc_msg_id"] = st.SmscMsgID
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
