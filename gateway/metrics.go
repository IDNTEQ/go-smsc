package gateway

import "github.com/prometheus/client_golang/prometheus"

// Metrics holds all Prometheus metrics for the SMSC Gateway.
type Metrics struct {
	NorthboundConnections prometheus.Gauge
	SubmitTotal           *prometheus.CounterVec
	DLRTotal              *prometheus.CounterVec
	MOTotal               *prometheus.CounterVec
	AffinityTableSize     prometheus.Gauge
	CorrelationTableSize  prometheus.Gauge
	StoreMessages         prometheus.Gauge
	DatabaseUp            prometheus.Gauge
	RetryQueueSize        prometheus.Gauge
	SubmitLatency         prometheus.Histogram
	DeliverLatency        prometheus.Histogram
	ThrottledTotal        prometheus.Counter
	FilteredTotal         *prometheus.CounterVec // labels: filter (number, sender, keyword)
	SyntheticDLRTotal     prometheus.Counter
	DLRHeldTotal          prometheus.Counter
	SubmitRetryTotal      prometheus.Counter
	AlertTotal            *prometheus.CounterVec // labels: result (released, nothing_held)

	// REST API callbacks
	CallbackTotal    *prometheus.CounterVec // labels: status (success, retry, failed)
	CallbacksWaiting prometheus.Gauge

	// Routing
	RouteResolutions *prometheus.CounterVec // labels: type (mt, mo), result (mt: routed, no_route, pool_down; mo: routed, fallback)
	// HeldRouteChanged counts attempts of messages held by a delivery policy
	// whose route no longer leads to a pool with one. Label: route_now
	// (pool_without_policy, pool_down, no_route).
	HeldRouteChanged *prometheus.CounterVec
	// PathFallback counts messages a pool did not serve or take that went to the next
	// pool of the route in the same attempt. Labels: from, to (pools), reason.
	PathFallback *prometheus.CounterVec

	// Pools
	PoolHealthGauge *prometheus.GaugeVec // labels: pool_name

	// Admin
	AdminLoginTotal *prometheus.CounterVec // labels: status (success, failed)

	// Northbound binds refused: reason auth (failed authentication) or
	// limited (the address had too many failed binds, GW_BIND_FAIL_LIMIT).
	BindRefused *prometheus.CounterVec

	// Device gateway
	DevicesConnected   prometheus.Gauge
	DeviceMTTotal      *prometheus.CounterVec // labels: outcome
	DeviceMOTotal      *prometheus.CounterVec // labels: outcome
	DeviceBIPBytes     *prometheus.CounterVec // labels: direction (up = device to target, down)
	DeviceAuthFailures prometheus.Counter

	// Stage metrics of the message chain (stage.go)
	Stage *StageMetrics
}

