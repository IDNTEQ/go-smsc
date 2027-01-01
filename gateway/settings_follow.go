package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.uber.org/zap"
)

// What an instance keeps of the settings in memory follows changes that were made
// at another one. Each part registers how it reads itself again (onSettings).

// onSettings registers what reads settings again after a change elsewhere.
func (s *MessageStore) onSettings(read func() error) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	s.readers = append(s.readers, read)
}

// readAgainAfter is the wait after settings could not be read.
var readAgainAfter = 5 * time.Second

func now() int64 { return time.Now().UnixNano() }

// followSettings reads the settings again if another instance changed them. It
// does not wait: a change that is being made here comes first.
func (s *MessageStore) followSettings(v *view) {
	if s.settingsChanged(v.revision) {
		s.readAgain.Store(now())
	}
	if at := s.readAgain.Load(); at == 0 || at > now() || !s.settingsMu.TryLock() {
		return
	}
	s.readAgain.Store(0)
	s.changeMu.Lock()
	readers := slices.Clone(s.readers)
	s.changeMu.Unlock()
	go func() {
		defer s.settingsMu.Unlock()
		for _, read := range readers {
			if err := read(); err != nil {
				s.logger.Error("cannot read settings that another instance changed: trying again", zap.Error(err))
				s.readAgain.Store(now() + int64(readAgainAfter))
			}
		}
		s.logger.Info("settings changed by another instance")
	}()
}

// followRoutes reads the routes again.
func (r *Router) followRoutes() error {
	if r.routeConfig == nil {
		return nil
	}
	mt, err := r.routeConfig.LoadAllMTRoutes()
	if err != nil {
		return err
	}
	mo, err := r.routeConfig.LoadAllMORoutes()
	if err != nil {
		return err
	}
	if r.mtRoutes != nil {
		r.mtRoutes.Replace(mt)
	}
	if r.moRoutes == nil {
		r.SetMORoutes(mo)
	} else {
		r.moRoutes.Replace(mo)
	}
	return nil
}

// followPools brings the pools to what is stored. One that cannot be read stays
// as it is.
func (r *Router) followPools() error {
	if r.routeConfig == nil || r.poolManager == nil {
		return nil
	}
	stored, err := r.routeConfig.LoadAllPoolConfigs()
	pm := r.poolManager
	known := pm.storedPools()
	var unread *unreadablePools
	if errors.As(err, &unread) {
		pm.logger.Error("stored pools left out", zap.Error(err))
		for _, name := range unread.names {
			delete(known, name)
		}
	} else if err != nil {
		return err
	}
	var failed []error
	for _, cfg := range stored {
		old := pm.GetConfig(cfg.Name)
		delete(known, cfg.Name)
		if old != nil && samePool(old, cfg) {
			continue
		}
		if old != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := pm.Replace(ctx, cfg)
			cancel()
			if err == nil {
				continue
			}
			// It connected where it was changed. Keep trying here.
			pm.logger.Warn("a pool was changed and does not connect", zap.String("name", cfg.Name), zap.Error(err))
			if err := pm.Remove(cfg.Name); err != nil {
				failed = append(failed, err)
				continue
			}
		}
		if _, err := pm.AddRetrying(context.Background(), cfg, nil); err != nil {
			failed = append(failed, err)
		}
	}
	for name := range known {
		if err := pm.Remove(name); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// storedPools returns the names of the pools that are in the store: all but
// those of a bootstrap file that have never connected.
func (pm *PoolManager) storedPools() map[string]bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	out := map[string]bool{}
	for name := range pm.configs {
		if w := pm.waiting[name]; w == nil || !w.unstored {
			out[name] = true
		}
	}
	return out
}

// samePool reports whether two configurations of a pool are the same.
func samePool(a, b *SouthboundPoolConfig) bool {
	x, y := *a, *b
	x.setDefaults()
	y.setDefaults()
	_ = x.validate() // fills in the other defaults
	_ = y.validate()
	jx, err1 := json.Marshal(&x)
	jy, err2 := json.Marshal(&y)
	return err1 == nil && err2 == nil && string(jx) == string(jy)
}
