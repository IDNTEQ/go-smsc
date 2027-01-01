package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/idnteq/go-smsc/smpp"
	"go.uber.org/zap"
)

// SouthboundPoolConfig defines a named southbound SMSC connection pool.
type SouthboundPoolConfig struct {
	Name          string `json:"name"`
	Host          string `json:"host"`
	Port          int    `json:"port"`
	SystemID      string `json:"system_id"`
	Password      string `json:"password"`
	SourceAddr    string `json:"source_addr"`
	SourceAddrTON *uint8 `json:"source_addr_ton,omitempty"` // default from source_addr: 1 for digits, 5 for text
	SourceAddrNPI *uint8 `json:"source_addr_npi,omitempty"` // default from source_addr: 1 for digits, 0 for text
	Connections   int    `json:"connections"`
	WindowSize    int    `json:"window_size"`
	// MaxTPS is the most messages per second to this SMSC, over all
	// connections, evenly spaced; 0 is no limit. A new pool to somebody
	// else's SMSC must have it (checkAgreed).
	MaxTPS *int `json:"max_tps,omitempty"`
	// EnquireLinkSec is the time between two enquire_link on a connection
	// (default defaultEnquireLink). One without an answer within 10 s ends the
	// connection, and the pool connects again.
	EnquireLinkSec        int    `json:"enquire_link_sec,omitempty"`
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

	// FallbackOn lists the results of the HLR or HSS lookup of a map or
	// diameter pool on which a message goes to the route's next pool in the same
	// attempt (fallback.go). Empty: never.
	FallbackOn []string `json:"fallback_on,omitempty"`
}

// checkAgreed refuses a new or changed pool that does not say how fast it may
// send. The rate is part of every agreement with an operator, sending faster
// gets messages refused or the account blocked, and there is no value that
// suits all of them. Our own gateways (response_after_delivery) take what
// their window allows.
func (cfg *SouthboundPoolConfig) checkAgreed() error {
	if cfg.MaxTPS == nil && !cfg.ResponseAfterDelivery {
		return fmt.Errorf("pool %q: max_tps is required: the messages per second agreed with the operator, for all connections together (0 for no limit, for an SMSC of your own)", cfg.Name)
	}
	return nil
}

// maxTPS is the rate limit, 0 for none.
func (cfg *SouthboundPoolConfig) maxTPS() int {
	if cfg.MaxTPS == nil {
		return 0
	}
	return *cfg.MaxTPS
}

// validatePath checks the pool's delivery path and fallback_on.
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
	return cfg.validateFallback()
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

// The submit window per connection and the connections of a pool to somebody
// else's SMSC, when the setup does not say what was agreed: every operator and
// aggregator that publishes its limits allows one bind, and most a window of 10
// (docs/tuning.md). A pool with response_after_delivery, our own gateway, gets
// defaultDeliveryWindow.
const (
	defaultWindow      = 10
	defaultConnections = 1
)

// The seconds between two enquire_link. Vodafone Germany asks for 15, and
// OpenMarket drops a connection after 30 without a PDU (docs/tuning.md). Below
// the least it is load without a use; above the most a dead connection is found
// too late.
const (
	defaultEnquireLink = 15
	minEnquireLink     = 5
	maxEnquireLink     = 600
)

// poolRetryInterval is the wait between the attempts to connect a pool added
// with AddRetrying.
const poolRetryInterval = 5 * time.Second

// PoolManager manages the named next hops: SMPP pools (with a configuration)
// and the built-in ones. mu is never held while a pool connects or closes:
// every submit needs it.
type PoolManager struct {
	submitters map[string]Submitter // connected at least once
	configs    map[string]*SouthboundPoolConfig
	adding     map[string]bool         // names Add is connecting
	waiting    map[string]*waitingPool // in configs, not connected yet (AddRetrying)

	ctx     context.Context // ended by Close
	cancel  context.CancelFunc
	busy    sync.WaitGroup // connection attempts
	store   *MessageStore  // with the leases; nil: this instance has every pool for itself
	retry   time.Duration
	handler smpp.DeliverHandler
	logger  *zap.Logger
	mu      sync.RWMutex

	onAlert func(*smpp.Alert)
	// A next hop was added or replaced that can have slots messages in
	// progress (0: not known), or was removed.
	onPool func(name string, sub Submitter, slots int, pol *DeliveryPolicy)
	onGone func(name string)

	// policies of built-in next hops that are not SMPP pools (the 5G module).
	policies map[string]*DeliveryPolicy
}

