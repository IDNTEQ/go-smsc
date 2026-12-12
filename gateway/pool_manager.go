package gateway

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/idnteq/go-smsc/smpp"
	"go.uber.org/zap"
)

// SouthboundPoolConfig defines a named southbound SMSC connection pool.
type SouthboundPoolConfig struct {
	Name                  string `json:"name"`
	Host                  string `json:"host"`
	Port                  int    `json:"port"`
	SystemID              string `json:"system_id"`
	Password              string `json:"password"`
	SourceAddr            string `json:"source_addr"`
	SourceAddrTON         *uint8 `json:"source_addr_ton,omitempty"` // default from source_addr: 1 for digits, 5 for text
	SourceAddrNPI         *uint8 `json:"source_addr_npi,omitempty"` // default from source_addr: 1 for digits, 0 for text
	Connections           int    `json:"connections"`
	WindowSize            int    `json:"window_size"`
	TLSEnabled            bool   `json:"tls_enabled"`
	TLSInsecureSkipVerify bool   `json:"tls_insecure_skip_verify"`
	BindMode              string `json:"bind_mode"`         // "transceiver", "transmitter", "receiver"
	InterfaceVersion      string `json:"interface_version"` // "3.4" or "5.0"

	// PasswordEnv names an environment variable with the password, so that it
	// need not be in a file.
	PasswordEnv string `json:"password_env,omitempty"`

	// ResponseAfterDelivery: the SMSC answers submit_sm when the delivery has
	// ended, and does not retry. See docs/delivery-retry.md.
	ResponseAfterDelivery bool  `json:"response_after_delivery,omitempty"`
	ResponseTimeoutSec    int   `json:"response_timeout_sec,omitempty"` // default 30, or 120 with response_after_delivery
	RequestAlert          bool  `json:"request_alert,omitempty"`        // ask for an alert when an absent handset is back
	RetryScheduleSec      []int `json:"retry_schedule_sec,omitempty"`   // default 60, 120, 300, 600, 1800, 3600; the last repeats
	RetryMaxAgeMin        int   `json:"retry_max_age_min,omitempty"`    // default 1440
	AlertFallbackMin      int   `json:"alert_fallback_min,omitempty"`   // default 60
}

// source returns the pool's source_addr with its TON and NPI: derived from
// the address (see smpp.SourceAddress) unless set in the configuration.
func (cfg *SouthboundPoolConfig) source() (string, byte, byte) {
	addr, ton, npi := smpp.SourceAddress(cfg.SourceAddr)
	if cfg.SourceAddrTON != nil {
		ton = *cfg.SourceAddrTON
	}
	if cfg.SourceAddrNPI != nil {
		npi = *cfg.SourceAddrNPI
	}
	return addr, ton, npi
}

// PoolHealth reports the health of a named pool.
type PoolHealth struct {
	Name              string `json:"name"`
	ActiveConnections int    `json:"active_connections"`
	Healthy           bool   `json:"healthy"`
}

// defaultWindow is the submit window per connection of a pool without
// response_after_delivery.
const defaultWindow = 100

// PoolManager manages multiple named smpp.Pool instances and Submitters.
type PoolManager struct {
	pools      map[string]*smpp.Pool
	submitters map[string]Submitter
	configs    map[string]*SouthboundPoolConfig
	handler    smpp.DeliverHandler
	logger     *zap.Logger
	mu         sync.RWMutex

	onAlert func(*smpp.Alert)
	onPool  func(slots int, pol *DeliveryPolicy) // a pool was added that can have slots messages in progress
}

// Policy returns the delivery policy of the named pool, nil if it has none.
func (pm *PoolManager) Policy(name string) *DeliveryPolicy {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if cfg := pm.configs[name]; cfg != nil {
		return cfg.policy()
	}
	return nil
}

