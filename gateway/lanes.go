package gateway

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// A lane is the queue and the workers of one next hop. A message waits for
// room at its next hop in that hop's lane, so a next hop that is slow or does
// not answer holds up its own messages only. The forward workers choose the
// next hop of a message and put it into the lane; when the lane's queue is
// full the message waits in the store, under the lane's name, and follows as
// soon as there is room.

// builtInSlots are the messages in progress at a next hop that does not say
// how many it takes (the device gateway).
const builtInSlots = 256

// maxLaneWorkers bounds the goroutines of a lane. Each message in progress
// keeps one busy until its response comes.
const maxLaneWorkers = 20000

// spareWorkers are the workers of an SMPP pool besides one per place in its
// window. A worker deals with the result after the answer, while its
// place is free again: a spare one uses it meanwhile. Those that
// wait for a place have not sent anything.
const spareWorkers = 64

type lane struct {
	name  string
	sub   Submitter
	pol   *DeliveryPolicy
	slots int
	ch    chan forwardTask
	// unstored has an entry per answer that is not in the database yet.
	unstored chan struct{}

	mu   sync.RWMutex // put against close
	quit chan struct{}
	gone bool

	// Messages that found the next hop at its limit (limitWindow, limitRate).
	heldWindow, heldRate atomic.Uint64
}

// What holds messages back at a next hop.
const (
	limitWindow = "window" // the SMPP window, or GW_5G_WINDOW
	limitRate   = "rate"   // max_tps of the pool
)

// put queues a task; false when the lane is full or closed.
func (l *lane) put(t forwardTask) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.gone {
		return false
	}
	select {
	case l.ch <- t:
		return true
	default:
		return false
	}
}

func (l *lane) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.gone {
		l.gone = true
		close(l.quit)
	}
}

// limit is the limit the next hop is at now, "" for none.
func (l *lane) limit() string {
	switch s := l.sub.(type) {
	case interface{ Stats() smpp.PoolStats }:
		st := s.Stats()
		switch {
		case st.WaitingRate > 0:
			return limitRate
		case st.WaitingWindow > 0 || st.Bound > 0 && st.InFlight >= st.Window*st.Bound/st.Connections:
			return limitWindow
		}
	case windowed:
		if used, size := s.Window(); size > 0 && used >= size {
			return limitWindow
		}
	}
	return ""
}

// noteLimit counts a message that comes while the next hop is at a limit.
func (l *lane) noteLimit() {
	switch l.limit() {
	case limitWindow:
		l.heldWindow.Add(1)
	case limitRate:
		l.heldRate.Add(1)
	}
}

// heldBack returns the messages that wait for room at a next hop and, when
// there are any, the limit that makes them wait ("" when none is reached: the
// gateway itself or the database is busy).
func (r *Router) heldBack(pool string) (waiting int, limit string) {
	waiting, limit = r.heldHere(pool)
	if r.store != nil && r.lane(pool) != nil {
		waiting += r.store.LaneWaiting(pool)
	}
	if waiting == 0 {
		limit = ""
	}
	return waiting, limit
}

// heldHere is heldBack without the messages in the store, which are for all
// instances, and with the limit also when none waits here.
func (r *Router) heldHere(pool string) (waiting int, limit string) {
	l := r.lane(pool)
	if l == nil {
		return 0, ""
	}
	waiting = len(l.ch)
	if s, ok := l.sub.(interface{ Stats() smpp.PoolStats }); ok {
		// These left the queue and wait for a place in the window or their turn.
		st := s.Stats()
		waiting += st.WaitingWindow + st.WaitingRate
	}
	return waiting, l.limit()
}

// laneCollector reports the limits of the next hops when Prometheus asks.
type laneCollector struct{ r *Router }

