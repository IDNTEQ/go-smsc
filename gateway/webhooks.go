package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	"go.uber.org/zap"
)

// HTTP callbacks wait in the store, in a queue per target: the scheme, host and
// port of the URL. Nobody waits for a target: the receipt or MO is stored, the
// SMSC gets its answer, and the queue sends it from there. A target that hangs
// or is slow delays its own queue only.
//
// A target has up to webhookMax requests at the same time. The number grows with
// each callback it takes and halves with each time it fails. At one, there is a
// pause after each failure, and one callback at a time tries it again.

const (
	webhookPrefix = "webhook:"
	webhookFirst  = 10   // requests at the same time to a target at first
	webhookMax    = 50   // and at most
	webhookTotal  = 1000 // to all targets
	webhookRead   = 64   // callbacks of a target in memory that wait
	// webhookTimeout is how long a target has to answer.
	webhookTimeout = 10 * time.Second
	// webhookPause is the wait between two tries of a target that fails.
	webhookPause = 5 * time.Second
	// webhookExpire is how many of its callbacks that are too old a failing
	// target loses at each try.
	webhookExpire = 1000
)

// webhookDelays are the waits between the attempts of one callback. A receipt
// has one attempt more than there are waits; for an MO the last one repeats.
var webhookDelays = []time.Duration{5 * time.Second, 30 * time.Second, 3 * time.Minute}

// The states of a receipt callback in the message log.
const (
	callbackWaiting   = "waiting"
	callbackDelivered = "delivered"
	callbackFailed    = "failed"
)

// queuedCallback is stored under "webhook:{target}:{due}:{n}" until its target
// took it or it is given up.
type queuedCallback struct {
	URL      string          `json:"url"`
	GwMsgID  string          `json:"gw_msg_id,omitempty"` // of a receipt; an MO has none
	Payload  json.RawMessage `json:"payload"`
	Queued   time.Time       `json:"queued"`
	Attempts int             `json:"attempts,omitempty"`

	key string
}

type webhooks struct {
	client  *http.Client
	store   *MessageStore
	metrics *Metrics
	logger  *zap.Logger
	maxAge  time.Duration
	pause   time.Duration
	total   int
	seq     func() uint64

	ctx    context.Context // of the requests
	cancel context.CancelFunc
	end    func()

	mu      sync.Mutex
	targets map[string]*webhookTarget
	flying  int              // requests now
	blocked []*webhookTarget // wait for one of total
	first   map[string]chan error
	stopped bool
	sending sync.WaitGroup
}

// webhookTarget is a target with something in its queue. webhooks.mu guards it.
type webhookTarget struct {
	name    string
	queued  int             // in the store, with those in flight
	flying  map[string]bool // keys of those in flight
	next    []*queuedCallback
	limit   int       // requests at the same time
	paused  time.Time // until then
	blocked bool
	timer   *time.Timer
	wake    time.Time // when timer fires
}

func newWebhooks(client *http.Client, store *MessageStore, metrics *Metrics, logger *zap.Logger, maxAge time.Duration, seq func() uint64) *webhooks {
	if maxAge <= 0 {
		maxAge = time.Hour
	}
	w := &webhooks{client: client, store: store, metrics: metrics, logger: logger, maxAge: maxAge, pause: webhookPause, total: webhookTotal, seq: seq,
		targets: map[string]*webhookTarget{}, first: map[string]chan error{}}
	w.ctx, w.cancel = context.WithCancel(context.Background())
	w.end = sync.OnceFunc(w.stop)
	if store == nil {
		return w
	}
	if err := w.takeOver(); err != nil {
		logger.Error("cannot take over the callbacks of an earlier version", zap.Error(err))
	}
	err := store.ScanPrefix(webhookPrefix, func(key string, _ []byte) error {
		if esc, _, ok := strings.Cut(key[len(webhookPrefix):], ":"); ok {
			if name, err := url.QueryUnescape(esc); err == nil {
				w.target(name).queued++
				metrics.CallbacksWaiting.Inc()
			}
		}
		return nil
	})
	if err != nil {
		logger.Error("cannot read the callbacks that wait", zap.Error(err))
	}
	return w
}

// resume sends what waited in the store when the gateway started.
func (w *webhooks) resume() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, t := range w.targets {
		w.pump(t)
	}
}