// NewMetrics creates and registers all gateway metrics. instance names this
// gateway in the stage metrics.
func NewMetrics(instance string) *Metrics {
	m := &Metrics{
		NorthboundConnections: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_northbound_connections",
			Help: "Number of active engine SMPP connections",
		}),
		SubmitTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_submit_total",
			Help: "Total submit_sm messages forwarded",
		}, []string{"status"}),
		DLRTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_dlr_total",
			Help: "Total DLR deliver_sm messages received",
		}, []string{"status", "routed"}),
		MOTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_mo_total",
			Help: "Total MO deliver_sm messages received",
		}, []string{"routed"}),
		AffinityTableSize: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_affinity_table_size",
			Help: "Number of MSISDN affinity entries",
		}),
		CorrelationTableSize: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_correlation_table_size",
			Help: "Number of pending SMPP correlations",
		}),
		DatabaseUp: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_database_up",
			Help: "1 while PostgreSQL takes writes, 0 while it does not",
		}),
		StoreMessages: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_store_messages",
			Help: "Number of messages without a result in the store",
		}),
		RetryQueueSize: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_retry_queue_size",
			Help: "Number of messages pending retry",
		}),
		SubmitLatency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "smscgw_submit_latency_seconds",
			Help:    "End-to-end submit_sm latency through gateway",
			Buckets: []float64{0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1.0},
		}),
		DeliverLatency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "smscgw_deliver_latency_seconds",
			Help:    "DLR/MO routing latency",
			Buckets: []float64{0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1.0},
		}),
		ThrottledTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "smscgw_throttled_total",
			Help: "Total submit_sm messages throttled by rate limiter",
		}),
		FilteredTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_filtered_total",
			Help: "Submits refused by a filter: a blocked number, a sender ID rule or a keyword rule",
		}, []string{"filter"}),
		SyntheticDLRTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "smscgw_synthetic_dlr_total",
			Help: "Total receipts that the gateway made itself",
		}),
		DLRHeldTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "smscgw_dlr_held_total",
			Help: "DLRs that arrived before their submit's SMSC message id was stored, held until it was",
		}),
		SubmitRetryTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "smscgw_submit_retry_total",
			Help: "Total southbound submit retries attempted",
		}),
		AlertTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_alert_total",
			Help: "Alerts that a handset is back, by whether messages were held for it",
		}, []string{"result"}),
		CallbacksWaiting: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_callbacks_waiting",
			Help: "HTTP callbacks that their target has not taken yet",
		}),
		CallbackTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_callback_total",
			Help: "Total DLR/MO callback delivery attempts",
		}, []string{"status"}),
		RouteResolutions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_route_resolutions_total",
			Help: "Total route table resolution outcomes",
		}, []string{"type", "result"}),
		HeldRouteChanged: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_held_route_changed_total",
			Help: "Attempts of messages held by a delivery policy whose route now leads to a pool without one, to no connected pool, or that no route matches",
		}, []string{"route_now"}),
		PathFallback: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_path_fallback_total",
			Help: "Messages a pool did not serve (e.g. the 5G module for a subscriber without 5G registration) or did not take (not connected, stopping) that went to the next pool of their route",
		}, []string{"from", "to", "reason"}),
		PoolHealthGauge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "smscgw_pool_healthy",
			Help: "Whether a southbound pool is healthy (1) or not (0)",
		}, []string{"pool_name"}),
		AdminLoginTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_admin_login_total",
			Help: "Total admin login attempts",
		}, []string{"status"}),
		BindRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_bind_refused_total",
			Help: "Northbound binds refused: reason auth (failed authentication) or limited (too many failed binds from the address)",
		}, []string{"reason"}),
		DevicesConnected: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smscgw_devices_connected",
			Help: "Number of connected handset devices",
		}),
		DeviceMTTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_device_mt_total",
			Help: "Device MTs by outcome (delivered, failed, timeout, offline, queue_full, no_device, refused)",
		}, []string{"outcome"}),
		DeviceMOTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_device_mo_total",
			Help: "Device MOs by outcome (forwarded, malformed, rate_limited, refused)",
		}, []string{"outcome"}),
		DeviceBIPBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smscgw_device_bip_bytes_total",
			Help: "Bytes carried by device BIP tunnels (up: device to target, down: target to device)",
		}, []string{"direction"}),
		DeviceAuthFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "smscgw_device_auth_failures_total",
			Help: "Failed device authentications",
		}),
		Stage: newStageMetrics(instance),
	}

	prometheus.MustRegister(
		m.NorthboundConnections,
		m.SubmitTotal,
		m.DLRTotal,
		m.MOTotal,
		m.AffinityTableSize,
		m.CorrelationTableSize,
		m.StoreMessages,
		m.DatabaseUp,
		m.RetryQueueSize,
		m.SubmitLatency,
		m.DeliverLatency,
		m.ThrottledTotal,
		m.FilteredTotal,
		m.SyntheticDLRTotal,
		m.DLRHeldTotal,
		m.SubmitRetryTotal,
		m.AlertTotal,
		m.CallbackTotal,
		m.CallbacksWaiting,
		m.RouteResolutions,
		m.HeldRouteChanged,
		m.PathFallback,
		m.PoolHealthGauge,
		m.AdminLoginTotal,
		m.BindRefused,
		m.DevicesConnected,
		m.DeviceMTTotal,
		m.DeviceMOTotal,
		m.DeviceBIPBytes,
		m.DeviceAuthFailures,
	)
	m.Stage.register(prometheus.DefaultRegisterer)

	return m
}
