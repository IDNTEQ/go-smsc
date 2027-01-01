package gateway

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// The connections of a pool and its max_tps are what the operator agreed to, for
// all instances together. Each connection is a slot of the lease "pool:<name>",
// and an instance opens as many as it has slots and sends at their part of the
// rate. An instance without a connection passes the messages for the pool on
// through the store (Router.passOn).

func leasePool(name string) string { return "pool:" + name }

// unboundPatience is how long a connection may be down here before another
// instance gets the slot: the next hop may be out of reach from here only. It is
// as long before this one takes the slot again.
const unboundPatience = 30 * time.Second

// poolShare is this instance's part of a pool.
type poolShare struct {
	name  string
	total int
	pool  *smpp.Pool

	elsewhere atomic.Bool // another instance has a connection that is bound

	mu      sync.Mutex
	closed  bool
	busy    bool // SetShare runs
	up      int  // slots marked as up
	missing time.Time
	refrain time.Time // takes no more than it has bound until then
}

// share takes this instance's part of a pool that is about to connect.
func (pm *PoolManager) share(ctx context.Context, cfg *SouthboundPoolConfig) (*poolShare, int, error) {
	sh := &poolShare{name: cfg.Name, total: cfg.Connections}
	if pm.store == nil {
		return sh, cfg.Connections, nil
	}
	v, err := pm.store.lookAt(ctx, leasePool(cfg.Name))
	if err != nil {
		return nil, 0, err
	}
	sh.see(v, pm.store.id)
	mine, _, err := pm.store.divide(ctx, v, leasePool(cfg.Name), cfg.Connections)
	return sh, len(mine), err
}

// see notes whether others have a connection.
func (sh *poolShare) see(v *view, me int32) {
	up := false
	for _, l := range v.leases[leasePool(sh.name)] {
		up = up || l.up && l.owner != me
	}
	sh.elsewhere.Store(up)
}

// giveBack frees the slots of a pool that is not connected, for the others.
func (pm *PoolManager) giveBack(name string) {
	if pm.store == nil {
		return
	}
	ctx, cancel := pm.store.query()
	defer cancel()
	if err := pm.store.freeAll(ctx, leasePool(name)); err != nil {
		pm.logger.Warn("cannot give back the connections of a pool", zap.String("name", name), zap.Error(err))
	}
}

// balance brings the connections of each pool to this instance's part.
func (pm *PoolManager) balance(v *view) {
	for _, sub := range pm.Submitters() {
		if s, ok := sub.(*SMPPSubmitter); ok && s.share != nil {
			pm.balancePool(v, s.share)
		}
	}
}

func (pm *PoolManager) balancePool(v *view, sh *poolShare) {
	sh.see(v, pm.store.id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.busy || sh.closed {
		return
	}
	ctx, cancel := pm.store.query()
	defer cancel()
	name, now := leasePool(sh.name), time.Now()
	st := sh.pool.Stats()
	if st.Bound >= st.Connections {
		sh.missing = time.Time{}
	} else if sh.missing.IsZero() {
		sh.missing = now
	}
	part := sh.total
	if alone := len(v.instances) <= 1; alone {
		sh.refrain = time.Time{}
	} else if !sh.missing.IsZero() && now.Sub(sh.missing) > unboundPatience {
		sh.refrain, sh.missing = now.Add(unboundPatience), time.Time{}
	}
	if now.Before(sh.refrain) {
		part = st.Bound
	}
	mine, surplus, err := pm.store.divideUpTo(ctx, v, name, sh.total, part)
	if err != nil {
		pm.logger.Warn("cannot share the connections of a pool", zap.String("name", sh.name), zap.Error(err))
		return
	}
	if up := min(st.Bound, len(mine)); up != sh.up || len(surplus) > 0 {
		if err := pm.store.setUp(ctx, name, mine[:up]); err != nil {
			pm.logger.Warn("cannot store the state of a pool", zap.String("name", sh.name), zap.Error(err))
			return
		}
		sh.up = up
	}
	if len(mine) == st.Connections && len(surplus) == 0 {
		return
	}
	pm.logger.Info("connections of a pool for this instance", zap.String("name", sh.name),
		zap.Int("now", len(mine)), zap.Int("before", st.Connections), zap.Int("of", sh.total))
	sh.busy = true
	go func() {
		sh.pool.SetShare(len(mine)) // waits for the last answers
		sh.mu.Lock()
		defer sh.mu.Unlock()
		sh.busy = false
		if sh.closed {
			return
		}
		ctx, cancel := pm.store.query()
		defer cancel()
		if err := pm.store.free(ctx, name, surplus...); err != nil {
			pm.logger.Warn("cannot give back connections of a pool", zap.String("name", sh.name), zap.Error(err))
		}
	}()
}

// cutOff closes every connection at once: this instance has not reached the
// database for the time of its claim, so others can have its part by now.
func (pm *PoolManager) cutOff() {
	for _, sub := range pm.Submitters() {
		s, ok := sub.(*SMPPSubmitter)
		if !ok || s.share == nil {
			continue
		}
		s.share.elsewhere.Store(false)
		s.pool.Drop()
	}
}

// onlyElsewhere reports whether a pool is connected at other instances and not
// at this one.
func (pm *PoolManager) onlyElsewhere(name string) bool {
	if pm == nil {
		return false
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	s, ok := pm.submitters[name].(*SMPPSubmitter)
	return ok && s.share != nil && s.share.elsewhere.Load() && s.pool.ActiveConnections() == 0
}

// passOn puts a message for a pool that only other instances are connected to
// where they find it. It returns false if this one can send it, or nobody.
func (r *Router) passOn(p *PendingSubmit) bool {
	if r.devices != nil && p.Pool == DevicePoolName && r.store != nil {
		to, elsewhere := r.devices.deviceElsewhere(p.MSISDN)
		if elsewhere {
			p.Lane = deviceLane(to)
			r.park(p)
		}
		return elsewhere
	}
	if r.store == nil || !r.poolManager.onlyElsewhere(p.Pool) {
		return false
	}
	p.Lane = p.Pool
	r.park(p)
	return true
}
