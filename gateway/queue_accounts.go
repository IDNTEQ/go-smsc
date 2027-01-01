package gateway

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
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
	since  map[string]*[queueCount + 1]int // what add did while the database counts, nil if it does not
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
	if a.since != nil {
		if a.since[account] == nil {
			a.since[account] = &[queueCount + 1]int{}
		}
		a.since[account][queue] += delta
	}
	c[queue] += delta
	if c[queue] < 0 {
		c[queue] = 0
	}
	if *c == [queueCount + 1]int{} {
		delete(a.counts, account)
	}
}

// startCount, replace and stopCount go around a count in the database, which
// does not see what changes meanwhile. What changes in the moment before the
// database takes its snapshot can be wrong by as much until the next count.
func (a *accountQueues) startCount() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.since = map[string]*[queueCount + 1]int{}
}

func (a *accountQueues) stopCount() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.since = nil
}

func (a *accountQueues) replace(counts map[string]*[queueCount + 1]int, mo map[string]int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for account, d := range a.since {
		c := counts[account]
		if c == nil {
			c = &[queueCount + 1]int{}
			counts[account] = c
		}
		for i := range c {
			c[i] = max(0, c[i]+d[i])
		}
		if *c == [queueCount + 1]int{} {
			delete(counts, account)
		}
	}
	a.counts, a.mo = counts, mo
}

// names returns the accounts with something stored, and the paused ones.
func (a *accountQueues) names() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.AppendSeq(slices.Collect(maps.Keys(a.counts)), maps.Keys(a.pause))
}

// addDelivers counts stored receipts or MO in or out.
func (a *accountQueues) addDelivers(account string, mo bool, delta int) {
	a.add(account, queueReceipts, delta)
	if !mo {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mo[account] += delta; a.mo[account] <= 0 {
		delete(a.mo, account)
	}
}

// pausedList returns the paused accounts, never nil: SQL has no use for that.
func (a *accountQueues) pausedList() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.AppendSeq([]string{}, maps.Keys(a.pause))
}

// ready is how many stored messages of the account wait for their first attempt.
func (a *accountQueues) ready(account string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.counts[account]; c != nil {
		return c[queueReady]
	}
	return 0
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

// receiptQueues returns the accounts for which receipts or MO are stored, and
// those with MO.
func (s *MessageStore) receiptQueues() (all, mo map[string]bool) {
	all, mo = map[string]bool{}, map[string]bool{}
	s.accounts.mu.Lock()
	for acct, c := range s.accounts.counts {
		if c[queueReceipts] > 0 {
			all[acct] = true
		}
	}
	for acct := range s.accounts.mo {
		mo[acct] = true
	}
	s.accounts.mu.Unlock()
	v := s.seen()
	for _, acct := range v.clients {
		all[acct] = true
	}
	for _, acct := range v.movers {
		mo[acct] = true
	}
	return all, mo
}

// loadPaused reads which accounts are paused.
func (s *MessageStore) loadPaused() error {
	pause := map[string]bool{}
	err := s.ScanPrefix(pausedPrefix, func(key string, _ []byte) error {
		pause[strings.TrimPrefix(key, pausedPrefix)] = true
		return nil
	})
	if err != nil {
		return err
	}
	s.accounts.mu.Lock()
	defer s.accounts.mu.Unlock()
	s.accounts.pause = pause
	return nil
}

// Paused reports whether the queue of the account is paused.
func (s *MessageStore) Paused(account string) bool { return s.accounts.paused(account) }

// SetPaused pauses or resumes the queue of an account. It is stored, so it
// lasts across a restart.
func (s *MessageStore) SetPaused(account string, paused bool) error {
	if account == "" || strings.ContainsAny(account, "\x00") {
		return fmt.Errorf("account required")
	}
	var err error
	if paused {
		err = s.SetJSON(pausedPrefix+account, 1)
	} else {
		err = s.DeleteKey(pausedPrefix + account)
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

// PurgeSubmitRetries takes every waiting message of the account out of the
// queue, due or not, and stores final as its result, so that a crash before the
// receipts are sent still ends them (RecoverDeliveries).
func (s *MessageStore) PurgeSubmitRetries(account string, final finalReceipt) ([]*PendingSubmit, error) {
	data, err := json.Marshal(&final)
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.query()
	defer cancel()
	if err := s.w.flush(ctx); err != nil { // those on their way into the queue
		return nil, err
	}
	out, err := s.takeWaiting(data, "account = $1 ORDER BY id", pgText(account))
	for _, p := range out {
		p.Final = nil
	}
	slices.SortFunc(out, func(a, b *PendingSubmit) int { return strings.Compare(a.GwMsgID, b.GwMsgID) })
	return out, err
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
