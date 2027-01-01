package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// SubmitRecord represents a submitted message stored in the Pebble KV store.
// Both GwMsgID (returned to engine) and SmscMsgID (from downstream SMSC)
// are persisted so crash recovery can reconstruct DLR correlation correctly.
type SubmitRecord struct {
	GwMsgID     string    `json:"gw_msg_id"`   // Gateway-generated ID (sent to engine)
	SmscMsgID   string    `json:"smsc_msg_id"` // Downstream SMSC ID (for DLR correlation)
	NorthConnID string    `json:"north_conn_id"`
	MSISDN      string    `json:"msisdn"`
	SourceAddr  string    `json:"source_addr"`
	Payload     []byte    `json:"payload"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// PendingSubmit represents a southbound submit_sm that failed and is queued
// for retry. After MaxSubmitRetries, a synthetic failure DLR is sent to the
// engine so the card doesn't stay stuck in awaiting_dlr.
type PendingSubmit struct {
	GwMsgID    string    `json:"gw_msg_id"`
	ConnID     string    `json:"conn_id"`
	MSISDN     string    `json:"msisdn"`
	SourceAddr string    `json:"source_addr"`
	RawBody    []byte    `json:"raw_body"` // full submit_sm body, forwarded byte-for-byte
	RetryCount int       `json:"retry_count"`
	EnqueuedAt time.Time `json:"enqueued_at"`
	// Set for a message held by a delivery policy (delivery.go).
	NextAttempt time.Time `json:"next_attempt,omitzero"`
	Deadline    time.Time `json:"deadline,omitzero"`
	// LastError is the last negative response, for the receipt at the end.
	LastError *smpp.StatusError `json:"last_error,omitempty"`
	// Route and Pool: the MT route prefix and the pool of the last attempt.
	Route string `json:"route,omitempty"`
	Pool  string `json:"pool,omitempty"`
	// AwaitHandset: the last attempt found the handset unavailable
	// (delivery_failure_reason 0); the message waits for it to come back.
	AwaitHandset bool `json:"await_handset,omitempty"`
	// Lane is the next hop the message waits for room at (lanes.go); empty in
	// the general queue.
	Lane string `json:"lane,omitempty"`
	// ThrottledSince: the SMSC has refused the message as one too many since
	// then (waitThrottled).
	ThrottledSince time.Time `json:"throttled_since,omitzero"`
	// Only in an active record: how far the delivery has come.
	Sent      bool   `json:"sent,omitempty"`        // the SMSC may have the message
	SmscMsgID string `json:"smsc_msg_id,omitempty"` // it was delivered
	// ReceiptDue: it was delivered, and the receipt that its pool sends right
	// behind the answer, only once, has not come yet (lost_receipts.go).
	ReceiptDue bool `json:"receipt_due,omitempty"`
	// DeliveredAt is when the pool with response_after_delivery answered that
	// the message was delivered.
	DeliveredAt time.Time     `json:"delivered_at,omitzero"`
	Final       *finalReceipt `json:"final,omitempty"` // it was given up
	// Tried are the pools that said, in the current attempt, that they do not
	// serve the destination (notServedError).
	Tried map[string]bool `json:"tried,omitempty"`
	// inLane: a lane's worker sends the message (lanes.go).
	inLane bool
}

// PendingDeliver represents a DLR/MO that couldn't be delivered to an engine
// (e.g. disconnected) and is queued for retry.
type PendingDeliver struct {
	TargetConnID string    `json:"target_conn_id"`
	MSISDN       string    `json:"msisdn"`
	PDUBody      []byte    `json:"pdu_body"`
	ESMClass     byte      `json:"esm_class"`
	SourceAddr   string    `json:"source_addr"`
	DestAddr     string    `json:"dest_addr"`
	EnqueuedAt   time.Time `json:"enqueued_at"`
}

// MessageStore provides disk-backed message storage using Pebble.
// Key namespaces:
//   - "msg:{smppMsgID}"                  -> SubmitRecord (message cache)
//   - "retry:{timestamp}:{id}"          -> PendingDeliver (northbound retry queue)
//   - "submit-retry:{due}:{id}"         -> PendingSubmit (southbound retry queue)
//   - "submit-lane:{pool}:{due}:{id}"   -> PendingSubmit waiting for room at its next hop (lanes.go)
//   - "submit-wait:{msisdn}:{id}"       -> key of a held message in the retry queue
//   - "callback:{id}"                   -> CallbackRecord, the callback URL of a message without a receipt yet
//   - "webhook:{target}:{due}:{n}"      -> queuedCallback an HTTP target has not taken yet (webhooks.go)
//   - "submit-active:{id}"              -> PendingSubmit an accepted message that is not in the retry queue and has no result yet, or whose pool still owes the receipt
//
// Counts are approximate; atomic counters track entry counts so
// MessageCount()/PendingRetryCount() are O(1) instead of full prefix scans.
type MessageStore struct {
	pg     *pgStore // PROTOTYPE (pgbench_store.go): the path of a message is there
	db     *pebble.DB
	logger *zap.Logger

	// Incremental counters -- updated on write/delete, read via Load().
	msgCount     atomic.Int64             // msg: entries (approximate)
	retryCount   atomic.Int64             // retry: entries (approximate)
	submitQueued [queueCount]atomic.Int64 // submit-retry: entries by PendingSubmit.queue
	logCount     atomic.Int64             // log: entries (approximate)

	// submitRetryMu: draining the submit retry queue and moving messages in it
	// exclude each other.
	submitRetryMu sync.Mutex

	// Messages waiting for room at a next hop, by its name (submit-lane:).
	laneMu    sync.Mutex
	laneCount map[string]int
	dropMu    sync.Mutex // DropDeliver looks before it counts

	// Queues per account (queue_accounts.go).
	accounts accountQueues

	// recordMu serialises the changes of one message's log entry and REST
	// status, by its gateway id: two receipts for a message, or a receipt and
	// the submit's own result, must see each other's change.
	recordMu [numShards]sync.Mutex

	// logHook sees every message log entry that is written, with the status
	// it had before ("" for a new entry); the CDRs come from it (cdr.go). For
	// an update it runs under the message's recordMu.
	logHook atomic.Pointer[func(prev string, e *MessageLogEntry)]

	unsynced atomic.Bool // there are writes for syncLoop
	closeMu  sync.Mutex  // Close against Sync
	closed   bool
	stop     chan struct{}
	syncer   sync.WaitGroup
}

// NewMessageStore opens a Pebble database at the given directory.
func NewMessageStore(dataDir string, logger *zap.Logger) (*MessageStore, error) {
	opts := &pebble.Options{
		// Use modest cache; most reads are hot-path lookups that hit block cache
		Cache: pebble.NewCache(64 << 20), // 64MB
	}
	defer opts.Cache.Unref()

	db, err := pebble.Open(dataDir, opts)
	if err != nil {
		return nil, fmt.Errorf("open pebble store at %s: %w", dataDir, err)
	}

	s := &MessageStore{db: db, logger: logger, stop: make(chan struct{}), laneCount: map[string]int{}}
	s.accounts.init()
	if err := s.countSubmitQueues(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("count the submit retry queue: %w", err)
	}
	if err := s.countReceiptQueue(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("count the receipt queue: %w", err)
	}
	if err := s.loadPaused(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read the paused accounts: %w", err)
	}
	if s.pg, err = openPGStore(logger); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("PostgreSQL: %w", err)
	}
	s.syncer.Add(1)
	go s.syncLoop()
	return s, nil
}

// syncInterval is how much of the last writes a crash can lose. Pebble keeps
// up to 32 KB of them in memory until something asks for a sync.
const syncInterval = 10 * time.Millisecond

// syncLoop brings the writes of the delivery records to the disk.
func (s *MessageStore) syncLoop() {
	defer s.syncer.Done()
	ticker := time.NewTicker(syncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if s.unsynced.Swap(false) {
				if err := s.db.LogData(nil, pebble.Sync); err != nil {
					s.logger.Error("cannot sync the store", zap.Error(err))
				}
			}
		case <-s.stop:
			return
		}
	}
}

// StoreSubmit persists the record of a submit the SMSC accepted, by the id it
// gave. It is written at once: the router publishes the correlation after it,
// and the receipt's DeleteSubmit must not be overtaken.
func (s *MessageStore) StoreSubmit(record *SubmitRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal submit record: %w", err)
	}
	if err := s.db.Set([]byte("msg:"+record.SmscMsgID), data, pebble.NoSync); err != nil {
		return err
	}
	s.msgCount.Add(1)
	return nil
}

// GetSubmit retrieves a submit record by SMPP message ID.
func (s *MessageStore) GetSubmit(smppMsgID string) (*SubmitRecord, error) {
	if s.pg != nil {
		return s.pg.find(smppMsgID)
	}
	key := []byte("msg:" + smppMsgID)
	data, closer, err := s.db.Get(key)
	if err != nil {
		if err == pebble.ErrNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("get submit record: %w", err)
	}
	defer func() { _ = closer.Close() }()

	var record SubmitRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("unmarshal submit record: %w", err)
	}
	return &record, nil
}

// DeleteSubmit removes a submit record keyed by SMSC message ID.
func (s *MessageStore) DeleteSubmit(smscMsgID string) error {
	if s.pg != nil {
		return nil // EndDelivery
	}
	defer s.unsynced.Store(true)
	key := []byte("msg:" + smscMsgID)
	if err := s.db.Delete(key, pebble.NoSync); err != nil {
		return err
	}
	s.msgCount.Add(-1)
	return nil
}

// retryKey is the key of a pending deliver. It sorts by time.
func retryKey(id string, pending *PendingDeliver) string {
	return fmt.Sprintf("retry:%020d:%s", pending.EnqueuedAt.UnixNano(), id)
}

// EnqueueRetry stores a pending deliver for later retry.
func (s *MessageStore) EnqueueRetry(id string, pending *PendingDeliver) error {
	data, err := json.Marshal(pending)
	if err != nil {
		return fmt.Errorf("marshal pending deliver: %w", err)
	}
	defer s.unsynced.Store(true)
	if err := s.db.Set([]byte(retryKey(id, pending)), data, pebble.NoSync); err != nil {
		return err
	}
	s.retryCount.Add(1)
	s.accounts.addDeliver(pending, 1)
	return nil
}

// storedDeliver is an entry of the queue of receipts and MO.
type storedDeliver struct {
	key string
	PendingDeliver
}

var errEnough = errors.New("enough")

// StoredDelivers returns the receipts and MO that take accepts, oldest first,
// and removes those older than maxAge. It reads on while more says so. The
// entries stay in the store until DropDeliver.
func (s *MessageStore) StoredDelivers(maxAge time.Duration, more func() bool, take func(*storedDeliver) bool) ([]*storedDeliver, error) {
	stale := time.Now().Add(-maxAge)
	var out, old []*storedDeliver
	err := s.ScanPrefix("retry:", func(key string, data []byte) error {
		if !more() {
			return errEnough
		}
		d := &storedDeliver{key: key}
		if err := json.Unmarshal(data, &d.PendingDeliver); err != nil {
			return nil
		}
		switch {
		case d.EnqueuedAt.Before(stale):
			old = append(old, d)
		case take(d):
			out = append(out, d)
		}
		return nil
	})
	if errors.Is(err, errEnough) {
		err = nil
	}
	for _, d := range old {
		if err := s.DropDeliver(d); err != nil {
			return out, err
		}
	}
	return out, err
}

// HasDeliver reports whether an entry of StoredDelivers is still there.
func (s *MessageStore) HasDeliver(d *storedDeliver) (bool, error) {
	_, closer, err := s.db.Get([]byte(d.key))
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, closer.Close()
}

// DropDeliver removes an entry of StoredDelivers. One that is gone already, for
// example because it expired while its client was answering, is not counted
// again.
func (s *MessageStore) DropDeliver(d *storedDeliver) error {
	s.dropMu.Lock()
	defer s.dropMu.Unlock()
	_, closer, err := s.db.Get([]byte(d.key))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	_ = closer.Close()
	if err := s.db.Delete([]byte(d.key), pebble.NoSync); err != nil {
		return err
	}
	s.retryCount.Add(-1)
	s.accounts.addDeliver(&d.PendingDeliver, -1)
	return nil
}

const (
	submitRetryPrefix = "submit-retry:"
	submitLanePrefix  = "submit-lane:"
)

// lanePrefix is the key prefix of the messages waiting for room at a next hop.
func lanePrefix(pool string) string { return submitLanePrefix + url.QueryEscape(pool) + ":" }

// retryKeys returns the keys of a queued submit: its place in the queue, by
// the time it is due, and for a held message the one to find it by handset.
func (p *PendingSubmit) retryKeys() (queue, wait []byte) {
	due := p.EnqueuedAt
	if !p.NextAttempt.IsZero() {
		due = p.NextAttempt
		wait = []byte("submit-wait:" + waitKeyDigits(p.MSISDN) + ":" + p.GwMsgID)
	}
	prefix := submitRetryPrefix
	if p.Lane != "" {
		prefix = lanePrefix(p.Lane)
	}
	return []byte(fmt.Sprintf("%s%020d:%s", prefix, due.UnixNano(), p.GwMsgID)), wait
}

// queue is what a message in the submit retry queue waits for.
func (p *PendingSubmit) queue() int {
	switch {
	case p.AwaitHandset:
		return queueCoverage
	case p.NextAttempt.IsZero() && p.RetryCount == 0 && p.ThrottledSince.IsZero():
		return queueReady // waits for room
	default:
		return queueRetry
	}
}

func (p *PendingSubmit) activeKey() []byte { return []byte("submit-active:" + p.GwMsgID) }

// AcceptDelivery records a new message. The function it returns waits until
// the message is stored.
func (s *MessageStore) AcceptDelivery(p *PendingSubmit) func() error {
	if s.pg != nil {
		return s.pg.accept(p)
	}
	err := s.RecordDelivery(p)
	return func() error { return err }
}

// RecordDelivery records how far the delivery has come, for ActiveDeliveries.
// That a message is about to be sent is on the disk when this returns:
// otherwise a crash could lead to a second copy.
func (s *MessageStore) RecordDelivery(p *PendingSubmit) error {
	if s.pg != nil {
		return nil // AcceptDelivery, markSent, answered and EndDelivery
	}
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal pending submit: %w", err)
	}
	opts := pebble.NoSync
	if p.Sent && p.SmscMsgID == "" && p.Final == nil {
		opts = pebble.Sync
	}
	defer s.unsynced.Store(true) // after the write, or syncLoop could miss it
	return s.db.Set(p.activeKey(), data, opts)
}

// EndDelivery removes the record of RecordDelivery or DrainSubmitRetries. The
// removal waits for the disk, so it looks first: the record of a message that an
// SMSC only accepted is long gone when the receipt comes.
func (s *MessageStore) EndDelivery(gwMsgID string) {
	if s.pg != nil {
		s.pg.end(gwMsgID)
		return
	}
	if there, err := s.DeliveryRecorded(gwMsgID); err == nil && !there {
		return
	}
	defer s.unsynced.Store(true)
	_ = s.DeleteKey(string((&PendingSubmit{GwMsgID: gwMsgID}).activeKey()))
}

// DeliveryRecorded reports whether a message has a record of RecordDelivery.
func (s *MessageStore) DeliveryRecorded(gwMsgID string) (bool, error) {
	_, closer, err := s.db.Get((&PendingSubmit{GwMsgID: gwMsgID}).activeKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, closer.Close()
}

// ActiveDeliveries returns the messages that were being delivered when the
// gateway stopped. Call it before the first delivery.
func (s *MessageStore) ActiveDeliveries() ([]*PendingSubmit, error) {
	var out []*PendingSubmit
	err := s.ScanPrefix("submit-active:", func(_ string, data []byte) error {
		var p PendingSubmit
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		out = append(out, &p)
		return nil
	})
	return out, err
}

// EnqueueSubmitRetry puts a message into the retry queue. Its active record
// ends in the same write.
func (s *MessageStore) EnqueueSubmitRetry(pending *PendingSubmit) error {
	if s.pg != nil {
		s.countQueued(pending, 1)
		err := s.pg.park(pending)
		if err != nil {
			s.countQueued(pending, -1)
		}
		return err
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return fmt.Errorf("marshal pending submit: %w", err)
	}
	batch := s.db.NewBatch()
	defer func() { _ = batch.Close() }()
	key, wait := pending.retryKeys()
	_ = batch.Set(key, data, nil)
	if wait != nil {
		_ = batch.Set(wait, key, nil)
	}
	_ = batch.Delete(pending.activeKey(), nil)
	defer s.unsynced.Store(true)
	// Counted first: a drain can take the message out as soon as it is written.
	s.countQueued(pending, 1)
	if err := batch.Commit(pebble.NoSync); err != nil {
		s.countQueued(pending, -1)
		return err
	}
	return nil
}

// countQueued counts a message into or out of the submit queue.
func (s *MessageStore) countQueued(p *PendingSubmit, delta int) {
	s.submitQueued[p.queue()].Add(int64(delta))
	s.accounts.add(p.ConnID, p.queue(), delta)
	if p.Lane != "" {
		s.laneMu.Lock()
		if s.laneCount[p.Lane] += delta; s.laneCount[p.Lane] <= 0 {
			delete(s.laneCount, p.Lane)
		}
		s.laneMu.Unlock()
	}
}

// LaneWaiting returns the stored messages that wait for room at a next hop.
func (s *MessageStore) LaneWaiting(pool string) int {
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	return s.laneCount[pool]
}

// Lanes returns the next hops that stored messages wait for.
func (s *MessageStore) Lanes() []string {
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	return slices.Collect(maps.Keys(s.laneCount))
}

// ReleaseSubmitRetries makes the messages held for a handset due at the given
// time and returns their number.
func (s *MessageStore) ReleaseSubmitRetries(msisdn string, due time.Time) (int, error) {
	s.submitRetryMu.Lock()
	defer s.submitRetryMu.Unlock()
	batch := s.db.NewBatch()
	defer func() { _ = batch.Close() }()
	n := 0
	err := s.ScanPrefix("submit-wait:"+waitKeyDigits(msisdn)+":", func(_ string, key []byte) error {
		var p PendingSubmit
		if err := s.GetJSON(string(key), &p); err == pebble.ErrNotFound {
			return nil
		} else if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		n++
		if p.NextAttempt.Before(due) {
			return nil
		}
		_ = batch.Delete(append([]byte(nil), key...), nil)
		p.NextAttempt = due
		data, err := json.Marshal(&p)
		if err != nil {
			return err
		}
		queue, wait := p.retryKeys()
		_ = batch.Set(queue, data, nil)
		_ = batch.Set(wait, queue, nil)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, batch.Commit(pebble.NoSync)
}

// DrainSubmitRetries takes up to limit submit retries that are due out of the
// queue. They are recorded as active in the same write, until EndDelivery or
// EnqueueSubmitRetry. Pass limit <= 0 for unlimited. A paused account's
// messages stay in the queue until it is resumed.
func (s *MessageStore) DrainSubmitRetries(limit int) ([]*PendingSubmit, error) {
	if s.pg != nil {
		return s.takePG("", limit)
	}
	return s.drainSubmits(submitRetryPrefix, limit)
}

// DrainLane does the same for the messages that wait for room at a next hop.
// Those of a paused account go to the general queue.
func (s *MessageStore) DrainLane(pool string, limit int) ([]*PendingSubmit, error) {
	if s.pg != nil {
		return s.takePG(pool, limit)
	}
	return s.drainSubmits(lanePrefix(pool), limit)
}

func (s *MessageStore) takePG(lane string, limit int) ([]*PendingSubmit, error) {
	list, err := s.pg.take(lane, limit)
	for _, p := range list {
		s.countQueued(p, -1)
		p.Lane = ""
	}
	return list, err
}

func (s *MessageStore) drainSubmits(prefix string, limit int) ([]*PendingSubmit, error) {
	s.submitRetryMu.Lock()
	defer s.submitRetryMu.Unlock()
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte(prefix),
		UpperBound: []byte(fmt.Sprintf("%s%020d:", prefix, time.Now().UnixNano())),
	})
	if err != nil {
		return nil, fmt.Errorf("create submit retry iterator: %w", err)
	}
	defer func() { _ = iter.Close() }()

	var results []*PendingSubmit
	var parked []string // lanes of the messages moved to the general queue
	batch := s.db.NewBatch()
	defer func() { _ = batch.Close() }()
	deleted := 0

	for iter.First(); iter.Valid(); iter.Next() {
		if limit > 0 && deleted >= limit {
			break
		}

		var pending PendingSubmit
		val, err := iter.ValueAndErr()
		if err != nil {
			continue
		}
		if err := json.Unmarshal(val, &pending); err != nil {
			continue
		}
		keyCopy := make([]byte, len(iter.Key()))
		copy(keyCopy, iter.Key())
		if s.accounts.paused(pending.ConnID) {
			if pending.Lane != "" {
				parked = append(parked, pending.Lane)
				pending.Lane = ""
				data, err := json.Marshal(&pending)
				if err != nil {
					return nil, err
				}
				queue, _ := pending.retryKeys()
				_ = batch.Delete(keyCopy, pebble.NoSync)
				_ = batch.Set(queue, data, pebble.NoSync)
			}
			continue
		}
		results = append(results, &pending)
		_ = batch.Delete(keyCopy, pebble.NoSync)
		if _, wait := pending.retryKeys(); wait != nil {
			_ = batch.Delete(wait, pebble.NoSync)
		}
		_ = batch.Set(pending.activeKey(), val, pebble.NoSync)
		deleted++
	}
	if deleted == 0 && len(parked) == 0 {
		return nil, nil
	}

	defer s.unsynced.Store(true)
	if err := batch.Commit(pebble.NoSync); err != nil {
		return nil, fmt.Errorf("commit submit retry drain batch: %w", err)
	}
	for _, p := range results {
		s.countQueued(p, -1)
		p.Lane = ""
	}
	s.laneMu.Lock()
	for _, l := range parked {
		if s.laneCount[l]--; s.laneCount[l] <= 0 {
			delete(s.laneCount, l)
		}
	}
	s.laneMu.Unlock()

	return results, nil
}

// PendingRetryCount returns the approximate number of entries in the retry queue. O(1).
func (s *MessageStore) PendingRetryCount() int {
	return int(s.retryCount.Load())
}

// PendingSubmitRetryCount returns the number of entries in the submit retry queue. O(1).
func (s *MessageStore) PendingSubmitRetryCount() int {
	n := 0
	for _, q := range s.SubmitQueues() {
		n += q
	}
	return n
}

// SubmitQueues returns the entries of the submit retry queue by what they wait
// for (queueReady, queueRetry, queueCoverage). O(1).
func (s *MessageStore) SubmitQueues() (q [queueCount]int) {
	for i := range q {
		q[i] = int(s.submitQueued[i].Load())
	}
	return q
}

// countSubmitQueues counts the submit retry queue when the store opens.
func (s *MessageStore) countSubmitQueues() error {
	count := func(_ string, data []byte) error {
		var p PendingSubmit
		if err := json.Unmarshal(data, &p); err != nil {
			return nil // DrainSubmitRetries skips it as well
		}
		s.countQueued(&p, 1)
		return nil
	}
	if err := s.ScanPrefix(submitRetryPrefix, count); err != nil {
		return err
	}
	return s.ScanPrefix(submitLanePrefix, count)
}

// Cleanup removes submit records older than ttl
// using a Pebble batch for efficient deletion.
func (s *MessageStore) Cleanup(ttl time.Duration) (int, error) {
	cutoff := time.Now().Add(-ttl)
	deleted := 0
	batch := s.db.NewBatch()
	defer func() { _ = batch.Close() }()

	logDeleted := 0

	// Scan key prefixes: msg:{smscMsgID}, status:{gwMsgID}, log:{ts}:{id}, logidx:{id}.
	for _, prefix := range []string{"msg:", "status:", "log:", "logidx:"} {
		iter, err := s.db.NewIter(&pebble.IterOptions{
			LowerBound: []byte(prefix),
			UpperBound: []byte(prefix + "\xff"),
		})
		if err != nil {
			return deleted, fmt.Errorf("create cleanup iterator for %s: %w", prefix, err)
		}

		for iter.First(); iter.Valid(); iter.Next() {
			val, err := iter.ValueAndErr()
			if err != nil {
				continue
			}

			// logidx: values are plain key strings, not JSON.
			// Delete them if the referenced log: entry would be expired.
			if prefix == "logidx:" {
				// The value is the log key; look up the log entry's timestamp.
				logData, logCloser, logErr := s.db.Get(val)
				if logErr != nil {
					// Referenced entry already gone — clean up the index.
					keyCopy := make([]byte, len(iter.Key()))
					copy(keyCopy, iter.Key())
					_ = batch.Delete(keyCopy, pebble.NoSync)
					deleted++
					continue
				}
				var logTS struct {
					UpdatedAt time.Time `json:"updated_at"`
				}
				_ = json.Unmarshal(logData, &logTS)
				_ = logCloser.Close()
				if !logTS.UpdatedAt.IsZero() && logTS.UpdatedAt.Before(cutoff) {
					keyCopy := make([]byte, len(iter.Key()))
					copy(keyCopy, iter.Key())
					_ = batch.Delete(keyCopy, pebble.NoSync)
					deleted++
				}
				continue
			}

			// Extract timestamp from either record type.
			var ts struct {
				SubmittedAt time.Time `json:"submitted_at"`
				UpdatedAt   time.Time `json:"updated_at"`
			}
			if err := json.Unmarshal(val, &ts); err != nil {
				continue
			}
			t := ts.SubmittedAt
			if !ts.UpdatedAt.IsZero() {
				t = ts.UpdatedAt
			}
			if t.Before(cutoff) {
				keyCopy := make([]byte, len(iter.Key()))
				copy(keyCopy, iter.Key())
				_ = batch.Delete(keyCopy, pebble.NoSync)
				deleted++
				if prefix == "log:" {
					logDeleted++
				}
			}
		}
		_ = iter.Close()
	}

	if deleted > 0 {
		if err := batch.Commit(pebble.NoSync); err != nil {
			return 0, fmt.Errorf("commit cleanup batch: %w", err)
		}
		// Decrement msgCount by non-log deletions; logCount by log deletions.
		s.msgCount.Add(int64(-(deleted - logDeleted)))
		s.logCount.Add(int64(-logDeleted))
	}
	return deleted, nil
}

// RunCleanup periodically purges expired messages and retry entries.
func (s *MessageStore) RunCleanup(ctx context.Context, interval, ttl time.Duration, logger *zap.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			deleted, err := s.Cleanup(ttl)
			if err != nil {
				logger.Warn("store cleanup error", zap.Error(err))
			} else if deleted > 0 {
				logger.Info("store cleanup", zap.Int("deleted", deleted))
			}
		case <-ctx.Done():
			return
		}
	}
}

// MessageCount returns the approximate number of stored messages. O(1) via atomic counter.
func (s *MessageStore) MessageCount() int {
	return int(s.msgCount.Load())
}

// Sync brings everything written so far to the disk. After Close there is
// nothing left to do.
func (s *MessageStore) Sync() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return nil
	}
	return s.db.LogData(nil, pebble.Sync)
}

// Close closes the Pebble database.
func (s *MessageStore) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.closed = true
	close(s.stop)
	s.syncer.Wait()
	if s.pg != nil {
		s.pg.close()
	}
	return s.db.Close()
}

// SetJSON stores a JSON-serialized value under the given key.
func (s *MessageStore) SetJSON(key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	return s.db.Set([]byte(key), data, pebble.Sync)
}

// GetJSON retrieves and deserializes a JSON value by key.
func (s *MessageStore) GetJSON(key string, v any) error {
	data, closer, err := s.db.Get([]byte(key))
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()
	return json.Unmarshal(data, v)
}

// DeleteKey removes a key from the store.
func (s *MessageStore) DeleteKey(key string) error {
	return s.db.Delete([]byte(key), pebble.Sync)
}

// ScanPrefix iterates all keys with the given prefix, calling fn for each.
func (s *MessageStore) ScanPrefix(prefix string, fn func(key string, data []byte) error) error {
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte(prefix),
		UpperBound: prefixUpperBound([]byte(prefix)),
	})
	if err != nil {
		return err
	}
	defer func() { _ = iter.Close() }()
	for iter.First(); iter.Valid(); iter.Next() {
		val, err := iter.ValueAndErr()
		if err != nil {
			return err
		}
		if err := fn(string(iter.Key()), val); err != nil {
			return err
		}
	}
	return nil
}

// prefixUpperBound returns the upper bound for prefix iteration.
func prefixUpperBound(prefix []byte) []byte {
	upper := make([]byte, len(prefix))
	copy(upper, prefix)
	for i := len(upper) - 1; i >= 0; i-- {
		upper[i]++
		if upper[i] != 0 {
			return upper
		}
	}
	return nil
}

// MessageStatus tracks a message's lifecycle for REST API query.
// Stored under key "status:{gwMsgID}".
type MessageStatus struct {
	GwMsgID   string    `json:"gw_msg_id"`
	To        string    `json:"to"`
	From      string    `json:"from"`
	Reference string    `json:"reference,omitempty"`
	Status    string    `json:"status"`               // accepted, waiting, forwarded, delivered, failed
	DLRStatus string    `json:"dlr_status,omitempty"` // DELIVRD, UNDELIV, etc.
	Reason    string    `json:"reason,omitempty"`     // why the last attempt failed
	SmscMsgID string    `json:"smsc_msg_id,omitempty"`
	KeyID     string    `json:"key_id,omitempty"` // the REST API key that sent it
	UpdatedAt time.Time `json:"updated_at"`
}

// SetMessageStatus persists a message lifecycle status record.
func (s *MessageStore) SetMessageStatus(st *MessageStatus) error {
	return s.SetJSON("status:"+st.GwMsgID, st)
}

// lockRecord locks the log entry and the REST status of a message.
func (s *MessageStore) lockRecord(gwMsgID string) *sync.Mutex {
	mu := &s.recordMu[shardIndex(gwMsgID)]
	mu.Lock()
	return mu
}

// statusRank orders the statuses of a message. A status never goes back: a
// message that was delivered (and charged for) stays delivered, whatever comes
// later, e.g. a second receipt or the submit's own late result.
func statusRank(status string) int {
	switch status {
	case "forwarded":
		return 1
	case "failed":
		return 2
	case "delivered", "rejected":
		return 3
	}
	return 0 // accepted, waiting
}

// UpdateMessageStatus changes the lifecycle fields of a status record and
// keeps the rest (from, reference). A missing record is created. An update
// that would take the status back (statusRank) is left out.
func (s *MessageStore) UpdateMessageStatus(gwMsgID string, update func(*MessageStatus)) error {
	defer s.lockRecord(gwMsgID).Unlock()
	st, err := s.GetMessageStatus(gwMsgID)
	if err != nil {
		return err
	}
	if st == nil {
		st = &MessageStatus{GwMsgID: gwMsgID}
	}
	prev := statusRank(st.Status)
	update(st)
	if statusRank(st.Status) < prev {
		return nil
	}
	st.UpdatedAt = time.Now()
	return s.SetMessageStatus(st)
}

// GetMessageStatus retrieves a message lifecycle status record.
func (s *MessageStore) GetMessageStatus(gwMsgID string) (*MessageStatus, error) {
	var st MessageStatus
	if err := s.GetJSON("status:"+gwMsgID, &st); err != nil {
		if err == pebble.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &st, nil
}

// MessageLogEntry represents a logged message for search and tracking.
type MessageLogEntry struct {
	GwMsgID    string `json:"gw_msg_id"`
	SmscMsgID  string `json:"smsc_msg_id,omitempty"`
	ConnID     string `json:"conn_id"`
	SourceAddr string `json:"source_addr"`
	DestAddr   string `json:"dest_addr"`
	Status     string `json:"status"` // accepted, forwarded, delivered, failed, rejected
	DLRStatus  string `json:"dlr_status,omitempty"`
	Reason     string `json:"reason,omitempty"` // why the last attempt failed, or why it was refused
	Route      string `json:"route,omitempty"`  // MT route prefix, once forwarded
	Pool       string `json:"pool,omitempty"`   // next-hop pool, once forwarded
	// Callback is the state of the receipt's HTTP callback: waiting,
	// delivered or failed; "" without one. CallbackReason is why its last
	// attempt failed.
	Callback       string    `json:"callback,omitempty"`
	CallbackReason string    `json:"callback_reason,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// MessageFilter specifies criteria for querying message logs.
type MessageFilter struct {
	ConnID string
	Status string
	From   string // source address substring match
	To     string // dest address substring match
	After  time.Time
	Before time.Time
	Limit  int
}

// LogMessage persists a message log entry. Sets CreatedAt if zero, UpdatedAt to now.
// Also stores a secondary index logidx:{gwMsgID} for efficient ID lookups.
func (s *MessageStore) LogMessage(entry *MessageLogEntry) error {
	if s.pg != nil {
		if entry.Status != "accepted" { // that one comes with the message
			s.pg.rejected(entry)
		}
		return nil
	}
	now := time.Now()
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	entry.UpdatedAt = now

	key := "log:" + entry.CreatedAt.Format(time.RFC3339Nano) + ":" + entry.GwMsgID
	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("marshal log entry: %w", err)
	}
	if err := s.db.Set([]byte(key), data, pebble.NoSync); err != nil {
		return err
	}
	// Secondary index for ID lookup.
	if err := s.db.Set([]byte("logidx:"+entry.GwMsgID), []byte(key), pebble.NoSync); err != nil {
		return err
	}
	s.logCount.Add(1)
	if h := s.logHook.Load(); h != nil {
		(*h)("", entry)
	}
	return nil
}