// stop sends nothing more. Requests on their way have receiptGrace to end; one
// that is cut off goes out again after the restart.
func (w *webhooks) stop() {
	w.mu.Lock()
	w.stopped = true
	for _, t := range w.targets {
		if t.timer != nil {
			t.timer.Stop()
		}
	}
	w.mu.Unlock()
	cut := time.AfterFunc(receiptGrace, w.cancel)
	w.sending.Wait()
	cut.Stop()
	w.cancel()
}

// targetOf names the target of a callback URL.
func targetOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func queuePrefix(target string) string { return webhookPrefix + url.QueryEscape(target) + ":" }

func (w *webhooks) newKey(target string, due time.Time) string {
	return fmt.Sprintf("%s%020d:%020d", queuePrefix(target), due.UnixNano(), w.seq())
}

// target returns the state of a target. Hold mu.
func (w *webhooks) target(name string) *webhookTarget {
	t := w.targets[name]
	if t == nil {
		t = &webhookTarget{name: name, flying: map[string]bool{}, limit: webhookFirst}
		w.targets[name] = t
	}
	return t
}

// add queues a callback, due now. It is in the store when add returns nil. done
// lists keys that go in the same write. With first, the result of the first
// attempt comes there.
func (w *webhooks) add(c *queuedCallback, first chan error, done ...string) error {
	name, now := targetOf(c.URL), time.Now()
	key := w.newKey(name, now)
	c.Queued, c.key = now, key
	w.mu.Lock()
	t := w.target(name)
	t.queued++
	if first != nil {
		w.first[key] = first
	}
	w.mu.Unlock()
	w.logState(c, callbackWaiting, nil) // before it can be sent
	err := w.store.replace(done, key, c)

	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		t.queued--
		delete(w.first, key)
		w.forget(t)
		return err
	}
	w.metrics.CallbacksWaiting.Inc()
	w.pump(t)
	return nil
}

// notWaiting: nobody waits for the first attempt any more.
func (w *webhooks) notWaiting(c *queuedCallback) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.first, c.key)
}

// forget drops the state of a target with nothing queued. Hold mu.
func (w *webhooks) forget(t *webhookTarget) {
	if t.queued <= 0 && len(t.flying) == 0 && w.targets[t.name] == t {
		if t.timer != nil {
			t.timer.Stop()
			t.timer = nil
		}
		delete(w.targets, t.name)
	}
}

// pump sends what is due while the target has room. Hold mu.
func (w *webhooks) pump(t *webhookTarget) {
	for !w.stopped && len(t.flying) < t.limit {
		if time.Now().Before(t.paused) {
			w.wakeAt(t, t.paused)
			return
		}
		if w.flying >= w.total {
			if !t.blocked {
				t.blocked = true
				w.blocked = append(w.blocked, t)
			}
			return
		}
		if len(t.next) == 0 {
			due, err := w.read(t)
			if err != nil {
				w.logger.Error("cannot read the callbacks that wait", zap.String("target", t.name), zap.Error(err))
				due = time.Now().Add(w.pause)
			}
			if len(t.next) == 0 {
				if !due.IsZero() {
					w.wakeAt(t, due)
				}
				return
			}
		}
		c := t.next[0]
		t.next = t.next[1:]
		t.flying[c.key] = true
		w.flying++
		w.sending.Add(1)
		go w.send(t, c)
	}
}

// wakeAt pumps the target then. Hold mu.
func (w *webhooks) wakeAt(t *webhookTarget, at time.Time) {
	if t.timer != nil {
		if !t.wake.After(at) {
			return
		}
		t.timer.Stop()
	}
	t.wake = at
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(at), func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if t.timer == timer {
			t.timer = nil
			w.pump(t)
		}
	})
	t.timer = timer
}

var errRead = errors.New("read enough")

// read takes the next callbacks that are due from the store. If there are none
// it returns when the first one is, zero if the queue is empty. Hold mu.
func (w *webhooks) read(t *webhookTarget) (due time.Time, err error) {
	prefix, now := queuePrefix(t.name), time.Now().UnixNano()
	err = w.store.ScanPrefix(prefix, func(key string, data []byte) error {
		if t.flying[key] {
			return nil
		}
		digits, _, _ := strings.Cut(key[len(prefix):], ":")
		at, err := strconv.ParseInt(digits, 10, 64)
		if err != nil {
			return nil
		}
		if at > now {
			due = time.Unix(0, at)
			return errRead
		}
		c := &queuedCallback{key: key}
		if err := json.Unmarshal(data, c); err != nil {
			w.logger.Error("a stored callback does not decode", zap.String("key", key), zap.Error(err))
			return nil
		}
		if t.next = append(t.next, c); len(t.next) == webhookRead {
			return errRead
		}
		return nil
	})
	if errors.Is(err, errRead) {
		err = nil
	}
	return due, err
}

