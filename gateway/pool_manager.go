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

	// Path is the delivery path behind the pool, for the stage metrics and
	// the dashboard: "smpp" (an SMSC; the default), "map" (ss7-gateway) or
	// "diameter" (diameter-gateway). A network gateway answers after the
	// delivery, so map and diameter need response_after_delivery.
	Path string `json:"path,omitempty"`
}

// validatePath checks the pool's delivery path.
func (cfg *SouthboundPoolConfig) validatePath() error {
	switch cfg.Path {
	case "", PathSMPP:
	case PathMAP, PathDiameter:
		if !cfg.ResponseAfterDelivery {
			return fmt.Errorf("pool %q: path %s is a network gateway and needs response_after_delivery", cfg.Name, cfg.Path)
		}
	default:
		return fmt.Errorf("pool %q: path must be smpp, map or diameter", cfg.Name)
	}
	return nil
}

// reservedPool reports whether name belongs to a built-in next hop: the
// device gateway or the 5G module.
func reservedPool(name string) bool { return name == DevicePoolName || name == FiveGPoolName }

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

	// policies of built-in next hops that are not SMPP pools (the 5G module).
	policies map[string]*DeliveryPolicy
}

// Policy returns the delivery policy of the named pool, nil if it has none.
func (pm *PoolManager) Policy(name string) *DeliveryPolicy {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if cfg := pm.configs[name]; cfg != nil {
		return cfg.policy()
	}
	return pm.policies[name]
}

// NewPoolManager creates a new PoolManager. The handler is shared across all
// pools and receives DLR/MO deliver_sm PDUs from every southbound connection.
func NewPoolManager(handler smpp.DeliverHandler, logger *zap.Logger) *PoolManager {
	return &PoolManager{
		pools:      make(map[string]*smpp.Pool),
		submitters: make(map[string]Submitter),
		configs:    make(map[string]*SouthboundPoolConfig),
		policies:   make(map[string]*DeliveryPolicy),
		handler:    handler,
		logger:     logger,
	}
}

// Add creates and connects a new named southbound pool.
// Returns an error if the name is already taken or if all connections fail.
func (pm *PoolManager) Add(ctx context.Context, cfg *SouthboundPoolConfig) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	if reservedPool(cfg.Name) {
		return fmt.Errorf("pool name %q is reserved for a built-in next hop", cfg.Name)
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
	pool, err := pm.connect(ctx, cfg)
	if err != nil {
		return err
	}
	pm.register(cfg, pool)
	return nil
}

// Replace connects a pool with the new configuration of an existing pool
// and then swaps it in; the old pool is closed after the swap, which stops
// its reconnect loop. If the new pool cannot connect, the old one keeps
// running and the error is returned. If the pool was removed while the new
// one connected, the new one is closed and the pool stays removed.
func (pm *PoolManager) Replace(ctx context.Context, cfg *SouthboundPoolConfig) error {
	pm.mu.RLock()
	_, ok := pm.configs[cfg.Name]
	pm.mu.RUnlock()
	if !ok {
		return fmt.Errorf("pool %q not found", cfg.Name)
	}
	pool, err := pm.connect(ctx, cfg)
	if err != nil {
		return err
	}
	pm.mu.Lock()
	if _, ok := pm.configs[cfg.Name]; !ok {
		pm.mu.Unlock()
		_ = pool.Close()
		return fmt.Errorf("pool %q not found", cfg.Name)
	}
	old := pm.submitters[cfg.Name]
	pm.register(cfg, pool)
	pm.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	pm.logger.Info("southbound pool replaced", zap.String("name", cfg.Name))
	return nil
}

// connect builds and connects the SMPP pool of a configuration.
func (pm *PoolManager) connect(ctx context.Context, cfg *SouthboundPoolConfig) (*smpp.Pool, error) {
	if cfg.Name == "" || cfg.Host == "" || cfg.Port <= 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("pool needs a name, a host and a port")
	}
	switch cfg.BindMode {
	case "", "transceiver", "transmitter", "receiver":
	default:
		return nil, fmt.Errorf("pool %q: bind_mode must be transceiver, transmitter or receiver", cfg.Name)
	}
	switch cfg.InterfaceVersion {
	case "", "3.4", "5.0":
	default:
		return nil, fmt.Errorf("pool %q: interface_version must be 3.4 or 5.0", cfg.Name)
	}
	if err := cfg.validateDelivery(); err != nil {
		return nil, err
	}
	if err := cfg.validatePath(); err != nil {
		return nil, err
	}
	pol := cfg.policy()
	password := cfg.Password
	if cfg.PasswordEnv != "" {
		if password = os.Getenv(cfg.PasswordEnv); password == "" {
			return nil, fmt.Errorf("pool %q: environment variable %s is empty", cfg.Name, cfg.PasswordEnv)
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
		return nil, fmt.Errorf("connect pool %q: %w", cfg.Name, err)
	}
	return pool, nil
}

// register puts a connected pool under its name. Hold pm.mu.
func (pm *PoolManager) register(cfg *SouthboundPoolConfig, pool *smpp.Pool) {
	pol := cfg.policy()
	sub := NewSMPPSubmitter(pool)
	sub.path = cfg.Path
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

// AddPolicySubmitter registers a built-in next hop that answers after the
// delivery (the 5G module): its results are handled by pol like those of a
// pool with response_after_delivery, with up to slots messages in progress.
func (pm *PoolManager) AddPolicySubmitter(name string, sub Submitter, pol *DeliveryPolicy, slots int) error {
	if pol == nil {
		return fmt.Errorf("pool %q: a delivery policy is required", name)
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if _, exists := pm.submitters[name]; exists {
		return fmt.Errorf("pool %q already exists", name)
	}
	pm.submitters[name] = sub
	pm.policies[name] = pol
	if pm.onPool != nil {
		pm.onPool(slots, pol)
	}
	pm.logger.Info("submitter added", zap.String("name", name), zap.Int("slots", slots))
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

	if reservedPool(name) {
		return fmt.Errorf("pool %q is a built-in next hop and cannot be removed", name)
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
	Path              string `json:"path,omitempty"`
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
			entry.Path = cfg.Path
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
			entry.Path = cfg.Path
		}
		result = append(result, entry)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// PoolConfigView is a pool's configuration as the admin API shows it: the
// password is never returned, only whether one is set.
type PoolConfigView struct {
	SouthboundPoolConfig
	PasswordSet bool `json:"password_set"`
}

// View returns cfg without its password.
func (cfg *SouthboundPoolConfig) View() PoolConfigView {
	v := PoolConfigView{SouthboundPoolConfig: *cfg, PasswordSet: cfg.Password != ""}
	v.Password = ""
	return v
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