// SetLogHook sets the function that sees every message log write.
func (s *MessageStore) SetLogHook(h func(prev string, e *MessageLogEntry)) { s.logHook.Store(&h) }

// UpdateMessageLog looks up a log entry by gwMsgID via the secondary index,
// applies the updater function, and saves the entry back. An update that would
// take the status back (statusRank) is left out.
func (s *MessageStore) UpdateMessageLog(gwMsgID string, updater func(*MessageLogEntry)) error {
	if s.pg != nil {
		var e MessageLogEntry
		if updater(&e); e.Status == "delivered" || e.Status == "failed" {
			s.pg.log(gwMsgID, &e)
		}
		return nil
	}
	defer s.unsynced.Store(true)
	defer s.lockRecord(gwMsgID).Unlock()
	// Lookup the log key via secondary index.
	idxKey := []byte("logidx:" + gwMsgID)
	logKeyBytes, closer, err := s.db.Get(idxKey)
	if err != nil {
		if err == pebble.ErrNotFound {
			return nil // no log entry to update
		}
		return fmt.Errorf("get log index: %w", err)
	}
	logKey := make([]byte, len(logKeyBytes))
	copy(logKey, logKeyBytes)
	_ = closer.Close()

	// Load the entry.
	data, closer2, err := s.db.Get(logKey)
	if err != nil {
		if err == pebble.ErrNotFound {
			return nil
		}
		return fmt.Errorf("get log entry: %w", err)
	}
	dataCopy := make([]byte, len(data))
	copy(dataCopy, data)
	_ = closer2.Close()

	var entry MessageLogEntry
	if err := json.Unmarshal(dataCopy, &entry); err != nil {
		return fmt.Errorf("unmarshal log entry: %w", err)
	}

	prev := entry.Status
	updater(&entry)
	if statusRank(entry.Status) < statusRank(prev) {
		return nil
	}
	entry.UpdatedAt = time.Now()

	newData, err := json.Marshal(&entry)
	if err != nil {
		return fmt.Errorf("marshal updated log entry: %w", err)
	}
	if err := s.db.Set(logKey, newData, pebble.NoSync); err != nil {
		return err
	}
	if h := s.logHook.Load(); h != nil {
		(*h)(prev, &entry)
	}
	return nil
}