// watch calls onPool for every next hop there is and for each one that is added
// or replaced later, and onGone for each one that is removed.
func (pm *PoolManager) watch(onPool func(string, Submitter, int, *DeliveryPolicy), onGone func(string)) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.onPool, pm.onGone = onPool, onGone
	for name, sub := range pm.submitters {
		slots, pol := 0, pm.policies[name]
		if w, ok := sub.(windowed); ok {
			_, slots = w.Window()
		}
		if cfg := pm.configs[name]; cfg != nil {
			pol = cfg.policy()
		}
		onPool(name, sub, slots, pol)
	}
}

// waitingPool is a pool that is tried again until it connects.
type waitingPool struct {
	cancel   context.CancelFunc // ends the attempts
	unstored bool               // it is stored when it connects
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
	pm := &PoolManager{
		submitters: make(map[string]Submitter),
		configs:    make(map[string]*SouthboundPoolConfig),
		adding:     make(map[string]bool),
		waiting:    make(map[string]*waitingPool),
		policies:   make(map[string]*DeliveryPolicy),
		handler:    handler,
		logger:     logger,
		retry:      poolRetryInterval,
	}
	pm.ctx, pm.cancel = context.WithCancel(context.Background())
	return pm
}

// errClosing: the gateway stops.
var errClosing = errors.New("the pool manager is closed")

// startAttempt counts a connection attempt in, for Close to wait for. The
// returned context ends with the manager. Hold pm.mu.
func (pm *PoolManager) startAttempt(ctx context.Context) (context.Context, func(), error) {
	if pm.ctx.Err() != nil {
		return nil, nil, errClosing
	}
	pm.busy.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(pm.ctx, cancel)
	return ctx, func() { stop(); cancel(); pm.busy.Done() }, nil
}

// Add creates and connects a new named southbound pool.
// Returns an error if the name is already taken or if all connections fail.
func (pm *PoolManager) Add(ctx context.Context, cfg *SouthboundPoolConfig) error {
	return pm.add(ctx, cfg, nil)
}

// add is Add; connected (may be nil) runs with pm.mu held just before the pool
// is registered.
func (pm *PoolManager) add(ctx context.Context, cfg *SouthboundPoolConfig, connected func()) error {
	ctx, done, err := pm.reserve(ctx, cfg.Name)
	if err != nil {
		return err
	}
	defer done()
	pool, sh, err := pm.connect(ctx, cfg)
	pm.mu.Lock()
	delete(pm.adding, cfg.Name)
	if err == nil && pm.ctx.Err() != nil {
		err = errClosing
	}
	if err == nil {
		if connected != nil {
			connected()
		}
		pm.register(cfg, pool, sh)
	}
	pm.mu.Unlock()
	if err != nil && pool != nil {
		pm.discard(pool, cfg.Name)
	}
	return err
}

// discard closes a pool that connected after its name was removed or changed.
func (pm *PoolManager) discard(pool *smpp.Pool, name string) {
	_ = pool.Close()
	if pm.GetConfig(name) == nil {
		pm.giveBack(name)
	}
}

// taken reports whether a next hop has the name: a pool, connected or not, or a
// submitter that is not a pool. Hold pm.mu.
func (pm *PoolManager) taken(name string) bool {
	return pm.submitters[name] != nil || pm.configs[name] != nil || pm.adding[name]
}

// reserve takes a name for a pool that Add connects.
func (pm *PoolManager) reserve(ctx context.Context, name string) (context.Context, func(), error) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if reservedPool(name) {
		return nil, nil, fmt.Errorf("pool name %q is reserved for a built-in next hop", name)
	}
	if pm.taken(name) {
		return nil, nil, fmt.Errorf("pool %q already exists", name)
	}
	ctx, done, err := pm.startAttempt(ctx)
	if err == nil {
		pm.adding[name] = true
	}
	return ctx, done, err
}