var (
	poolLabels      = []string{"pool"}
	poolInFlight    = prometheus.NewDesc("smscgw_pool_in_flight", "Messages sent to the next hop and not answered yet", poolLabels, nil)
	poolWindow      = prometheus.NewDesc("smscgw_pool_window", "Limit of smscgw_pool_in_flight: window_size times connections, or GW_5G_WINDOW", poolLabels, nil)
	poolMaxTPS      = prometheus.NewDesc("smscgw_pool_max_tps", "max_tps of the pool; 0: no limit", poolLabels, nil)
	poolWaiting     = prometheus.NewDesc("smscgw_pool_waiting", "Messages waiting for room at the next hop", poolLabels, nil)
	poolHeldBack    = prometheus.NewDesc("smscgw_pool_held_back_total", "Messages that came while the next hop was at a limit: window (window_size or GW_5G_WINDOW) or rate (max_tps)", []string{"pool", "limit"}, nil)
	poolDescriptors = []*prometheus.Desc{poolInFlight, poolWindow, poolMaxTPS, poolWaiting, poolHeldBack}
)

// RegisterMetrics registers the metrics of the next hops and their limits.
func (r *Router) RegisterMetrics(reg prometheus.Registerer) {
	reg.MustRegister(laneCollector{r}, loadCollector{r})
}

func (c laneCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range poolDescriptors {
		ch <- d
	}
}

func (c laneCollector) Collect(ch chan<- prometheus.Metric) {
	c.r.laneMu.RLock()
	lanes := slices.Collect(maps.Values(c.r.lanes))
	c.r.laneMu.RUnlock()
	for _, l := range lanes {
		gauge := func(d *prometheus.Desc, v int) {
			ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(v), l.name)
		}
		if w, ok := l.sub.(windowed); ok {
			used, size := w.Window()
			gauge(poolInFlight, used)
			gauge(poolWindow, size)
		}
		if cfg := c.r.poolManager.GetConfig(l.name); cfg != nil {
			gauge(poolMaxTPS, cfg.maxTPS())
		}
		waiting, _ := c.r.heldBack(l.name)
		gauge(poolWaiting, waiting)
		ch <- prometheus.MustNewConstMetric(poolHeldBack, prometheus.CounterValue, float64(l.heldWindow.Load()), l.name, limitWindow)
		ch <- prometheus.MustNewConstMetric(poolHeldBack, prometheus.CounterValue, float64(l.heldRate.Load()), l.name, limitRate)
	}
}

// openLane starts the lane of a next hop that takes slots messages at a time,
// instead of the one of an earlier configuration.
func (r *Router) openLane(name string, sub Submitter, slots int, pol *DeliveryPolicy) {
	if slots <= 0 {
		slots = builtInSlots
	}
	l := &lane{name: name, sub: sub, pol: pol, slots: slots, ch: make(chan forwardTask, r.laneSize), unstored: make(chan struct{}, slots), quit: make(chan struct{})}
	r.laneMu.Lock()
	old := r.lanes[name]
	r.lanes[name] = l
	r.laneMu.Unlock()
	if old != nil {
		old.close()
	}
	workers := min(slots, maxLaneWorkers)
	if _, ok := sub.(reserver); ok {
		workers += spareWorkers
	}
	for range workers {
		go r.laneWorker(l)
	}
	if pol != nil {
		r.early.allowSubmitTime(pol.Timeout)
	}
}

// closeLane ends the lane of a next hop that was removed. Its messages are
// routed again.
func (r *Router) closeLane(name string) {
	r.laneMu.Lock()
	l := r.lanes[name]
	delete(r.lanes, name)
	r.laneMu.Unlock()
	if l != nil {
		l.close()
	}
}

func (r *Router) lane(name string) *lane {
	r.laneMu.RLock()
	defer r.laneMu.RUnlock()
	return r.lanes[name]
}

// inMemory returns the messages that wait in memory for a forward worker or
// for room at their next hop.
func (r *Router) inMemory() int {
	n := len(r.forwardCh)
	r.laneMu.RLock()
	defer r.laneMu.RUnlock()
	for _, l := range r.lanes {
		n += len(l.ch)
	}
	return n
}

func (r *Router) laneWorker(l *lane) {
	for {
		select {
		case <-l.quit:
			// Nothing is put any more: what is left goes another way.
			for {
				select {
				case t := <-l.ch:
					r.run(t, r.route)
				default:
					return
				}
			}
		case t := <-l.ch:
			if len(l.ch) <= cap(l.ch)/2 && r.store != nil && r.store.LaneWaiting(l.name) > 0 {
				r.refillLanes()
			}
			r.run(t, func(t forwardTask) bool {
				cur, ok := r.poolManager.GetSubmitter(l.name)
				if !ok || cur != l.sub || !l.sub.IsHealthy() || !r.mtRoutes.leadsTo(t.msg.MSISDN, l.name) {
					return r.route(t) // the pool or the route changed while the message waited
				}
				t.msg.inLane = true
				pol := l.pol
				if pol == nil && !t.msg.Deadline.IsZero() {
					pol = heldPolicy // as resolve chose it (keepHeld)
				}
				r.send(l.sub, pol, t.msg)
				return true
			})
		}
	}
}

