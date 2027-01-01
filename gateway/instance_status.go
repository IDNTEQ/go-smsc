package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// What the dashboard and the admin API show is for all instances. So each keeps
// in its row what it does now, and adds what the others say to its own numbers.

// instanceStatus is the part of one instance.
type instanceStatus struct {
	Name     string           `json:"-"`
	Started  time.Time        `json:"started"`
	Sessions []ConnectionInfo `json:"sessions"`
	Live     LiveSnapshot     `json:"live"`
	Totals   instanceTotals   `json:"totals"`
}

// instanceTotals are counted since the start of the instance.
type instanceTotals struct {
	Submits   int64 `json:"submits"`
	DLRs      int64 `json:"dlrs"`
	MO        int64 `json:"mo"`
	Forwarded int64 `json:"forwarded"`
	Throttled int64 `json:"throttled"`
}

func (t *instanceTotals) add(o instanceTotals) {
	t.Submits += o.Submits
	t.DLRs += o.DLRs
	t.MO += o.MO
	t.Forwarded += o.Forwarded
	t.Throttled += o.Throttled
}

// LiveInstance is one of several instances, as the dashboard shows it.
type LiveInstance struct {
	Name     string    `json:"name"`
	Version  string    `json:"version"`
	Started  time.Time `json:"started"`
	Sessions int       `json:"sessions"`
	InRate   float64   `json:"in_rate"`
	OutRate  float64   `json:"out_rate"`
	Answers  bool      `json:"answers"` // the one that sent this
}

func (st *instanceStatus) view() LiveInstance {
	return LiveInstance{Name: st.Name, Version: st.Live.Version, Started: st.Started, Sessions: len(st.Sessions),
		InRate: st.Live.Queue.InRate, OutRate: st.Live.Queue.OutRate}
}

// exchangeStatus stores what this instance says and returns what the others do.
func (s *MessageStore) exchangeStatus(mine *instanceStatus) ([]instanceStatus, error) {
	data, err := json.Marshal(mine)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var out []instanceStatus
	b := &pgx.Batch{}
	b.Queue("UPDATE instances SET status = $2::json WHERE id = $1", s.id, string(data))
	b.Queue("SELECT name, status FROM instances WHERE id <> $1 AND expires > now() AND status IS NOT NULL ORDER BY name", s.id).Query(func(rows pgx.Rows) error {
		var name string
		var raw []byte
		_, err := pgx.ForEachRow(rows, []any{&name, &raw}, func() error {
			st := instanceStatus{}
			if err := json.Unmarshal(raw, &st); err != nil {
				s.logger.Debug("the status of an instance", zap.String("instance", name), zap.Error(err))
				return nil // of another version
			}
			st.Name = name
			out = append(out, st)
			return nil
		})
		return err
	})
	return out, s.db.SendBatch(ctx, b).Close()
}