// QueryMessages queries message log entries matching the given filter.
// Results are returned in reverse chronological order (newest first).
func (s *MessageStore) QueryMessages(filter MessageFilter) ([]*MessageLogEntry, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	lower := []byte("log:")
	upper := []byte("log:\xff")

	if !filter.After.IsZero() {
		lower = []byte("log:" + filter.After.Format(time.RFC3339Nano))
	}
	if !filter.Before.IsZero() {
		upper = []byte("log:" + filter.Before.Format(time.RFC3339Nano) + "\xff")
	}

	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: lower,
		UpperBound: upper,
	})
	if err != nil {
		return nil, fmt.Errorf("create log iterator: %w", err)
	}
	defer func() { _ = iter.Close() }()

	var results []*MessageLogEntry

	// Iterate in reverse (newest first).
	for iter.Last(); iter.Valid(); iter.Prev() {
		if len(results) >= limit {
			break
		}

		val, err := iter.ValueAndErr()
		if err != nil {
			continue
		}
		var entry MessageLogEntry
		if err := json.Unmarshal(val, &entry); err != nil {
			continue
		}

		// Apply in-memory filters.
		if filter.ConnID != "" && entry.ConnID != filter.ConnID {
			continue
		}
		if filter.Status != "" && entry.Status != filter.Status {
			continue
		}
		if filter.From != "" && !strings.Contains(entry.SourceAddr, filter.From) {
			continue
		}
		if filter.To != "" && !strings.Contains(entry.DestAddr, filter.To) {
			continue
		}

		results = append(results, &entry)
	}

	return results, nil
}

// MessageLogCount returns the approximate number of message log entries. O(1).
func (s *MessageStore) MessageLogCount() int {
	return int(s.logCount.Load())
}

// Ensure MessageStore implements io.Closer.
var _ io.Closer = (*MessageStore)(nil)
