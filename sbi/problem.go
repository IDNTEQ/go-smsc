package sbi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// ProblemDetails is the error body of every SBI operation (TS 29.571
// 5.2.4.1, RFC 9457).
type ProblemDetails struct {
	Type              string         `json:"type,omitempty"`
	Title             string         `json:"title,omitempty"`
	Status            int            `json:"status,omitempty"`
	Detail            string         `json:"detail,omitempty"`
	Instance          string         `json:"instance,omitempty"`
	Cause             string         `json:"cause,omitempty"`
	InvalidParams     []InvalidParam `json:"invalidParams,omitempty"`
	SupportedFeatures string         `json:"supportedFeatures,omitempty"`
}

// InvalidParam names a parameter of a request that was refused.
type InvalidParam struct {
	Param  string `json:"param"`
	Reason string `json:"reason,omitempty"`
}

// Application errors used by the operations of this package (TS 29.540
// 6.1.7.3, TS 29.577 6.1.7.3, TS 29.579 6.1.7.3, TS 29.503, TS 29.500
// 5.2.7.2).
const (
	CauseSMSPayloadMissing       = "SMS_PAYLOAD_MISSING"
	CauseSMSPayloadError         = "SMS_PAYLOAD_ERROR"
	CauseUserNotFound            = "USER_NOT_FOUND"
	CauseContextNotFound         = "CONTEXT_NOT_FOUND"
	CauseRoutingInfoNotFound     = "ROUTING_INFO_NOT_FOUND"
	CauseServiceNotAllowed       = "SERVICE_NOT_ALLOWED"
	CauseServiceNotProvisioned   = "SERVICE_NOT_PROVISIONED"
	CauseAbsentSubscriberSM      = "ABSENT_SUBSCRIBER_SM"
	CauseUnknownSCAddress        = "UNKNOWN_SERVICE_CENTRE_ADDRESS"
	CauseSCCongestion            = "SERVICE_CENTRE_CONGESTION"
	CauseUserNotServiceCenter    = "USER_NOT_SERVICE_CENTER"
	CauseFacilityNotSupported    = "FACILITY_NOT_SUPPORTED"
	CauseInvalidSMEAddress       = "INVALID_SME_ADDRESS"
	CauseUnreachableSMSSC        = "UNREACHABLE_SMS_SC"
	CauseMandatoryIEIncorrect    = "MANDATORY_IE_INCORRECT"
	CauseMandatoryIEMissing      = "MANDATORY_IE_MISSING"
	CauseUnspecifiedNFFailure    = "UNSPECIFIED_NF_FAILURE"
	CauseNFCongestion            = "NF_CONGESTION"
	CauseInsufficientResources   = "INSUFFICIENT_RESOURCES"
	CauseTargetNFNotReachable    = "TARGET_NF_NOT_REACHABLE"
	CauseTimedOutRequest         = "TIMED_OUT_REQUEST"
	CauseUENotReachable          = "UE_NOT_REACHABLE"
	CauseResourceURIStructureErr = "RESOURCE_URI_STRUCTURE_NOT_FOUND"
	CauseSubscriptionNotFound    = "SUBSCRIPTION_NOT_FOUND"
	CauseAccessTokenClaimMissing = "ACCESS_TOKEN_CLAIM_MISSING"
)

// Error is a response with a status other than 2xx. Problem is nil when the
// body had no problem details.
type Error struct {
	Op      string
	Status  int
	Problem *ProblemDetails
	// RetryAfter is the Retry-After of a 429 or 503 response, in seconds; 0
	// when absent.
	RetryAfter int
}

func (e *Error) Error() string {
	s := fmt.Sprintf("%s: HTTP %d", e.Op, e.Status)
	if e.Problem != nil {
		if e.Problem.Cause != "" {
			s += " " + e.Problem.Cause
		}
		if e.Problem.Detail != "" {
			s += ": " + e.Problem.Detail
		}
	}
	return s
}

// Cause returns the application error of the problem details, "" if none.
func (e *Error) Cause() string {
	if e.Problem == nil {
		return ""
	}
	return e.Problem.Cause
}

// AsError returns the *Error in err's chain, nil if there is none.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// TransportError is a request that got no HTTP response: the connection
// could not be made, broke, or the answer did not come in time. Sent is false
// when the request certainly did not reach the peer (the connection was never
// made); when true it may have been processed.
type TransportError struct {
	Op   string
	Sent bool
	Err  error
}

func (e *TransportError) Error() string {
	if e.Sent {
		return fmt.Sprintf("%s: no answer: %v", e.Op, e.Err)
	}
	return fmt.Sprintf("%s: not sent: %v", e.Op, e.Err)
}

func (e *TransportError) Unwrap() error { return e.Err }

// WriteProblem answers a request with problem details.
func WriteProblem(w http.ResponseWriter, status int, cause, detail string) {
	writeProblem(w, ProblemDetails{Status: status, Cause: cause, Detail: detail})
}

func writeProblem(w http.ResponseWriter, pd ProblemDetails) {
	pd.Title = http.StatusText(pd.Status)
	b, _ := json.Marshal(pd)
	w.Header().Set("Content-Type", ContentTypeProblem)
	w.WriteHeader(pd.Status)
	_, _ = w.Write(b)
}
