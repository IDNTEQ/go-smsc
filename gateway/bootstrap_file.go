package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"

	"go.uber.org/zap"
)

// BootstrapFile is the content of GW_BOOTSTRAP_FILE: southbound pools and the
// MT routes that use them, e.g.
//
//	{"pools": [{"name": "sim", "host": "127.0.10.21", "port": 2775, "system_id": "test",
//	            "password": "test", "connections": 1}],
//	 "mt_routes": [{"prefix": "99910000098", "strategy": "failover", "pools": [{"name": "sim"}]},
//	               {"prefix": "*", "strategy": "failover", "pools": [{"name": "network"}]}]}
type BootstrapFile struct {
	Pools    []*SouthboundPoolConfig `json:"pools"`
	MTRoutes []*MTRoute              `json:"mt_routes"`
}

// LoadBootstrapFile reads and checks a bootstrap file: every pool has a name,
// host and port; every route has a prefix and refers to pools of the file or
// to pools that already exist (known).
func LoadBootstrapFile(path string, known []string) (*BootstrapFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var bf BootstrapFile
	if err := json.Unmarshal(raw, &bf); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	names := slices.Clone(known)
	for _, p := range bf.Pools {
		if p.Name == "" || p.Host == "" || p.Port == 0 {
			return nil, fmt.Errorf("%s: a pool needs name, host and port", path)
		}
		if p.Connections == 0 {
			p.Connections = 1
		}
		names = append(names, p.Name)
	}
	for _, r := range bf.MTRoutes {
		if r.Prefix == "" || len(r.Pools) == 0 {
			return nil, fmt.Errorf("%s: a route needs a prefix and at least one pool", path)
		}
		if r.Strategy == "" {
			r.Strategy = "failover"
		}
		for _, rp := range r.Pools {
			if !slices.Contains(names, rp.Name) {
				return nil, fmt.Errorf("%s: route %q uses unknown pool %q", path, r.Prefix, rp.Name)
			}
		}
	}
	return &bf, nil
}

// ApplyBootstrapFile creates the file's pools that do not exist yet (and
// persists them) and saves its MT routes (replacing a route with the same
// prefix). It returns the names of the pools created and the route prefixes.
func ApplyBootstrapFile(ctx context.Context, path string, pm *PoolManager, rc *RouteConfigStore) (created, routes []string, err error) {
	bf, err := LoadBootstrapFile(path, pm.Names())
	if err != nil {
		return nil, nil, err
	}
	existing := pm.Names()
	for _, p := range bf.Pools {
		if slices.Contains(existing, p.Name) {
			continue
		}
		if err := pm.Add(ctx, p); err != nil {
			// The SMSC is not reachable yet: keep trying in the background,
			// so that one SMSC that is down does not stop the others.
			pm.logger.Warn("bootstrap pool not connected, retrying every 5 s", zap.String("pool", p.Name), zap.Error(err))
			go retryAddPool(ctx, pm, rc, p)
			continue
		}
		if err := rc.SavePoolConfig(p); err != nil {
			return created, nil, fmt.Errorf("persist pool %s: %w", p.Name, err)
		}
		created = append(created, p.Name)
	}
	for _, r := range bf.MTRoutes {
		if err := rc.SaveMTRoute(r); err != nil {
			return created, routes, fmt.Errorf("route %s: %w", r.Prefix, err)
		}
		routes = append(routes, r.Prefix)
	}
	return created, routes, nil
}

func retryAddPool(ctx context.Context, pm *PoolManager, rc *RouteConfigStore, p *SouthboundPoolConfig) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := pm.Add(ctx, p); err != nil {
				continue
			}
			if err := rc.SavePoolConfig(p); err != nil {
				pm.logger.Warn("persist bootstrap pool", zap.String("pool", p.Name), zap.Error(err))
			}
			pm.logger.Info("bootstrap pool connected", zap.String("pool", p.Name))
			return
		}
	}
}