// AddRetrying adds a pool that is needed at start: one whose SMSC cannot be
// reached now is there, but down, and is tried again in the background until it
// connects, is replaced or removed, or ctx ends. connected (may be nil) runs
// when the pool connects, before it takes messages and before a later change of
// the pool; it must not call the PoolManager. up reports whether the pool is
// connected already; an error means that it cannot be added at all.
func (pm *PoolManager) AddRetrying(ctx context.Context, cfg *SouthboundPoolConfig, connected func()) (up bool, err error) {
	if err := cfg.validate(); err != nil {
		return false, err
	}
	cfg.setDefaults() // from here on others can read cfg
	err = pm.add(ctx, cfg, connected)
	if err == nil {
		return true, nil
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if reservedPool(cfg.Name) || pm.taken(cfg.Name) {
		return false, err
	}
	ctx, done, aerr := pm.startAttempt(ctx)
	if aerr != nil {
		return false, aerr
	}
	pm.logger.Warn("southbound pool not connected, trying again", zap.String("name", cfg.Name),
		zap.Duration("every", pm.retry), zap.Error(err))
	ctx, cancel := context.WithCancel(ctx)
	w := &waitingPool{cancel: cancel, unstored: connected != nil}
	pm.waiting[cfg.Name] = w
	pm.configs[cfg.Name] = cfg
	go func() {
		defer done()
		defer cancel()
		pm.keepTrying(ctx, cfg, w, connected)
	}()
	return false, nil
}

// keepTrying connects a waiting pool until it succeeds or ctx ends.
func (pm *PoolManager) keepTrying(ctx context.Context, cfg *SouthboundPoolConfig, w *waitingPool, connected func()) {
	t := time.NewTicker(pm.retry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pool, sh, err := pm.connect(ctx, cfg)
		if err != nil {
			continue // the pool logged why
		}
		pm.mu.Lock()
		ours := pm.waiting[cfg.Name] == w // not replaced or removed meanwhile
		if ours {
			if connected != nil {
				connected()
			}
			pm.register(cfg, pool, sh)
		}
		pm.mu.Unlock()
		if !ours {
			pm.discard(pool, cfg.Name)
		}
		return
	}
}

// Replace connects a pool with the new configuration of an existing pool
// and then swaps it in; the old pool is closed after the swap, which stops
// its reconnect loop. If the new pool cannot connect, the old one keeps
// running and the error is returned. If the pool was removed while the new
// one connected, the new one is closed and the pool stays removed.
func (pm *PoolManager) Replace(ctx context.Context, cfg *SouthboundPoolConfig) error {
	pm.mu.Lock()
	if _, ok := pm.configs[cfg.Name]; !ok {
		pm.mu.Unlock()
		return fmt.Errorf("pool %q not found", cfg.Name)
	}
	ctx, done, err := pm.startAttempt(ctx)
	pm.mu.Unlock()
	if err != nil {
		return err
	}
	defer done()
	pool, sh, err := pm.connect(ctx, cfg)
	if err != nil {
		return err
	}
	pm.mu.Lock()
	if _, ok := pm.configs[cfg.Name]; !ok {
		pm.mu.Unlock()
		pm.discard(pool, cfg.Name)
		return fmt.Errorf("pool %q not found", cfg.Name)
	}
	old := pm.submitters[cfg.Name]
	pm.register(cfg, pool, sh)
	pm.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	pm.logger.Info("southbound pool replaced", zap.String("name", cfg.Name))
	return nil
}

// validate checks the settings and fills in the defaults that depend on
// response_after_delivery.
func (cfg *SouthboundPoolConfig) validate() error {
	if cfg.Name == "" || cfg.Host == "" || cfg.Port <= 0 || cfg.Port > 65535 {
		return fmt.Errorf("pool needs a name, a host and a port")
	}
	switch cfg.BindMode {
	case "", "transceiver", "transmitter", "receiver":
	default:
		return fmt.Errorf("pool %q: bind_mode must be transceiver, transmitter or receiver", cfg.Name)
	}
	switch cfg.InterfaceVersion {
	case "", "3.4", "5.0":
	default:
		return fmt.Errorf("pool %q: interface_version must be 3.4 or 5.0", cfg.Name)
	}
	if cfg.MaxTPS != nil && *cfg.MaxTPS < 0 {
		return fmt.Errorf("pool %q: max_tps must be 0 (no limit) or more", cfg.Name)
	}
	if s := cfg.EnquireLinkSec; s != 0 && (s < minEnquireLink || s > maxEnquireLink) {
		return fmt.Errorf("pool %q: enquire_link_sec must be %d to %d", cfg.Name, minEnquireLink, maxEnquireLink)
	}
	if err := cfg.validateDelivery(); err != nil {
		return err
	}
	return cfg.validatePath()
}

// setDefaults fills in the number of connections, the window and the time
// between two enquire_link.
func (cfg *SouthboundPoolConfig) setDefaults() {
	if cfg.Connections <= 0 {
		cfg.Connections = defaultConnections
	}
	if cfg.WindowSize <= 0 {
		cfg.WindowSize = defaultWindow
	}
	if cfg.EnquireLinkSec == 0 {
		cfg.EnquireLinkSec = defaultEnquireLink
	}
}

// connect builds and connects the SMPP pool of a configuration.
func (pm *PoolManager) connect(ctx context.Context, cfg *SouthboundPoolConfig) (*smpp.Pool, *poolShare, error) {
	if err := cfg.validate(); err != nil {
		return nil, nil, err
	}
	cfg.setDefaults()
	pol := cfg.policy()
	password := cfg.Password
	if cfg.PasswordEnv != "" {
		if password = os.Getenv(cfg.PasswordEnv); password == "" {
			return nil, nil, fmt.Errorf("pool %q: environment variable %s is empty", cfg.Name, cfg.PasswordEnv)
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
		EnquireLinkSec:        cfg.EnquireLinkSec,
		TLSEnabled:            cfg.TLSEnabled,
		TLSInsecureSkipVerify: cfg.TLSInsecureSkipVerify,
		BindMode:              bindMode,
		InterfaceVersion:      ifVersion,
	}

	poolCfg := smpp.PoolConfig{
		Connections:      cfg.Connections,
		WindowSize:       cfg.WindowSize,
		MaxTPS:           cfg.maxTPS(),
		DeliverWorkers:   1000, // most wait for a commit, which many share
		DeliverQueueSize: 25000,
		// A place in the window is free again when its answer times out (30 s
		// unless set).
		SubmitTimeout: cmp.Or(timeout, 30*time.Second) + time.Minute,
	}

	pool := smpp.NewPool(smppCfg, poolCfg, pm.handler, pm.logger.Named(cfg.Name))
	sh, n, err := pm.share(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("connect pool %q: %w", cfg.Name, err)
	}
	sh.pool = pool
	if err := pool.ConnectShare(ctx, n); err != nil {
		if pm.GetConfig(cfg.Name) == nil || pm.isWaiting(cfg.Name) { // no connection of it is open
			pm.giveBack(cfg.Name)
		}
		return nil, nil, fmt.Errorf("connect pool %q: %w", cfg.Name, err)
	}
	return pool, sh, nil
}

func (pm *PoolManager) isWaiting(name string) bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.waiting[name] != nil
}

// register puts a connected pool under its name and ends the attempts to
// connect it, if it was waiting. Hold pm.mu.
func (pm *PoolManager) register(cfg *SouthboundPoolConfig, pool *smpp.Pool, sh *poolShare) {
	pm.stopWaiting(cfg.Name)
	pol := cfg.policy()
	sub := NewSMPPSubmitter(pool)
	sub.path, sub.fallbackOn, sub.share = cfg.Path, cfg.FallbackOn, sh
	pm.submitters[cfg.Name] = sub
	pm.configs[cfg.Name] = cfg
	if pm.onPool != nil {
		pm.onPool(cfg.Name, sub, cfg.Connections*cfg.WindowSize, pol)
	}
	pm.logger.Info("southbound pool added",
		zap.String("name", cfg.Name),
		zap.String("host", cfg.Host),
		zap.Int("port", cfg.Port),
		zap.Int("connections", cfg.Connections),
		zap.Int("window", cfg.WindowSize),
	)
}

// stopWaiting ends the attempts to connect a waiting pool. Hold pm.mu.
func (pm *PoolManager) stopWaiting(name string) {
	if w := pm.waiting[name]; w != nil {
		w.cancel()
		delete(pm.waiting, name)
	}
}

// AddSubmitter registers a Submitter that is not an SMPP pool, such as the
// device gateway under DevicePoolName.
func (pm *PoolManager) AddSubmitter(name string, sub Submitter) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.taken(name) {
		return fmt.Errorf("pool %q already exists", name)
	}
	pm.submitters[name] = sub
	if pm.onPool != nil {
		pm.onPool(name, sub, 0, nil)
	}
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
	if pm.taken(name) {
		return fmt.Errorf("pool %q already exists", name)
	}
	pm.submitters[name] = sub
	pm.policies[name] = pol
	if pm.onPool != nil {
		pm.onPool(name, sub, slots, pol)
	}
	pm.logger.Info("submitter added", zap.String("name", name), zap.Int("slots", slots))
	return nil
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
	if reservedPool(name) {
		return fmt.Errorf("pool %q is a built-in next hop and cannot be removed", name)
	}
	pm.mu.Lock()
	sub := pm.submitters[name]
	if sub == nil && pm.waiting[name] == nil {
		pm.mu.Unlock()
		return fmt.Errorf("pool %q not found", name)
	}
	pm.stopWaiting(name)
	delete(pm.submitters, name)
	delete(pm.configs, name)
	if pm.onGone != nil {
		pm.onGone(name)
	}
	pm.mu.Unlock()
	if sub != nil {
		_ = sub.Close()
	}
	pm.giveBack(name)
	pm.logger.Info("southbound pool removed", zap.String("name", name))
	return nil
}

