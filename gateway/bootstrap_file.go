package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"

	"go.uber.org/zap"
)

// BootstrapFile is the content of GW_BOOTSTRAP_FILE: southbound pools, the
// MT routes that use them, and device tokens (by SHA-256 only), e.g.
//
//	{"pools": [{"name": "sim", "host": "127.0.10.21", "port": 2775, "system_id": "test",
//	            "password": "test", "connections": 1}],
//	 "mt_routes": [{"prefix": "99910000098", "strategy": "failover", "pools": [{"name": "sim"}]},
//	               {"prefix": "99910000096", "pools": [{"name": "device"}]},
//	               {"prefix": "*", "strategy": "failover", "pools": [{"name": "network"}]}],
//	 "devices": [{"name": "lab card 96", "msisdn": "99910000096", "iccid": "89999010000000000996",
//	              "token_sha256": "<64 hex digits>"}]}
type BootstrapFile struct {
	Pools    []*SouthboundPoolConfig `json:"pools"`
	MTRoutes []*MTRoute              `json:"mt_routes"`
	Devices  []*DeviceSpec           `json:"devices"`
}

// BootstrapResult lists what ApplyBootstrapFile did.
type BootstrapResult struct {
	PoolsCreated []string
	MTRoutes     []string
	Devices      []string // MSISDNs
}

// LoadBootstrapFile reads and checks a bootstrap file: every pool has valid
// settings; every route has a prefix and refers to pools of the file, to
// pools that already exist (known) or to the reserved "device" pool; every
// device has a name, an MSISDN and a token_sha256.
func LoadBootstrapFile(path string, known []string) (*BootstrapFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var bf BootstrapFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a misspelt setting is an error, not a default
	if err := dec.Decode(&bf); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: more than one JSON value", path)
	}
	names := append(slices.Clone(known), DevicePoolName, FiveGPoolName)
	for _, p := range bf.Pools {
		if err := p.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if reservedPool(p.Name) {
			return nil, fmt.Errorf("%s: pool name %q is reserved for a built-in next hop", path, p.Name)
		}
		if err := p.checkAgreed(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		p.setDefaults()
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
	seen := map[string]bool{}
	for _, d := range bf.Devices {
		if err := d.validate(); err != nil {
			return nil, fmt.Errorf("%s: device %q: %w", path, d.Name, err)
		}
		if d.TokenSHA256 == "" {
			return nil, fmt.Errorf("%s: device %q needs token_sha256", path, d.Name)
		}
		if seen[d.MSISDN] {
			return nil, fmt.Errorf("%s: msisdn %s listed twice", path, d.MSISDN)
		}
		seen[d.MSISDN] = true
	}
	return &bf, nil
}

// ApplyBootstrapFile creates the file's pools that do not exist yet (and
// persists them once they connect), saves its MT routes (replacing a route with the same
// prefix) and its devices (idempotent: a device with the same token hash is
// updated, another device holding the MSISDN is replaced).
func ApplyBootstrapFile(ctx context.Context, path string, pm *PoolManager, rc *RouteConfigStore, ds *DeviceStore) (*BootstrapResult, error) {
	bf, err := LoadBootstrapFile(path, pm.Names())
	if err != nil {
		return nil, err
	}
	res := &BootstrapResult{}
	if len(bf.Devices) > 0 && ds == nil {
		return nil, fmt.Errorf("%s: devices listed but no device store", path)
	}
	for _, spec := range bf.Devices {
		d, replaced, err := ds.Apply(*spec)
		if err != nil {
			return res, fmt.Errorf("device %s: %w", spec.MSISDN, err)
		}
		if replaced != nil {
			pm.logger.Info("bootstrap: device token replaced", zap.String("device", d.String()))
		}
		res.Devices = append(res.Devices, d.MSISDN)
	}
	existing := pm.Names()
	for _, p := range bf.Pools {
		if slices.Contains(existing, p.Name) {
			continue
		}
		// An SMSC that is not reachable yet does not stop the others.
		up, err := pm.AddRetrying(ctx, p, func() {
			if err := rc.SavePoolConfig(p); err != nil {
				pm.logger.Error("cannot store a bootstrap pool", zap.String("pool", p.Name), zap.Error(err))
			}
		})
		if err != nil {
			return res, fmt.Errorf("pool %s: %w", p.Name, err)
		}
		if up {
			res.PoolsCreated = append(res.PoolsCreated, p.Name)
		}
	}
	for _, r := range bf.MTRoutes {
		if err := rc.SaveMTRoute(r); err != nil {
			return res, fmt.Errorf("route %s: %w", r.Prefix, err)
		}
		res.MTRoutes = append(res.MTRoutes, r.Prefix)
	}
	return res, nil
}
