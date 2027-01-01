package gateway

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// A client can have sessions at several instances, and max_binds and max_tps of
// its account are for all of them together. Each session is a slot of the lease
// "client:<system_id>", "up" if it can receive.

const clientLease = "client:"

// anySlots is the number of slots when there is no limit.
const anySlots = 1 << 20

// otherSessions are the sessions of a client at other instances.
type otherSessions struct {
	n        int
	first    int // of these, at instances that started before this one
	receives bool
}

var errTooManyBinds = errors.New("too many binds")

// takePlace takes the first free slot below n and returns the number of the
// lease, 0 if n are taken. After a change of n some of these can be above it.
func (s *MessageStore) takePlace(name string, up bool, n int) (int64, error) {
	ctx, cancel := s.query()
	defer cancel()
	for {
		rows, err := s.db.Query(ctx, `INSERT INTO leases (name, slot, owner, up)
			SELECT $1, free, $2, $3 FROM generate_series(0, least($4::int - 1, (SELECT count(*) FROM leases WHERE name = $1)::int)) AS free WHERE NOT EXISTS (SELECT FROM leases WHERE name = $1 AND slot = free)
				AND (SELECT count(*) FROM leases WHERE name = $1) < $4 ORDER BY free LIMIT 1
			ON CONFLICT DO NOTHING RETURNING leases.n`, name, s.id, up, n)
		if err != nil {
			return 0, err
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return 0, err
		}
		if len(got) == 1 {
			return got[0], nil
		}
		// None is free, or another instance was faster.
		var used int
		if err := s.db.QueryRow(ctx, "SELECT count(*) FROM leases WHERE name = $1", name).Scan(&used); err != nil {
			return 0, err
		}
		if used >= n {
			return 0, nil
		}
	}
}

// freePlaces gives leases of takePlace back. Not by their slots: another session
// can have one of these by now.
func (s *MessageStore) freePlaces(name string, n ...int64) error {
	ctx, cancel := s.query()
	defer cancel()
	_, err := s.db.Exec(ctx, "DELETE FROM leases WHERE name = $1 AND n = ANY($2::bigint[]) AND owner = $3", name, n, s.id)
	return err
}

// freeOthers removes the slots that other instances have, and returns how many.
// They see it at their next look.
func (s *MessageStore) freeOthers(name string) (int, error) {
	ctx, cancel := s.query()
	defer cancel()
	tag, err := s.db.Exec(ctx, "DELETE FROM leases WHERE name = $1 AND owner <> $2", name, s.id)
	return int(tag.RowsAffected()), err
}

func (s *Server) store() *MessageStore {
	if s.router == nil {
		return nil
	}
	return s.router.store
}

// takeSlot counts a session against max_binds, at all instances.
func (s *Server) takeSlot(c *Connection) error {
	c.lease = 0
	store := s.store()
	if store == nil {
		return nil
	}
	n := c.connConfig.MaxBinds
	if n <= 0 {
		n = anySlots
	}
	lease, err := store.takePlace(clientLease+c.SystemID, c.BindMode != smpp.BindTransmitter, n)
	if err != nil {
		return err
	}
	if lease == 0 {
		return errTooManyBinds
	}
	c.lease = lease
	return nil
}

// freeSlot gives back the slot of a session that ended. If the database does
// not answer, look does it later.
func (s *Server) freeSlot(c *Connection) {
	store := s.store()
	if store == nil || c.lease == 0 {
		return
	}
	if err := store.freePlaces(clientLease+c.ID, c.lease); err != nil {
		s.logger.Debug("cannot give back the place of a session", zap.String("conn_id", c.ID), zap.Error(err))
	}
}