// add puts what another instance does into a snapshot.
func (s *LiveSnapshot) add(o *LiveSnapshot) {
	for _, e := range o.ESMEs {
		if e.Sessions == 0 {
			continue
		}
		i := slices.IndexFunc(s.ESMEs, func(x LiveESME) bool { return x.ID == e.ID })
		if i < 0 {
			s.ESMEs = append(s.ESMEs, e)
			continue
		}
		x := &s.ESMEs[i]
		x.Sessions += e.Sessions
		x.BindModes = append(x.BindModes, e.BindModes...)
		x.Remote = cmp.Or(x.Remote, e.Remote)
		if x.Since.IsZero() || !e.Since.IsZero() && e.Since.Before(x.Since) {
			x.Since = e.Since
		}
		x.InFlight += e.InFlight
		x.TPS = round1(x.TPS + e.TPS)
		x.SubmitsTotal += e.SubmitsTotal
	}
	for _, e := range o.Elements {
		i := slices.IndexFunc(s.Elements, func(x LiveElement) bool { return x.Name == e.Name })
		if i < 0 {
			continue // about to be added or removed here
		}
		x := &s.Elements[i]
		if x.Host == "" {
			x.Connections += e.Connections // of a built-in next hop: those that are there
		}
		x.Active += e.Active
		x.WindowUsed += e.WindowUsed
		x.WindowSize += e.WindowSize
		x.Waiting += e.Waiting
		x.LimitedBy = cmp.Or(x.LimitedBy, e.LimitedBy)
		x.TPS = round1(x.TPS + e.TPS)
		x.Healthy = x.Healthy || e.Healthy
	}
	s.Queue.Ready += o.Queue.Ready
	s.Queue.InRate = round1(s.Queue.InRate + o.Queue.InRate)
	s.Queue.OutRate = round1(s.Queue.OutRate + o.Queue.OutRate)
	s.Throttle.ThrottledTotal += o.Throttle.ThrottledTotal
	s.Throttle.ThrottledRate = round1(s.Throttle.ThrottledRate + o.Throttle.ThrottledRate)
	for _, r := range o.Throttle.Accounts {
		i := slices.IndexFunc(s.Throttle.Accounts, func(x LiveThrottleRecord) bool { return x.ID == r.ID })
		if i < 0 {
			s.Throttle.Accounts = append(s.Throttle.Accounts, r)
			continue
		}
		s.Throttle.Accounts[i].TPS = round1(s.Throttle.Accounts[i].TPS + r.TPS)
	}
	for _, p := range o.Paths {
		i := slices.IndexFunc(s.Paths, func(x LivePath) bool { return x.Path == p.Path })
		if i < 0 {
			s.Paths = append(s.Paths, p)
			continue
		}
		x := &s.Paths[i]
		x.Total += p.Total
		x.Rate = round1(x.Rate + p.Rate)
		for k, v := range p.Outcomes {
			x.Outcomes[k] = round1(x.Outcomes[k] + v)
		}
	}
}

// eventsOfAll puts the last events of several instances together, each with the
// name of its instance.
func eventsOfAll(all []instanceStatus) []SessionEvent {
	out := []SessionEvent{}
	for _, st := range all {
		for _, e := range st.Live.Events {
			e.Text += " · " + st.Name
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(a, b SessionEvent) int { return b.TS.Compare(a.TS) })
	return out[:min(len(out), eventLogSize)]
}

// ---- admin API ----

// others returns what the other instances said last.
func (f *liveFeed) others() []instanceStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.elsewhere
}

// sessionsOfAll returns the sessions of every instance.
func (a *AdminAPI) sessionsOfAll() []ConnectionInfo {
	list := []ConnectionInfo{}
	if a.server != nil {
		list = a.server.ListConnections()
	}
	others := a.live.others()
	if len(others) == 0 {
		return list
	}
	for i := range list {
		list[i].Instance = a.router.store.instance
	}
	for _, st := range others {
		for _, c := range st.Sessions {
			c.Instance = st.Name
			list = append(list, c)
		}
	}
	return list
}

// addOthers adds the connections of a pool at the other instances.
func addOthers(others []instanceStatus, pool string, builtIn bool, connections, active *int, healthy *bool) {
	for _, st := range others {
		for _, e := range st.Live.Elements {
			if e.Name != pool {
				continue
			}
			if builtIn && connections != nil {
				*connections += e.Connections
			}
			*active += e.Active
			*healthy = *healthy || e.Healthy
		}
	}
}

func (a *AdminAPI) poolsOfAll() []PoolListEntry {
	list, others := a.poolManager.ListWithHealth(), a.live.others()
	for i := range list {
		p := &list[i]
		addOthers(others, p.Name, p.Host == "", &p.Connections, &p.ActiveConnections, &p.Healthy)
	}
	return list
}

func (a *AdminAPI) healthOfAll() []PoolHealth {
	list, others := a.poolManager.AllHealth(), a.live.others()
	for i := range list {
		p := &list[i]
		addOthers(others, p.Name, false, nil, &p.ActiveConnections, &p.Healthy)
	}
	return list
}
