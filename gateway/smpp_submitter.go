package gateway

import (
	"sync/atomic"

	"github.com/idnteq/go-smsc/smpp"
)

// SMPPSubmitter wraps an smpp.Pool to implement the Submitter interface.
type SMPPSubmitter struct {
	pool *smpp.Pool
	sent atomic.Uint64
	path string // delivery path of the pool (stage metrics)

	fallbackOn []string   // SouthboundPoolConfig.FallbackOn
	share      *poolShare // nil: not a pool of the PoolManager
}

// NewSMPPSubmitter creates a Submitter backed by an SMPP connection pool.
func NewSMPPSubmitter(pool *smpp.Pool) *SMPPSubmitter {
	return &SMPPSubmitter{pool: pool}
}

// SubmitRaw forwards the raw submit_sm body byte-for-byte to the SMPP pool.
func (s *SMPPSubmitter) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	place, err := s.Reserve(nil)
	if err != nil {
		return nil, err
	}
	return place.SubmitRaw(body)
}

// Reserve waits for a place in the window and for the turn under max_tps.
func (s *SMPPSubmitter) Reserve(leave func() bool) (reserved, error) {
	slot, err := s.pool.ReserveUnless(leave)
	if err != nil {
		return nil, err
	}
	return &smppPlace{slot, s}, nil
}

type smppPlace struct {
	*smpp.Slot
	s *SMPPSubmitter
}

func (p *smppPlace) SubmitRaw(body []byte) (*smpp.SubmitResponse, error) {
	p.s.sent.Add(1)
	resp, err := p.Slot.SubmitRaw(body)
	return p.s.notServed(resp), err
}

// Stats says how full the pool is and which limit holds messages back.
func (s *SMPPSubmitter) Stats() smpp.PoolStats { return s.pool.Stats() }

// Path returns the delivery path of the pool: smpp, or map or diameter for a
// network gateway behind it.
func (s *SMPPSubmitter) Path() string {
	if s.path == "" {
		return PathSMPP
	}
	return s.path
}

// Sent returns how many submits were handed to the pool.
func (s *SMPPSubmitter) Sent() uint64 { return s.sent.Load() }

// ActiveConnections returns the number of bound SMPP connections.
func (s *SMPPSubmitter) ActiveConnections() int {
	return s.pool.ActiveConnections()
}

// IsHealthy returns true if the pool has at least one active connection, here or
// at another instance.
func (s *SMPPSubmitter) IsHealthy() bool {
	return s.pool.ActiveConnections() > 0 || s.share != nil && s.share.elsewhere.Load()
}

// Window returns the submits waiting for their response and the window size
// of the pool.
func (s *SMPPSubmitter) Window() (used, size int) {
	return s.pool.Window()
}

// StopSending makes submits fail that are not on the wire yet.
func (s *SMPPSubmitter) StopSending() { s.pool.StopSending() }

// Close shuts down the underlying SMPP pool.
func (s *SMPPSubmitter) Close() error {
	if s.share != nil {
		s.share.mu.Lock()
		s.share.closed = true
		s.share.mu.Unlock()
	}
	return s.pool.Close()
}
