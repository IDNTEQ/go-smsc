package gateway

import (
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble"

	"github.com/idnteq/go-smsc/smpp"
)

// queueReceipts counts the receipts and MO waiting for their client, next to
// the submit queues (queueReady, queueRetry, queueCoverage).
const queueReceipts = queueCount

// pausedPrefix keys the paused accounts: "queue-paused:{account}".
const pausedPrefix = "queue-paused:"

// accountQueues counts the stored queues per client account and keeps the
// accounts whose queue is paused.
type accountQueues struct {
	mu     sync.Mutex
	counts map[string]*[queueCount + 1]int
	mo     map[string]int // how many of the receipts and MO are MO
	pause  map[string]bool
}

func (a *accountQueues) init() {
	a.counts = map[string]*[queueCount + 1]int{}
	a.mo = map[string]int{}
	a.pause = map[string]bool{}
}

func (a *accountQueues) add(account string, queue, delta int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.counts[account]
	if c == nil {
		c = &[queueCount + 1]int{}
		a.counts[account] = c
	}
	c[queue] += delta
	if c[queue] < 0 {
		c[queue] = 0
	}
	if *c == [queueCount + 1]int{} {
		delete(a.counts, account)
	}
}

// addDeliver counts a stored receipt or MO in or out.
func (a *accountQueues) addDeliver(d *PendingDeliver, delta int) {
	a.add(d.TargetConnID, queueReceipts, delta)
	if smpp.IsDLR(d.ESMClass) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mo[d.TargetConnID] += delta; a.mo[d.TargetConnID] <= 0 {
		delete(a.mo, d.TargetConnID)
	}
}

func (a *accountQueues) paused(account string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pause[account]
}

// AccountQueue is what is stored for one client account.
type AccountQueue struct {
	Account  string `json:"account"`
	Ready    int    `json:"ready"`    // waiting to be sent
	Retry    int    `json:"retry"`    // waiting for the next attempt
	Coverage int    `json:"coverage"` // waiting for the handset to come back
	Receipts int    `json:"receipts"` // receipts and MO waiting for the client
	Paused   bool   `json:"paused"`
}

// AccountQueues returns the stored queues per account, sorted by account,
// including paused accounts with nothing stored.
func (s *MessageStore) AccountQueues() []AccountQueue {
	a := &s.accounts
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]AccountQueue, 0, len(a.counts)+len(a.pause))
	for acct, c := range a.counts {
		out = append(out, AccountQueue{Account: acct, Ready: c[queueReady], Retry: c[queueRetry],
			Coverage: c[queueCoverage], Receipts: c[queueReceipts], Paused: a.pause[acct]})
	}
	for acct := range a.pause {
		if a.counts[acct] == nil {
			out = append(out, AccountQueue{Account: acct, Paused: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Account < out[j].Account })
	return out
}

// receiptQueues returns how many receipts and MO are stored per account, and how
// many of them are MO.
func (s *MessageStore) receiptQueues() (all, mo map[string]int) {
	s.accounts.mu.Lock()
	defer s.accounts.mu.Unlock()
	out := map[string]int{}
	for acct, c := range s.accounts.counts {
		if n := c[queueReceipts]; n > 0 {
			out[acct] = n
		}
	}
	return out, maps.Clone(s.accounts.mo)
}

// Paused reports whether the queue of the account is paused.
func (s *MessageStore) Paused(account string) bool { return s.accounts.paused(account) }

// SetPaused pauses or resumes the queue of an account. It is stored, so it
// lasts across a restart.
func (s *MessageStore) SetPaused(account string, paused bool) error {
	if account == "" || strings.ContainsAny(account, "\x00") {
		return fmt.Errorf("account required")
	}
	key := []byte(pausedPrefix + account)
	var err error
	if paused {
		err = s.db.Set(key, []byte("1"), pebble.Sync)
	} else {
		err = s.db.Delete(key, pebble.Sync)
	}
	if err != nil {
		return err
	}
	s.accounts.mu.Lock()
	if paused {
		s.accounts.pause[account] = true
	} else {
		delete(s.accounts.pause, account)
	}
	s.accounts.mu.Unlock()
	return nil
}

func (s *MessageStore) loadPaused() error {
	return s.ScanPrefix(pausedPrefix, func(key string, _ []byte) error {
		s.accounts.pause[strings.TrimPrefix(key, pausedPrefix)] = true
		return nil
	})
}

// countReceiptQueue counts the receipt queue when the store opens.
func (s *MessageStore) countReceiptQueue() error {
	return s.ScanPrefix("retry:", func(_ string, data []byte) error {
		var p PendingDeliver
		if err := json.Unmarshal(data, &p); err != nil {
			return nil
		}
		s.retryCount.Add(1)
		s.accounts.addDeliver(&p, 1)
		return nil
	})
}

// PurgeSubmitRetries takes every stored message of the account out of the
// submit queue, due or not. Each is recorded as active with final as its
// outcome in the same write, so a crash before the receipts are sent still
// ends them (RecoverDeliveries).
func (s *MessageStore) PurgeSubmitRetries(account string, final finalReceipt) ([]*PendingSubmit, error) {
	s.submitRetryMu.Lock()
	defer s.submitRetryMu.Unlock()
	batch := s.db.NewBatch()
	defer func() { _ = batch.Close() }()
	var out []*PendingSubmit
	for _, prefix := range []string{submitRetryPrefix, submitLanePrefix} {
		err := s.ScanPrefix(prefix, func(key string, val []byte) error {
			var p PendingSubmit
			if json.Unmarshal(val, &p) != nil || p.ConnID != account {
				return nil
			}
			_ = batch.Delete([]byte(key), nil)
			if _, wait := p.retryKeys(); wait != nil {
				_ = batch.Delete(wait, nil)
			}
			f := final
			p.Final = &f
			data, err := json.Marshal(&p)
			if err != nil {
				return err
			}
			_ = batch.Set(p.activeKey(), data, nil)
			p.Final = nil
			out = append(out, &p)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return nil, err
	}
	for _, p := range out {
		s.countQueued(p, -1)
	}
	return out, nil
}

// PurgeQueue removes the account's stored messages from the submit queue and
// ends each like a message that is given up: the client gets a failure
// receipt (stat DELETED) if it asked for one. It returns how many were removed.
func (r *Router) PurgeQueue(account string) (int, error) {
	if r.store == nil {
		return 0, nil
	}
	f := finalReceipt{Stat: "DELETED", Err: "000", Reason: "deleted by an operator"}
	list, err := r.store.PurgeSubmitRetries(account, f)
	if err != nil || len(list) == 0 {
		return 0, err
	}
	if !r.beginDelivery() {
		return len(list), nil // recorded as active with their outcome: ended at the next start
	}
	go func() {
		defer r.deliveries.Done()
		for _, p := range list {
			r.sendFinalReceipt(p, f)
		}
	}()
	return len(list), nil
}