// look compares the sessions with what the database says about all instances.
func (s *Server) look(v *view) {
	store := s.store()
	others := map[string]otherSessions{}
	mine := map[string][]int64{}
	for name, list := range v.leases {
		id, ok := strings.CutPrefix(name, clientLease)
		if !ok {
			continue
		}
		for _, l := range list {
			if l.owner == store.id {
				mine[id] = append(mine[id], l.n)
				continue
			}
			o := others[id]
			o.n++
			if l.owner < store.id {
				o.first++
			}
			o.receives = o.receives || l.up
			others[id] = o
		}
	}

	var closed []*Connection
	s.connMu.Lock()
	before := s.others
	s.others = others
	for id, o := range before {
		if o.receives && !others[id].receives && !slices.ContainsFunc(s.conns[id], (*Connection).receives) {
			s.disconnects[id] = time.Now()
		}
	}
	for id, o := range others {
		if o.receives {
			delete(s.disconnects, id)
		}
	}
	for c := range s.sessions() {
		i := slices.Index(mine[c.ID], c.lease)
		switch {
		case i >= 0:
			mine[c.ID] = slices.Delete(mine[c.ID], i, i+1)
		case c.lease != 0 && c.admitted.Before(v.at):
			closed = append(closed, c)
		}
	}
	// A session that is being admitted has its lease before it is in the list.
	settled := s.admitting == 0 && s.admittedAt.Before(v.at)
	s.connMu.Unlock()

	for _, c := range closed {
		s.logger.Info("session closed from another instance", zap.String("conn_id", c.ID))
		_ = c.Close()
	}
	if !settled {
		return
	}
	for id, leases := range mine { // of sessions that are gone
		if len(leases) == 0 {
			continue
		}
		if err := store.freePlaces(clientLease+id, leases...); err != nil {
			s.logger.Debug("cannot give back the places of sessions", zap.String("conn_id", id), zap.Error(err))
		}
	}
}

// receivesElsewhere reports whether a client has a session that can receive at
// another instance.
func (s *Server) receivesElsewhere(connID string) bool {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	return s.others[connID].receives
}

// partOfTPS is what the sessions here have of a limit for all sessions of a
// client in one second. Each session has its turn for one submit after the
// other, so that the parts of all instances are the limit, also if that is less
// than the number of sessions.
func (s *Server) partOfTPS(connID string, limit int, second int64) int {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	here, others := int64(len(s.conns[connID])), s.others[connID]
	if others.n == 0 || here == 0 {
		return limit
	}
	all := here + int64(others.n)
	until := func(submits int64) int64 { // turns of the sessions here
		return submits/all*here + min(max(submits%all-int64(others.first), 0), here)
	}
	return int(until((second+1)*int64(limit)) - until(second*int64(limit)))
}

// ---- the client of a number ----

// An MO goes to the client that last sent to its number. The database knows it.
// The memory of an instance does too, as long as it is the only one.

// trustClients decides whether the memory knows the last client of a number. It
// does not while other instances run, nor what they left.
func (r *Router) trustClients(v *view) {
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()
	alone := len(v.instances) == 1
	if !alone || v.lastID != r.clientsSince {
		r.clientsKnown.Store(false)
	}
	r.clientsSince = v.lastID
	if alone && !r.clientsKnown.Load() {
		r.msisdnAffinity.Clear()
		r.clientsKnown.Store(true)
	}
}

// noteClientOf keeps which client sent to a number last. The store gets it each
// time: another client can have sent at another instance meanwhile.
func (r *Router) noteClientOf(msisdn, connID string) {
	r.msisdnAffinity.Set(msisdn, connID)
	if r.store != nil {
		r.store.SetClientOf(msisdn, connID)
	}
}

// clientOf returns the client that last sent to a number, "" for none.
func (r *Router) clientOf(msisdn string) string {
	connID, ok := r.msisdnAffinity.Get(msisdn)
	if r.store == nil || ok && r.clientsKnown.Load() {
		return connID
	}
	c, err := r.store.ClientOf(msisdn)
	if err != nil {
		r.logger.Warn("cannot read which client a number belongs to", zap.Error(err))
		return connID
	}
	return c
}