// NewPoolManager creates a new PoolManager. The handler is shared across all
// pools and receives DLR/MO deliver_sm PDUs from every southbound connection.
func NewPoolManager(handler smpp.DeliverHandler, logger *zap.Logger) *PoolManager {
	return &PoolManager{
		pools:      make(map[string]*smpp.Pool),
		submitters: make(map[string]Submitter),
		configs:    make(map[string]*SouthboundPoolConfig),
		handler:    handler,
		logger:     logger,
	}
}

// Add creates and connects a new named southbound pool.
// Returns an error if the name is already taken or if all connections fail.
func (pm *PoolManager) Add(ctx context.Context, cfg *SouthboundPoolConfig) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	if cfg.Name == DevicePoolName {
		return fmt.Errorf("pool name %q is reserved for the device gateway", cfg.Name)
	}
	if _, exists := pm.submitters[cfg.Name]; exists {
		return fmt.Errorf("pool %q already exists", cfg.Name)
	}
	// Also check legacy pools map for backward compat.
	if _, exists := pm.pools[cfg.Name]; exists {
		return fmt.Errorf("pool %q already exists", cfg.Name)
	}

	return pm.addSMPP(ctx, cfg)
}

// addSMPP creates an SMPP pool and registers it.
func (pm *PoolManager) addSMPP(ctx context.Context, cfg *SouthboundPoolConfig) error {
	if err := cfg.validateDelivery(); err != nil {
		return err
	}
	pol := cfg.policy()
	password := cfg.Password
	if cfg.PasswordEnv != "" {
		if password = os.Getenv(cfg.PasswordEnv); password == "" {
			return fmt.Errorf("pool %q: environment variable %s is empty", cfg.Name, cfg.PasswordEnv)
		}
	}
	timeout := time.Duration(cfg.ResponseTimeoutSec) * time.Second
	if pol != nil {
		timeout = pol.Timeout
	}

	// Map string bind mode to smpp.BindMode.
	var bindMode smpp.BindMode
	switch cfg.BindMode {
	case "transmitter":
		bindMode = smpp.BindTransmitter
	case "receiver":
		bindMode = smpp.BindReceiver
	default:
		bindMode = smpp.BindTransceiver
	}

	// Map string interface version to byte.
	var ifVersion byte
	switch cfg.InterfaceVersion {
	case "5.0":
		ifVersion = 0x50
	default:
		ifVersion = 0x34
	}

	sourceAddr, sourceTON, sourceNPI := cfg.source()
	smppCfg := smpp.Config{
		Host:            cfg.Host,
		Port:            cfg.Port,
		SystemID:        cfg.SystemID,
		Password:        password,
		ResponseTimeout: timeout,
		OnAlert: func(a *smpp.Alert) {
			if pm.onAlert != nil {
				go pm.onAlert(a)
			}
		},
		SourceAddr:            sourceAddr,
		SourceAddrTON:         sourceTON,
		SourceAddrNPI:         sourceNPI,
		EnquireLinkSec:        30,
		TLSEnabled:            cfg.TLSEnabled,
		TLSInsecureSkipVerify: cfg.TLSInsecureSkipVerify,
		BindMode:              bindMode,
		InterfaceVersion:      ifVersion,
	}

	if cfg.Connections <= 0 {
		cfg.Connections = 2
	}
	if cfg.WindowSize <= 0 {
		cfg.WindowSize = defaultWindow
	}

	poolCfg := smpp.PoolConfig{
		Connections:      cfg.Connections,
		WindowSize:       cfg.WindowSize,
		DeliverWorkers:   16,
		DeliverQueueSize: 25000,
		SubmitTimeout:    60 * time.Second,
	}

	pool := smpp.NewPool(smppCfg, poolCfg, pm.handler, pm.logger.Named(cfg.Name))
	if err := pool.Connect(ctx); err != nil {
		return fmt.Errorf("connect pool %q: %w", cfg.Name, err)
	}

	sub := NewSMPPSubmitter(pool)
	pm.pools[cfg.Name] = pool
	pm.submitters[cfg.Name] = sub
	pm.configs[cfg.Name] = cfg
	if pm.onPool != nil {
		pm.onPool(cfg.Connections*cfg.WindowSize, pol)
	}
	pm.logger.Info("southbound pool added",
		zap.String("name", cfg.Name),
		zap.String("host", cfg.Host),
		zap.Int("port", cfg.Port),
		zap.Int("connections", cfg.Connections),
		zap.Int("window", cfg.WindowSize),
	)
	return nil
}

