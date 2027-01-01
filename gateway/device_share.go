package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// A device is connected to one instance, which has the lease "device:<id>". The
// newest connection wins, as with one instance. An MT for a device that is
// connected elsewhere waits in the lane of that instance, which takes it from
// there. One for a device that is not connected stays where it is for the hold
// time, and moves when the device connects elsewhere.

const (
	deviceLease = "device:"
	deviceLanes = DevicePoolName + "#"
)

// deviceLane is the lane for what an instance has to send to its devices.
func deviceLane(instance int32) string { return fmt.Sprint(deviceLanes, instance) }

// laneInstance returns the instance of a deviceLane.
func laneInstance(lane string) (int32, bool) {
	s, ok := strings.CutPrefix(lane, deviceLanes)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 32)
	return int32(n), err == nil
}

// seize takes a slot away from whoever has it, and tells the others.
func (s *MessageStore) seize(name string, slot int, note string) error {
	ctx, cancel := s.query()
	defer cancel()
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO leases (name, slot, owner, up) VALUES ($1, $2, $3, true)
			ON CONFLICT (name, slot) DO UPDATE SET owner = excluded.owner, up = true`, name, slot, s.id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", s.channel, note)
		return err
	})
}

// deviceElsewhere returns the instance that the device with a number is
// connected to, if it is not this one.
func (g *DeviceGateway) deviceElsewhere(msisdn string) (int32, bool) {
	ms := g.store.store
	if ms.Alone() {
		return 0, false
	}
	dev, ok := g.store.ByMSISDN(normalizeMSISDN(msisdn))
	if !ok {
		return 0, false
	}
	g.mu.Lock()
	s := g.sessions[dev.ID]
	here := s != nil && s.conn != nil
	g.mu.Unlock()
	if here {
		return 0, false
	}
	return otherOwner(ms, ms.seen(), dev.ID)
}

// otherOwner returns the instance besides this one that has a device.
func otherOwner(ms *MessageStore, v *view, id string) (int32, bool) {
	for _, l := range v.leases[deviceLease+id] {
		_, runs := v.instances[l.owner]
		return l.owner, l.owner != ms.id && runs
	}
	return 0, false
}

// claimDevice makes a device this instance's.
func (g *DeviceGateway) claimDevice(c *deviceConn) error {
	err := g.store.store.seize(deviceLease+c.dev.ID, 0, noteDevice+":"+c.dev.ID)
	c.claimed = time.Now()
	return err
}

// letGoDevice gives a device back whose connection has ended, unless there is a
// new one.
func (g *DeviceGateway) letGoDevice(id string) {
	g.mu.Lock()
	s := g.sessions[id]
	busy := s != nil && s.conn != nil || g.claiming[id] > 0
	g.mu.Unlock()
	if busy {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	if err := g.store.store.free(ctx, deviceLease+id, 0); err != nil { // look does it later
		g.logger.Debug("cannot give back a device", zap.String("device", id), zap.Error(err))
	}
}

// look compares the devices here with what the database says.
func (g *DeviceGateway) look(v *view) {
	ms := g.store.store
	g.mu.Lock()
	ids := make([]string, 0, len(g.sessions))
	var lost []string // leases that are not there although the device is
	for id, s := range g.sessions {
		if _, elsewhere := otherOwner(ms, v, id); elsewhere {
			ids = append(ids, id)
		} else if s.conn != nil && s.conn.claimed.Before(v.at) && len(v.leases[deviceLease+id]) == 0 {
			lost = append(lost, id)
		}
	}
	var gone []string // leases of devices that are not here any more
	for name, list := range v.leases {
		id, ok := strings.CutPrefix(name, deviceLease)
		if !ok || list[0].owner != ms.id {
			continue
		}
		if s := g.sessions[id]; (s == nil || s.conn == nil) && g.claiming[id] == 0 {
			gone = append(gone, id)
		}
	}
	g.mu.Unlock()
	for _, id := range ids {
		g.passOnDevice(id, v)
	}
	for _, id := range lost {
		if _, err := ms.takePlace(deviceLease+id, true, 1); err != nil {
			g.logger.Debug("cannot take a device again", zap.String("device", id), zap.Error(err))
			break
		}
	}
	for _, id := range gone {
		g.letGoDevice(id)
	}
}

// connectedElsewhere handles the note of another instance that a device has
// connected to it.
func (g *DeviceGateway) connectedElsewhere(id string) {
	g.mu.Lock()
	known := g.sessions[id] != nil
	g.mu.Unlock()
	ms := g.store.store
	ctx, cancel := ms.query()
	defer cancel()
	v, err := ms.lookAt(ctx, deviceLease+id)
	if err != nil {
		return // the next look finds it
	}
	ms.expect(func(all *view) { all.leases = withLease(all.leases, deviceLease+id, v.leases[deviceLease+id]) })
	if known {
		g.passOnDevice(id, v)
	}
}

func withLease(all map[string][]lease, name string, list []lease) map[string][]lease {
	out := make(map[string][]lease, len(all)+1)
	for k, l := range all {
		out[k] = l
	}
	out[name] = list
	if len(list) == 0 { // as the database has it: no row, no entry
		delete(out, name)
	}
	return out
}

// passOnDevice ends the session of a device that another instance has: its
// connection is closed (4409), and what was not sent goes to the other. A
// message that nobody stores cannot go there, it ends with the session.
func (g *DeviceGateway) passOnDevice(id string, v *view) {
	owner, elsewhere := otherOwner(g.store.store, v, id)
	if !elsewhere {
		return
	}
	g.mu.Lock()
	s := g.sessions[id]
	if s == nil || g.stopped || g.claiming[id] > 0 || s.conn != nil && !s.conn.claimed.Before(v.at) {
		g.mu.Unlock()
		return
	}
	c := s.conn
	s.conn = nil
	var move, end []*mtEntry
	for _, e := range s.queue {
		if e.keeper != nil {
			move = append(move, e)
		} else {
			end = append(end, e)
		}
	}
	s.queue = end
	if e := s.inflight; e != nil && !e.onWire && e.keeper != nil { // markMT passes it on
		e.moved = owner
		s.inflight = nil
	}
	g.endSessionLocked(s)
	g.mu.Unlock()
	if c != nil {
		c.terminate(closeReplaced, "replaced by a newer connection")
		g.updateConnectedGauge()
	}
	for _, e := range move {
		e.keeper.pass(owner)
	}
	g.logger.Info("device connected to another instance", zap.String("device", id), zap.Int("passed_on", len(move)))
}

// startClaim and endClaim stand around the claim of a device, in which its lease
// has no session yet.
func (g *DeviceGateway) startClaim(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.claiming[id]++
}

// endClaimLocked: see startClaim. Hold mu.
func (g *DeviceGateway) endClaimLocked(id string) {
	if g.claiming[id]--; g.claiming[id] <= 0 {
		delete(g.claiming, id)
	}
}

var errNoClaim = errors.New("the database does not answer, try again later")

// claimFailed is the answer to a hello when the device cannot be claimed.
func claimFailed() (websocket.StatusCode, string) {
	return websocket.StatusTryAgainLater, errNoClaim.Error()
}