// Health returns the health status of a named pool. If the pool
// does not exist, it returns an unhealthy PoolHealth.
func (pm *PoolManager) Health(name string) PoolHealth {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	sub, ok := pm.submitters[name]
	if !ok {
		return PoolHealth{Name: name}
	}
	return PoolHealth{Name: name, ActiveConnections: sub.ActiveConnections(), Healthy: sub.IsHealthy()}
}

// AllHealth returns the health status of every managed pool; one that is not
// connected yet is unhealthy.
func (pm *PoolManager) AllHealth() []PoolHealth {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	result := make([]PoolHealth, 0, len(pm.submitters)+len(pm.waiting))
	for name := range pm.waiting {
		result = append(result, PoolHealth{Name: name})
	}
	for name, sub := range pm.submitters {
		result = append(result, PoolHealth{Name: name, ActiveConnections: sub.ActiveConnections(), Healthy: sub.IsHealthy()})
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
	MaxTPS            *int   `json:"max_tps,omitempty"`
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

	names := pm.names()
	result := make([]PoolListEntry, 0, len(names))

	for _, name := range names {
		entry := PoolListEntry{Name: name}
		if sub := pm.submitters[name]; sub != nil {
			entry.ActiveConnections, entry.Healthy = sub.ActiveConnections(), sub.IsHealthy()
		}
		if cfg := pm.configs[name]; cfg != nil {
			entry.Host = cfg.Host
			entry.Port = cfg.Port
			entry.SystemID = cfg.SystemID
			entry.Connections = cfg.Connections
			entry.WindowSize = cfg.WindowSize
			entry.MaxTPS = cfg.MaxTPS
			entry.BindMode = cfg.BindMode
			entry.InterfaceVersion = cfg.InterfaceVersion
			entry.Path = cfg.Path
		} else {
			// A built-in next hop has the connections that are there, e.g. the
			// handsets of the device gateway.
			entry.Connections = entry.ActiveConnections
		}
		result = append(result, entry)
	}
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

// Names returns the names of all managed pools, also of those not connected
// yet, sorted.
func (pm *PoolManager) Names() []string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.names()
}

func (pm *PoolManager) names() []string {
	names := make([]string, 0, len(pm.submitters)+len(pm.waiting))
	names = slices.AppendSeq(names, maps.Keys(pm.submitters))
	names = slices.AppendSeq(names, maps.Keys(pm.waiting))
	slices.Sort(names)
	return names
}

// Close shuts down all managed pools, ends the attempts to connect others and
// waits for them. No pool can be added afterwards.
func (pm *PoolManager) Close() {
	pm.mu.Lock()
	pm.cancel()
	subs := maps.Clone(pm.submitters)
	clear(pm.submitters)
	clear(pm.configs)
	clear(pm.waiting)
	clear(pm.policies)
	pm.mu.Unlock()

	for name, sub := range subs {
		_ = sub.Close()
		pm.logger.Info("southbound pool closed", zap.String("name", name))
	}
	pm.busy.Wait()
}