// AddSubmitter registers a Submitter that is not an SMPP pool, such as the
// device gateway under DevicePoolName.
func (pm *PoolManager) AddSubmitter(name string, sub Submitter) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if _, exists := pm.submitters[name]; exists {
		return fmt.Errorf("pool %q already exists", name)
	}
	if _, exists := pm.pools[name]; exists {
		return fmt.Errorf("pool %q already exists", name)
	}
	pm.submitters[name] = sub
	pm.logger.Info("submitter added", zap.String("name", name))
	return nil
}

// Get returns the SMPP pool with the given name and true, or nil and false if
// not found. For backward compatibility only; prefer GetSubmitter for new code.
func (pm *PoolManager) Get(name string) (*smpp.Pool, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	p, ok := pm.pools[name]
	return p, ok
}

// GetSubmitter returns the Submitter with the given name.
func (pm *PoolManager) GetSubmitter(name string) (Submitter, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	s, ok := pm.submitters[name]
	return s, ok
}

// Submitters returns every registered submitter.
func (pm *PoolManager) Submitters() []Submitter {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	out := make([]Submitter, 0, len(pm.submitters))
	for _, s := range pm.submitters {
		out = append(out, s)
	}
	return out
}

// Remove closes and removes the named pool. Returns an error if not found.
func (pm *PoolManager) Remove(name string) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	if name == DevicePoolName {
		return fmt.Errorf("pool %q is reserved for the device gateway", name)
	}
	sub, ok := pm.submitters[name]
	if !ok {
		// Fall back to legacy pools map.
		p, pok := pm.pools[name]
		if !pok {
			return fmt.Errorf("pool %q not found", name)
		}
		_ = p.Close()
		delete(pm.pools, name)
		delete(pm.configs, name)
		pm.logger.Info("southbound pool removed", zap.String("name", name))
		return nil
	}

	_ = sub.Close()
	delete(pm.submitters, name)
	delete(pm.pools, name)
	delete(pm.configs, name)
	pm.logger.Info("southbound pool removed", zap.String("name", name))
	return nil
}

// Health returns the health status of a named pool. If the pool
// does not exist, it returns an unhealthy PoolHealth.
func (pm *PoolManager) Health(name string) PoolHealth {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	if sub, ok := pm.submitters[name]; ok {
		active := sub.ActiveConnections()
		return PoolHealth{Name: name, ActiveConnections: active, Healthy: sub.IsHealthy()}
	}

	// Fall back to legacy pools map.
	p, ok := pm.pools[name]
	if !ok {
		return PoolHealth{Name: name, Healthy: false}
	}
	active := p.ActiveConnections()
	return PoolHealth{Name: name, ActiveConnections: active, Healthy: active > 0}
}

// AllHealth returns the health status of every managed pool.
func (pm *PoolManager) AllHealth() []PoolHealth {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	seen := make(map[string]bool, len(pm.submitters)+len(pm.pools))
	result := make([]PoolHealth, 0, len(pm.submitters)+len(pm.pools))

	for name, sub := range pm.submitters {
		seen[name] = true
		active := sub.ActiveConnections()
		result = append(result, PoolHealth{Name: name, ActiveConnections: active, Healthy: sub.IsHealthy()})
	}

	// Include any legacy pools not in the submitters map.
	for name, p := range pm.pools {
		if seen[name] {
			continue
		}
		active := p.ActiveConnections()
		result = append(result, PoolHealth{Name: name, ActiveConnections: active, Healthy: active > 0})
	}

	return result
}

