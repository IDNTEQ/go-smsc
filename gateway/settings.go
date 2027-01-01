package gateway

import (
	"errors"
	"sync/atomic"
)

// Settings are the gateway settings managed in the admin UI (and the config
// export), as opposed to the GW_* environment of the process.
type Settings struct {
	// CDRRetentionDays is how long CDRs are kept; 0 writes none.
	CDRRetentionDays int `json:"cdr_retention_days"`
	// CDRChargeOn is the event whose CDR carries the account's cost_per_sms:
	// "submit" (the next hop accepted the message) or "delivery" (the
	// receipt says delivered).
	CDRChargeOn string `json:"cdr_charge_on"`
}

// Events a CDR is written for, and that a charge can be on.
const (
	CDRSubmit   = "submit"
	CDRDelivery = "delivery"
)

// DefaultSettings are the settings of a new gateway.
var DefaultSettings = Settings{CDRRetentionDays: 90, CDRChargeOn: CDRSubmit}

// Validate checks the settings.
func (s *Settings) Validate() error {
	if s.CDRRetentionDays < 0 || s.CDRRetentionDays > 3650 {
		return errors.New("cdr_retention_days must be 0 to 3650")
	}
	if s.CDRChargeOn != CDRSubmit && s.CDRChargeOn != CDRDelivery {
		return errors.New("cdr_charge_on must be submit or delivery")
	}
	return nil
}

// settingsKey is where the settings are kept in the store.
const settingsKey = "settings:gateway"

// SettingsStore keeps the settings in the store, with the current ones in
// memory.
type SettingsStore struct {
	store *MessageStore
	cur   atomic.Pointer[Settings]
}

// NewSettingsStore loads the settings, DefaultSettings when none are stored.
// A nil store keeps them in memory only.
func NewSettingsStore(store *MessageStore) (*SettingsStore, error) {
	ss := &SettingsStore{store: store}
	if store != nil {
		store.onSettings(ss.read)
	}
	return ss, ss.read()
}

func (ss *SettingsStore) read() error {
	s := DefaultSettings
	if ss.store != nil {
		if err := ss.store.GetJSON(settingsKey, &s); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	ss.cur.Store(&s)
	return nil
}

// Get returns the current settings.
func (ss *SettingsStore) Get() Settings {
	if ss == nil {
		return DefaultSettings
	}
	return *ss.cur.Load()
}

// Put checks, stores and applies new settings.
func (ss *SettingsStore) Put(s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if ss.store != nil {
		if err := ss.store.SetJSON(settingsKey, &s); err != nil {
			return err
		}
	}
	ss.cur.Store(&s)
	return nil
}