// send makes one attempt and records its result.
func (w *webhooks) send(t *webhookTarget, c *queuedCallback) {
	defer w.sending.Done()
	err := postCallback(w.ctx, w.client, c.URL, c.Payload)
	gone := false
	switch {
	case err == nil:
		w.metrics.CallbackTotal.WithLabelValues("success").Inc()
		w.logState(c, callbackDelivered, nil)
		gone = w.remove(c)
	case w.ctx.Err() != nil: // the stop cut it off: no attempt
	default:
		c.Attempts++
		if (c.GwMsgID != "" && c.Attempts > len(webhookDelays)) || time.Since(c.Queued) > w.maxAge {
			w.logger.Error("callback given up", zap.String("target", t.name), zap.String("gw_msg_id", c.GwMsgID),
				zap.Int("attempts", c.Attempts), zap.Error(err))
			w.giveUp(c, err)
			gone = w.remove(c)
			break
		}
		w.logger.Warn("callback failed, it is sent again", zap.String("target", t.name), zap.String("gw_msg_id", c.GwMsgID),
			zap.Int("attempts", c.Attempts), zap.Error(err))
		w.metrics.CallbackTotal.WithLabelValues("retry").Inc()
		w.logState(c, callbackWaiting, err)
		due := time.Now().Add(webhookDelays[min(c.Attempts, len(webhookDelays))-1])
		if err := w.store.replace([]string{c.key}, w.newKey(t.name, due), c); err != nil {
			w.logger.Error("cannot store a callback for its next attempt", zap.String("gw_msg_id", c.GwMsgID), zap.Error(err))
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if ch := w.first[c.key]; ch != nil {
		delete(w.first, c.key)
		ch <- err
	}
	delete(t.flying, c.key)
	w.flying--
	if gone {
		t.queued--
	}
	switch {
	case w.stopped:
	case err == nil:
		t.limit = min(t.limit+1, webhookMax)
	case targetFails(err):
		if t.limit /= 2; t.limit < 1 {
			t.limit = 1
			t.paused = time.Now().Add(w.pause)
			w.expire(t, err)
		}
	}
	// Those that wait for a free request come first, in turn; then this one.
	for len(w.blocked) > 0 && w.flying < w.total && !w.stopped {
		b := w.blocked[0]
		w.blocked, b.blocked = w.blocked[1:], false
		if w.targets[b.name] == b {
			w.pump(b)
		}
	}
	w.pump(t)
	w.forget(t)
}

// expire gives up what is too old for a target that fails, without an attempt
// for each: its queue would only grow. Hold mu; expire lets go of it meanwhile.
func (w *webhooks) expire(t *webhookTarget, reason error) {
	var old []*queuedCallback
	seen := 0
	err := w.store.ScanPrefix(queuePrefix(t.name), func(key string, data []byte) error {
		if seen++; seen > webhookExpire {
			return errRead
		}
		c := &queuedCallback{key: key}
		if !t.flying[key] && json.Unmarshal(data, c) == nil && time.Since(c.Queued) > w.maxAge {
			old = append(old, c)
			t.flying[key] = true // nobody else takes it
		}
		return nil
	})
	if err != nil && !errors.Is(err, errRead) {
		w.logger.Error("cannot read the callbacks that wait", zap.String("target", t.name), zap.Error(err))
	}
	if len(old) == 0 {
		return
	}
	t.next = nil // may hold some of them
	w.mu.Unlock()
	removed := 0
	for _, c := range old {
		w.giveUp(c, fmt.Errorf("too old, and the target fails: %w", reason))
		if w.remove(c) {
			removed++
		}
	}
	w.mu.Lock()
	t.queued -= removed
	for _, c := range old {
		delete(t.flying, c.key)
	}
	w.logger.Error("callbacks given up: the target has failed for too long", zap.String("target", t.name),
		zap.Int("callbacks", len(old)), zap.Duration("max_age", w.maxAge), zap.Error(reason))
}

func (w *webhooks) giveUp(c *queuedCallback, err error) {
	w.metrics.CallbackTotal.WithLabelValues("failed").Inc()
	w.logState(c, callbackFailed, err)
}

func (w *webhooks) remove(c *queuedCallback) bool {
	if err := w.store.replace([]string{c.key}, "", nil); err != nil {
		w.logger.Error("cannot remove a callback from the store", zap.String("gw_msg_id", c.GwMsgID), zap.Error(err))
		return false
	}
	w.metrics.CallbacksWaiting.Dec()
	return true
}

// logState writes the state of a receipt's callback to the message log.
func (w *webhooks) logState(c *queuedCallback, state string, err error) {
	if c.GwMsgID == "" {
		return
	}
	reason := ""
	if err != nil {
		reason = fmt.Sprintf("%v (attempts: %d)", err, c.Attempts)
	}
	if err := w.store.UpdateMessageLog(c.GwMsgID, func(e *MessageLogEntry) {
		e.Callback, e.CallbackReason = state, reason
	}); err != nil {
		w.logger.Error("cannot write the message log", zap.String("gw_msg_id", c.GwMsgID), zap.Error(err))
	}
}

// callbackStatus is an HTTP answer that is not 2xx.
type callbackStatus int

func (s callbackStatus) Error() string { return fmt.Sprintf("callback returned status %d", int(s)) }

// targetFails reports whether an error is about the target, not about this one
// callback: no answer, 5xx, 408 or 429.
func targetFails(err error) bool {
	var s callbackStatus
	return !errors.As(err, &s) || s >= 500 || s == http.StatusRequestTimeout || s == http.StatusTooManyRequests
}

// postCallback POSTs a JSON document. Its errors do not contain the URL, which
// can have a secret in it.
func postCallback(ctx context.Context, client *http.Client, target string, body []byte) error {
	var ue *url.Error
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if errors.As(err, &ue) {
		return ue.Err
	} else if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if errors.As(err, &ue) {
		return ue.Err
	} else if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.CopyN(io.Discard, resp.Body, 4096) // the connection can be used again
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return callbackStatus(resp.StatusCode)
	}
	return nil
}

// replace writes an entry (none if key is "") and deletes others in one step.
func (s *MessageStore) replace(old []string, key string, v any) error {
	batch := s.db.NewBatch()
	defer func() { _ = batch.Close() }()
	for _, k := range old {
		_ = batch.Delete([]byte(k), nil)
	}
	if key != "" {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_ = batch.Set([]byte(key), data, nil)
	}
	defer s.unsynced.Store(true)
	return batch.Commit(pebble.NoSync)
}

// takeOver moves what earlier versions were sending again into the queue: MO
// ("mo-callback:") and, up to 0.5, receipts ("callback-retry:").
func (w *webhooks) takeOver() error {
	if err := w.store.ScanPrefix("mo-callback:", func(key string, data []byte) error {
		var mo struct {
			URL     string          `json:"url"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(data, &mo); err != nil {
			return nil
		}
		c := &queuedCallback{URL: mo.URL, Payload: mo.Payload, Queued: time.Now()}
		return w.store.replace([]string{key}, w.newKey(targetOf(c.URL), c.Queued), c)
	}); err != nil {
		return err
	}
	return w.store.ScanPrefix("callback-retry:", func(key string, data []byte) error {
		var cb struct {
			CallbackRecord
			Payload json.RawMessage `json:"payload"` // not up to 0.5
		}
		if err := json.Unmarshal(data, &cb); err != nil {
			return nil
		}
		move := func(c *queuedCallback) error {
			c.Queued = time.Now()
			return w.store.replace([]string{key, "callback:" + cb.GwMsgID}, w.newKey(targetOf(c.URL), c.Queued), c)
		}
		if len(cb.Payload) > 0 {
			return move(&queuedCallback{URL: cb.CallbackURL, GwMsgID: cb.GwMsgID, Payload: cb.Payload})
		}
		st, err := w.store.GetMessageStatus(cb.GwMsgID)
		if err != nil {
			return err
		}
		if st == nil || st.DLRStatus == "" {
			w.logger.Error("callback given up: the result of the message is unknown", zap.String("gw_msg_id", cb.GwMsgID))
			return w.store.replace([]string{key, "callback:" + cb.GwMsgID}, "", nil)
		}
		c, err := receiptCallback(&cb.CallbackRecord, st.DLRStatus, st.To, st.From, st.UpdatedAt)
		if err != nil {
			return err
		}
		return move(c)
	})
}