// PoolListEntry combines pool configuration with live health status.
type PoolListEntry struct {
	Name              string `json:"name"`
	Host              string `json:"host"`
	Port              int    `json:"port"`
	SystemID          string `json:"system_id"`
	Connections       int    `json:"connections"`
	WindowSize        int    `json:"window_size"`
	BindMode          string `json:"bind_mode"`
	InterfaceVersion  string `json:"interface_version"`
	ActiveConnections int    `json:"active_connections"`
	Healthy           bool   `json:"healthy"`
}

// ListWithHealth returns pool configuration merged with live health for every
// managed pool, sorted by name.
func (pm *PoolManager) ListWithHealth() []PoolListEntry {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	seen := make(map[string]bool, len(pm.submitters)+len(pm.pools))
	result := make([]PoolListEntry, 0, len(pm.submitters)+len(pm.pools))

	for name, sub := range pm.submitters {
		seen[name] = true
		cfg := pm.configs[name]
		active := sub.ActiveConnections()
		entry := PoolListEntry{
			Name:              name,
			ActiveConnections: active,
			Healthy:           sub.IsHealthy(),
		}
		if cfg != nil {
			entry.Host = cfg.Host
			entry.Port = cfg.Port
			entry.SystemID = cfg.SystemID
			entry.Connections = cfg.Connections
			entry.WindowSize = cfg.WindowSize
			entry.BindMode = cfg.BindMode
			entry.InterfaceVersion = cfg.InterfaceVersion
		}
		result = append(result, entry)
	}

	// Include any legacy pools not in the submitters map.
	for name, p := range pm.pools {
		if seen[name] {
			continue
		}
		cfg := pm.configs[name]
		active := p.ActiveConnections()
		entry := PoolListEntry{
			Name:              name,
			ActiveConnections: active,
			Healthy:           active > 0,
		}
		if cfg != nil {
			entry.Host = cfg.Host
			entry.Port = cfg.Port
			entry.SystemID = cfg.SystemID
			entry.Connections = cfg.Connections
			entry.WindowSize = cfg.WindowSize
			entry.BindMode = cfg.BindMode
			entry.InterfaceVersion = cfg.InterfaceVersion
		}
		result = append(result, entry)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// GetConfig returns the stored configuration for the named pool, or nil if
// the pool does not exist.
func (pm *PoolManager) GetConfig(name string) *SouthboundPoolConfig {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.configs[name]
}

// Names returns the names of all managed pools (unordered).
func (pm *PoolManager) Names() []string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	seen := make(map[string]bool, len(pm.submitters)+len(pm.pools))
	names := make([]string, 0, len(pm.submitters)+len(pm.pools))
	for n := range pm.submitters {
		seen[n] = true
		names = append(names, n)
	}
	for n := range pm.pools {
		if !seen[n] {
			names = append(names, n)
		}
	}
	return names
}

// PoolNames returns a sorted list of all managed pool names.
func (pm *PoolManager) PoolNames() []string {
	names := pm.Names()
	sort.Strings(names)
	return names
}

// Close shuts down all managed pools and clears internal state.
func (pm *PoolManager) Close() {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	closed := make(map[string]bool)
	for name, sub := range pm.submitters {
		_ = sub.Close()
		closed[name] = true
		pm.logger.Info("southbound pool closed", zap.String("name", name))
	}
	for name, p := range pm.pools {
		if !closed[name] {
			_ = p.Close()
			pm.logger.Info("southbound pool closed", zap.String("name", name))
		}
	}
	pm.pools = make(map[string]*smpp.Pool)
	pm.submitters = make(map[string]Submitter)
	pm.configs = make(map[string]*SouthboundPoolConfig)
}
