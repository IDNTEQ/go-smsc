package gateway

import (
	"sync/atomic"

	"github.com/idnteq/go-smsc/smpp"
)

// SMPPSubmitter wraps an smpp.Pool to implement the Submitter interface.
type SMPPSubmitter struct {
	pool *smpp.Pool
	sent atomic.Uint64
}

// NewSMPPSubmitter creates a Submitter backed by an SMPP connection pool.
func NewSMPPSubmitter(pool *smpp.Pool) *SMPPSubmitter {
	return &SMPPSubmitter{pool: pool}
}

// SubmitRaw forwards the raw submit_sm body byte-for-byte to the SMPP pool.
func (s *SMPPSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	s.sent.Add(1)
	return s.pool.SubmitRaw(body)
}

// Sent returns how many submits were handed to the pool.
func (s *SMPPSubmitter) Sent() uint64 { return s.sent.Load() }

// ActiveConnections returns the number of bound SMPP connections.
func (s *SMPPSubmitter) ActiveConnections() int {
	return s.pool.ActiveConnections()
}

// IsHealthy returns true if the pool has at least one active connection.
func (s *SMPPSubmitter) IsHealthy() bool {
	return s.pool.ActiveConnections() > 0
}

// Window returns the submits waiting for their response and the window size
// of the pool.
func (s *SMPPSubmitter) Window() (used, size int) {
	return s.pool.Window()
}

// Close shuts down the underlying SMPP pool.
func (s *SMPPSubmitter) Close() error {
	return s.pool.Close()
}

// Pool returns the underlying smpp.Pool for backward compatibility.
func (s *SMPPSubmitter) Pool() *smpp.Pool {
	return s.pool
}