// refillLanes looks for messages that wait for a next hop now.
func (r *Router) refillLanes() {
	select {
	case r.refill <- struct{}{}:
	default:
	}
}

// run handles a task unless the gateway stops or the account is paused.
// handle returns false when it passed the task on. When the gateway stops,
// what is left in the queues stays recorded as active and RecoverDeliveries
// takes it up.
func (r *Router) run(t forwardTask, handle func(forwardTask) bool) {
	done := true
	if r.beginDelivery() {
		if !r.parkPaused(t.msg) {
			done = handle(t)
		}
		r.deliveries.Done()
	}
	if done && t.conn != nil {
		t.conn.InFlightAdd(-1)
	}
}

// route chooses the next hop of a message and passes the message to its lane,
// or to the store when the lane is full. It returns false when a lane has it.
func (r *Router) route(t forwardTask) bool {
	p := t.msg
	sub, pol, why := r.resolve(p)
	if sub == nil {
		r.noSouth(pol, p, why)
		return true
	}
	l := r.lane(p.Pool)
	if l != nil && l.sub == sub {
		l.noteLimit()
		if l.put(t) {
			return false
		}
	}
	if r.store == nil {
		r.send(sub, pol, p)
		return true
	}
	if l != nil {
		p.Lane = l.name
	}
	r.park(p)
	return true
}

// park puts a message that waits for room into the store.
func (r *Router) park(p *PendingSubmit) {
	r.waitSoon(p, func(error) {
		r.metrics.Stage.count(stageFailed)
		r.sendUndelivered(p, "the forward queue is full and the message could not be stored")
	})
}

// handOver passes a message its pool does not serve to the lane of the next
// pool (p.Pool), so that it does not wait for room there in this one's. It
// returns false if there is no such lane.
func (r *Router) handOver(p *PendingSubmit) bool {
	l := r.lane(p.Pool)
	if l == nil || r.store == nil {
		return false
	}
	// Not sent yet: the first pool did not take it.
	if p.Sent {
		if err := r.store.Unsent(p); err != nil {
			return true // the store is closed
		}
		p.Sent = false
	}
	l.noteLimit()
	if !l.put(forwardTask{msg: p}) {
		p.Lane = l.name
		r.park(p)
	}
	return true
}

// fillLanes takes messages that wait in the store for room at their next hop
// back into its lane, or routes them again when the next hop is gone.
func (r *Router) fillLanes(ctx context.Context) {
	if r.store == nil || !r.beginDelivery() {
		return
	}
	defer r.deliveries.Done()
	for _, name := range r.store.Lanes() {
		if r.poolManager.onlyElsewhere(name) {
			continue // for the others
		}
		l := r.lane(name)
		if to, ok := laneInstance(name); ok {
			if to != r.store.id && r.store.runs(to) {
				continue
			}
			l = r.lane(DevicePoolName)
		}
		for {
			room := submitRetryBatch
			if l != nil {
				room = min(room, cap(l.ch)-len(l.ch))
			}
			if room == 0 {
				break
			}
			list, err := r.store.DrainLane(name, room)
			if err != nil {
				r.logger.Warn("cannot read the messages waiting for a next hop", zap.String("pool", name), zap.Error(err))
				break
			}
			var again []*PendingSubmit
			for _, p := range list {
				if !p.Deadline.IsZero() && !p.NextAttempt.IsZero() {
					again = append(again, p) // one after the other for each handset
					continue
				}
				if t := (forwardTask{msg: p}); l == nil || !l.put(t) {
					select {
					case r.forwardCh <- t:
					case <-ctx.Done():
						return // all of them stay recorded as active
					}
				}
			}
			r.retryHeld(again)
			if len(list) < room {
				break
			}
		}
	}
}
