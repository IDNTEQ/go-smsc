package gateway

import "github.com/idnteq/go-smsc/smpp"

// Submitter is the interface for downstream message delivery.
type Submitter interface {
	// SubmitRaw sends a raw SMPP submit_sm body.
	SubmitRaw(body []byte) (*smpp.SubmitResponse, error)

	// ActiveConnections returns the number of active downstream connections.
	ActiveConnections() int

	// IsHealthy returns whether the submitter can accept messages.
	IsHealthy() bool

	// Close shuts down the submitter.
	Close() error
}

// pathed is a submitter whose messages all take one delivery path (stage.go).
type pathed interface {
	Path() string
}

// reserver is a submitter whose messages wait for a place in a window and for
// their turn under a rate limit before they are sent.
type reserver interface {
	pathed
	// Reserve waits until a message can be sent now. The caller sends exactly
	// one with the place it gets, or releases that. While the next hop is not connected it asks
	// leave, and fails with smpp.ErrNotBound once the message can go elsewhere.
	Reserve(leave func() bool) (reserved, error)
}

// reserved is the place of one message at its next hop.
type reserved interface {
	SubmitRaw(body []byte) (*smpp.SubmitResponse, error)
	Release()
}

// pathSubmitter is a submitter that chooses the delivery path per message and
// reports it with the response.
type pathSubmitter interface {
	SubmitPath(body []byte) (*smpp.SubmitResponse, string, error)
}

// notServedError is a response of a submitter that does not serve the
// destination at all, e.g. the 5G module for a subscriber the UDM does not
// know, or a network gateway pool with fallback_on: the router tries the route's next pool in the same attempt. Without
// one it ends the attempt with the wrapped response; with one that is not connected a permanent failure waits.
type notServedError struct {
	*smpp.StatusError
	Reason string
}

func (e *notServedError) Unwrap() error { return e.StatusError }

func (e *notServedError) Error() string {
	return e.StatusError.Error() + " (not served on this path: " + e.Reason + ")"
}
