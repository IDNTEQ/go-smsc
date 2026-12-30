package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
)

// correlation tracks a submitted message for DLR routing.
// The gateway generates its own message ID (gwMsgID) which is returned to
// the engine immediately. When the downstream SMSC responds with its own
// message ID (smscMsgID), we store the mapping so DLRs can be translated.
type correlation struct {
	GwMsgID     string // Gateway-generated message ID (sent to engine)
	NorthConnID string // Which engine submitted this
	MSISDN      string // Destination MSISDN (for affinity)
	SubmittedAt time.Time
}

// Router is the core routing component of the SMSC Gateway.
//
// Submit flow (store-and-forward):
//  1. Engine sends submit_sm
//  2. Gateway immediately ACKs with gateway-generated message ID
//  3. Gateway asynchronously forwards to downstream SMSC
//  4. When SMSC responds, gateway stores smscMsgID→gwMsgID mapping
//
// DLR flow:
//  1. Downstream SMSC sends deliver_sm with DLR containing smscMsgID
//  2. Gateway translates smscMsgID→gwMsgID
//  3. Gateway forwards deliver_sm to engine with gwMsgID in receipt
//  4. Engine gets deliver_sm with the same message ID it received in submit_sm_resp
//
// MO flow:
//  1. Downstream SMSC sends deliver_sm (MO)
//  2. Gateway looks up MSISDN affinity → connID
//  3. Gateway forwards deliver_sm to that engine
//
// Reconnect grace:
//
//	When a target engine is disconnected, the gateway buffers DLR/MO for
//	a configurable grace period (default 60s) to allow the engine to
//	reconnect with the same system_id (preserving all affinity mappings).
//	Only after the grace period expires does it fall back to round-robin.
//
// forwardTask represents a submit forwarding job for the worker pool.
type forwardTask struct {
	conn *Connection // nil for a message from the REST API or the store
	msg  *PendingSubmit
}

type Router struct {
	deliveryState
	rejected        *rejectedSubmits // permanent refusals waiting for the SMSC's failure receipt
	server          *Server
	poolManager     *PoolManager
	mtRoutes        *MTRouteTable
	moRoutes        *MORouteTable
	routeConfig     *RouteConfigStore
	msisdnAffinity  *ShardMap[string]       // MSISDN → northbound connID
	smscCorrelation *ShardMap[*correlation] // downstream smscMsgID → correlation
	gwCorrelation   *ShardMap[*correlation] // gwMsgID → correlation (for cleanup)
	store           *MessageStore
	metrics         *Metrics
	logger          *zap.Logger
	msgSeq          atomic.Uint64 // for generating unique gateway message IDs
	reconnectGrace  time.Duration // how long to wait for engine reconnect

	// How long a permanently refused submit waits for the SMSC failure receipt.
	rejectReceiptWait time.Duration

	// Receipts that came before their submit's SMSC id was stored.
	early            *earlyReceipts
	earlyReceiptWait time.Duration
	releasing        chan struct{} // a slot per released receipt on its way north

	// Bounded worker pool for southbound forwarding.
	forwardCh chan forwardTask

	// Rate limiting: max submits per second per connection (0 = unlimited).
	rateLimitTPS int

	// Southbound submit retry config.
	maxSubmitRetries int
	submitRetryDelay time.Duration // wait before a failed submit is sent again

	// Drain limit per tick.
	retryDrainLimit int

	// Blocked numbers, sender ID and keyword rules (filters.go).
	filters *Filters

	// The gateway's settings and the CDRs written from the message log.
	settings *SettingsStore
	cdrs     *CDRLog

	// Where HTTP callbacks may go, and the client that sends them.
	callbacks      *CallbackPolicy
	callbackClient *http.Client

	// Atomic activity counters for the admin dashboard (read-side).
	// These are incremented alongside the Prometheus counters which are
	// write-only from the client_golang perspective.
	totalSubmits   atomic.Int64
	totalDLRs      atomic.Int64
	totalMO        atomic.Int64
	totalForwarded atomic.Int64
	totalThrottled atomic.Int64
}

// NewRouter creates a router instance. The server and the pools are set after
// construction via SetServer and SetPoolManager to break circular deps.
func NewRouter(store *MessageStore, metrics *Metrics, cfg Config, logger *zap.Logger) *Router {
	queueSize := cfg.ForwardQueueSize
	if queueSize <= 0 {
		queueSize = 10000
	}

	r := &Router{
		msisdnAffinity:    NewShardMap[string](),
		smscCorrelation:   NewShardMap[*correlation](),
		gwCorrelation:     NewShardMap[*correlation](),
		mtRoutes:          NewMTRouteTable(),
		moRoutes:          NewMORouteTable(),
		store:             store,
		metrics:           metrics,
		logger:            logger,
		reconnectGrace:    time.Duration(cfg.ReconnectGraceSec) * time.Second,
		rejectReceiptWait: time.Duration(cfg.RejectReceiptWaitMs) * time.Millisecond,
		rejected:          newRejectedSubmits(),
		early:             newEarlyReceipts(),
		releasing:         make(chan struct{}, maxReleasing),
		earlyReceiptWait:  time.Duration(cfg.EarlyReceiptWaitMs) * time.Millisecond,
		rateLimitTPS:      cfg.RateLimitTPS,
		maxSubmitRetries:  cfg.MaxSubmitRetries,
		forwardCh:         make(chan forwardTask, queueSize),
		retryDrainLimit:   cfg.RetryDrainLimit,
		submitRetryDelay:  cfg.SubmitRetryInterval,
	}
	if r.retryDrainLimit <= 0 {
		r.retryDrainLimit = 200
	}
	pol, err := NewCallbackPolicy(cfg.CallbackAllow)
	if err != nil {
		// Config.Validate refuses this at start; an embedder gets the default.
		logger.Error("GW_CALLBACK_ALLOW ignored", zap.Error(err))
		pol, _ = NewCallbackPolicy(nil)
	}
	r.callbacks, r.callbackClient = pol, pol.Client(10*time.Second)
	metrics.Stage.setFill(r.stageFill)
	if r.earlyReceiptWait <= 0 {
		r.earlyReceiptWait = 5 * time.Second
	}

	// Messages can wait for days in the store, so their ids must not come
	// again after a restart.
	r.msgSeq.Store(uint64(time.Now().UnixMicro()))

	return r
}

// SetFilters sets the filters every submit passes (filters.go).
func (r *Router) SetFilters(f *Filters) { r.filters = f }

// Filters returns the router's filters.
func (r *Router) Filters() *Filters { return r.filters }

// SetSettings sets the gateway's settings and starts writing CDRs from the
// message log (cdr.go).
func (r *Router) SetSettings(s *SettingsStore) {
	r.settings = s
	r.cdrs = NewCDRLog(r.store, s, r.accountCost)
	if r.store != nil {
		r.store.SetLogHook(r.cdrs.observe)
	}
}

// accountCost is the cost_per_sms of an ESME account, 0 for none.
func (r *Router) accountCost(account string) float64 {
	if r.server == nil || r.server.accounts == nil {
		return 0
	}
	cfg, err := r.server.accounts.Get(account)
	if err != nil || cfg == nil {
		return 0
	}
	return cfg.CostPerSMS
}

// refuse answers a submit the gateway does not accept: the message log (and
// so the CDRs) get it as rejected with reason, the client gets status.
func (r *Router) refuse(c *Connection, connID string, seqNum, status uint32, sourceAddr, destAddr, reason string) {
	if r.store != nil {
		_ = r.store.LogMessage(&MessageLogEntry{
			GwMsgID:    fmt.Sprintf("rejected-%d", r.msgSeq.Add(1)),
			ConnID:     connID,
			SourceAddr: sourceAddr,
			DestAddr:   destAddr,
			Status:     "rejected",
			Reason:     reason,
		})
	}
	if c != nil {
		_ = c.SendSubmitSMResp(seqNum, status, "")
	}
}

// SetServer sets the northbound server.
func (r *Router) SetServer(s *Server) {
	r.server = s
}

// SetPoolManager sets the next hops the MT routes choose from.
func (r *Router) SetPoolManager(pm *PoolManager) {
	r.poolManager = pm
	pm.onAlert = r.HandleAlert
	pm.onPool = func(slots int, pol *DeliveryPolicy) {
		r.addForwardWorkers(slots)
		if pol != nil {
			r.early.allowSubmitTime(pol.Timeout)
		}
	}
}

// SetMTRoutes adds MT routes to the route table.
func (r *Router) SetMTRoutes(routes []*MTRoute) {
	if r.mtRoutes == nil {
		r.mtRoutes = NewMTRouteTable()
	}
	for _, route := range routes {
		r.mtRoutes.AddRoute(route)
	}
}

// SetMORoutes adds MO routes to the route table.
func (r *Router) SetMORoutes(routes []*MORoute) {
	if r.moRoutes == nil {
		r.moRoutes = NewMORouteTable()
	}
	for _, route := range routes {
		r.moRoutes.AddRoute(route)
	}
}

// SetRouteConfig sets the route configuration store.
func (r *Router) SetRouteConfig(rc *RouteConfigStore) {
	r.routeConfig = rc
}

// StartForwardWorkers launches a fixed pool of goroutines that consume from
// the forwarding channel, replacing the previous unbounded per-submit goroutine.
func (r *Router) StartForwardWorkers(n int) {
	if n <= 0 {
		n = 64
	}
	for i := 0; i < n; i++ {
		go r.forwardWorker()
	}
}

func (r *Router) forwardWorker() {
	for task := range r.forwardCh {
		// When the gateway stops, what is left in the queue stays recorded as
		// active and RecoverDeliveries takes it up.
		if r.beginDelivery() {
			switch {
			case r.parkPaused(task.msg):
			case task.msg.RetryCount == 0:
				r.forwardSubmitRaw(task.msg)
			default:
				r.retrySubmit(task.msg)
			}
			r.deliveries.Done()
		}
		if task.conn != nil {
			task.conn.InFlightAdd(-1)
		}
	}
}

// parkPaused puts a message back into the store when its account was paused
// after the message left it or the client; it returns whether it did.
func (r *Router) parkPaused(p *PendingSubmit) bool {
	if r.store == nil || !r.store.Paused(p.ConnID) {
		return false
	}
	if err := r.store.EnqueueSubmitRetry(p); err != nil {
		// Still recorded as active: RecoverDeliveries takes it up.
		r.logger.Error("cannot put a message of a paused account back", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
	}
	return true
}

// nextMsgID generates a unique gateway message ID.
func (r *Router) nextMsgID() string {
	return fmt.Sprintf("GW-%d", r.msgSeq.Add(1))
}

// HandleSubmit is called when an engine sends submit_sm.
// It checks the account's address rules, the filters and the rate limit,
// then immediately ACKs the engine
// with a gateway-generated message ID, and asynchronously forwards the raw
// submit_sm body byte-for-byte to the downstream SMSC via SubmitRaw.
//
// The gateway only parses the minimum needed for routing (source/dest addresses)
// and never rebuilds the PDU body — all fields (TON/NPI, ESM class, protocol ID,
// data coding, TLVs, short_message vs message_payload) are preserved unchanged.
func (r *Router) HandleSubmit(connID string, seqNum uint32, body []byte) {
	r.handleSubmit(r.server.GetConnection(connID), connID, seqNum, body)
}

// handleSubmit is HandleSubmit for the session c, which gets the answer.
func (r *Router) handleSubmit(c *Connection, connID string, seqNum uint32, body []byte) {
	start := time.Now()

	// Lightweight parse: only extract addresses for routing/affinity.
	sourceAddr, destAddr := ParseSubmitSMAddresses(body)

	// Source address enforcement based on client config.
	if c != nil && c.ConnConfig() != nil {
		cfg := c.ConnConfig()
		switch cfg.SourceAddrMode {
		case SourceAddrModeOverride:
			// Always replace source with forced address.
			if cfg.ForceSourceAddr != "" {
				body = RewriteSubmitSMSource(body, cfg.ForceSourceAddr, cfg.ForceSourceTON, cfg.ForceSourceNPI)
				sourceAddr = cfg.ForceSourceAddr
			}
		case SourceAddrModeDefault:
			// Fill in default only when client sends empty source.
			if sourceAddr == "" && cfg.DefaultSourceAddr != "" {
				body = RewriteSubmitSMSource(body, cfg.DefaultSourceAddr, cfg.DefaultSourceTON, cfg.DefaultSourceNPI)
				sourceAddr = cfg.DefaultSourceAddr
			}
		case SourceAddrModeWhitelist:
			// Reject if source not in allowed list.
			if len(cfg.AllowedSourceAddrs) > 0 {
				allowed := false
				for _, a := range cfg.AllowedSourceAddrs {
					if a == sourceAddr {
						allowed = true
						break
					}
				}
				if !allowed {
					r.metrics.Stage.count(stageRejected)
					r.logger.Debug("submit blocked by source address whitelist",
						zap.String("conn_id", connID),
						zap.String("source", sourceAddr),
					)
					r.refuse(c, connID, seqNum, smpp.StatusSubmitFail, sourceAddr, destAddr, "source address not allowed for the account")
					return
				}
			}
		}
		// SourceAddrModePassthrough (default): do nothing, forward as-is.
	}

	// Blocked numbers, sender ID and keyword rules.
	if hit := r.filters.Check(connID, sourceAddr, destAddr, func() (string, bool) { return SubmitText(body) }); hit != nil {
		r.logger.Debug("submit blocked by a filter",
			zap.String("conn_id", connID),
			zap.String("filter", hit.Filter),
			zap.String("dest", destAddr),
		)
		r.metrics.FilteredTotal.WithLabelValues(hit.Filter).Inc()
		r.metrics.Stage.count(stageRejected)
		r.refuse(c, connID, seqNum, hit.SMPPStatus(), sourceAddr, destAddr, hit.Reason())
		return
	}

	// Per-connection prefix filtering.
	// Strip leading '+' from destination for matching — MSISDNs may use
	// E.164 format (+27821234567) while prefixes are digits-only (27).
	if c != nil && c.ConnConfig() != nil && len(c.ConnConfig().AllowedPrefixes) > 0 {
		normalizedDest := strings.TrimPrefix(destAddr, "+")
		allowed := false
		for _, prefix := range c.ConnConfig().AllowedPrefixes {
			if strings.HasPrefix(normalizedDest, prefix) {
				allowed = true
				break
			}
		}
		if !allowed {
			r.metrics.Stage.count(stageRejected)
			r.logger.Debug("submit blocked by prefix filter",
				zap.String("conn_id", connID),
				zap.String("dest", destAddr),
			)
			r.refuse(c, connID, seqNum, smpp.StatusSubmitFail, sourceAddr, destAddr, "destination not allowed for the account")
			return
		}
	}

	// Check the client's rate limit, over all its sessions: MaxTPS if set,
	// otherwise fall back to global rateLimitTPS.
	effectiveTPS := r.rateLimitTPS
	if c != nil && c.ConnConfig() != nil && c.ConnConfig().MaxTPS > 0 {
		effectiveTPS = c.ConnConfig().MaxTPS
	}
	if c != nil && effectiveTPS > 0 {
		if !r.server.takeTPS(connID, effectiveTPS, time.Now()) {
			r.logger.Debug("submit throttled",
				zap.String("conn_id", connID),
				zap.Int("limit", effectiveTPS),
			)
			r.metrics.ThrottledTotal.Inc()
			r.metrics.Stage.count(stageThrottled)
			r.totalThrottled.Add(1)
			r.refuse(c, connID, seqNum, smpp.StatusThrottled, sourceAddr, destAddr, "throttled")
			return
		}
	}
	if c != nil {
		c.RecordSubmit()
	}

	// Update MSISDN → connID affinity.
	if destAddr != "" {
		r.msisdnAffinity.Set(destAddr, connID)
	}

	// Generate gateway message ID.
	gwMsgID := r.nextMsgID()

	// What is acknowledged must survive a crash, so it is stored first.
	msg := &PendingSubmit{GwMsgID: gwMsgID, ConnID: connID, MSISDN: destAddr, SourceAddr: sourceAddr, RawBody: body, EnqueuedAt: start}
	if err := r.recordDelivery(msg); err != nil {
		r.metrics.SubmitTotal.WithLabelValues("store_error").Inc()
		r.metrics.Stage.count(stageFailed)
		if c != nil {
			_ = c.SendSubmitSMResp(seqNum, smpp.StatusSysErr, "")
		}
		return
	}

	// Immediately ACK the engine — store-and-forward pattern.
	if c != nil {
		_ = c.SendSubmitSMResp(seqNum, smpp.StatusOK, gwMsgID)
	}

	r.metrics.SubmitTotal.WithLabelValues("accepted").Inc()
	r.totalSubmits.Add(1)
	r.metrics.SubmitLatency.Observe(time.Since(start).Seconds())

	// Store the correlation with gateway message ID.
	corr := &correlation{
		GwMsgID:     gwMsgID,
		NorthConnID: connID,
		MSISDN:      destAddr,
		SubmittedAt: time.Now(),
	}
	r.gwCorrelation.Set(gwMsgID, corr)

	// Log message as accepted.
	if r.store != nil {
		_ = r.store.LogMessage(&MessageLogEntry{
			GwMsgID:    gwMsgID,
			ConnID:     connID,
			SourceAddr: sourceAddr,
			DestAddr:   destAddr,
			Status:     "accepted",
		})
	}

	// Enqueue to bounded worker pool for southbound forwarding.
	// The *Connection pointer is captured now so in-flight decrement targets
	// the correct connection even if the engine reconnects.
	if c != nil {
		c.InFlightAdd(1)
	}
	r.enqueueForward(forwardTask{conn: c, msg: msg})
}

// enqueueForward hands an accepted message to the forward workers. If their
// queue is full, the message waits in the store and RunSubmitRetryLoop brings
// it back as soon as there is room.
func (r *Router) enqueueForward(t forwardTask) {
	// A paused account's messages wait in the store until it is resumed.
	if r.store == nil || !r.store.Paused(t.msg.ConnID) {
		select {
		case r.forwardCh <- t:
			return
		default:
		}
	}
	if t.conn != nil {
		t.conn.InFlightAdd(-1)
	}
	if r.store != nil {
		err := r.store.EnqueueSubmitRetry(t.msg)
		if err == nil {
			return
		}
		r.logger.Error("cannot store a message that waits for the forward queue", zap.String("gw_msg_id", t.msg.GwMsgID), zap.Error(err))
	}
	r.metrics.Stage.count(stageFailed)
	r.sendUndelivered(t.msg, "the forward queue is full and the message could not be stored")
}

// forwardSubmitRaw sends the raw submit_sm body byte-for-byte to the downstream
// SMSC and stores the smscMsgID→gwMsgID mapping for DLR translation.
// No PDU parsing or rebuilding — the body passes through unchanged.
func (r *Router) forwardSubmitRaw(p *PendingSubmit) {
	p.tried = nil
	sub, pol, why := r.resolveSouth(p)
	if why == nil {
		r.metrics.RouteResolutions.WithLabelValues("mt", "routed").Inc()
	}
	if pol != nil {
		r.sendHeld(sub, pol, p, why)
		return
	}
	if sub == nil {
		r.metrics.SubmitTotal.WithLabelValues("forward_error").Inc()
		r.metrics.Stage.count(stageFailed)
		r.retryOrFail(p, why.reason, false)
		return
	}
	r.forwardPlain(sub, p)
}

// forwardPlain sends a submit to a pool without a delivery policy: its SMSC
// accepts it and reports the delivery in a receipt.
func (r *Router) forwardPlain(sub Submitter, p *PendingSubmit) {
	gwMsgID, connID, destAddr, sourceAddr, rawBody := p.GwMsgID, p.ConnID, p.MSISDN, p.SourceAddr, p.RawBody
	defer r.handing(p)()
	resp, path, release, err := r.submitSouth(sub, destAddr, rawBody)
	defer release()
	bp := r.metrics.Stage.attempt(resp, err, false, path)
	if err != nil {
		r.logger.Warn("southbound submit failed",
			zap.String("conn_id", connID),
			zap.String("gw_msg_id", gwMsgID),
			zap.String("dest", destAddr),
			zap.Error(err),
		)
		r.metrics.SubmitTotal.WithLabelValues("forward_error").Inc()
		r.retryOrFail(p, err.Error(), false)
		return
	}

	if resp.Error != nil {
		r.logger.Warn("southbound submit rejected",
			zap.String("conn_id", connID),
			zap.String("gw_msg_id", gwMsgID),
			zap.String("dest", destAddr),
			zap.Error(resp.Error),
		)
		r.metrics.SubmitTotal.WithLabelValues("forward_rejected").Inc()
		if se, ok := resp.Error.(*smpp.StatusError); ok && !se.Transient() {
			r.awaitRejectReceipt(gwMsgID, connID, destAddr, sourceAddr, se.Status)
			return
		}
		r.retryOrFail(p, resp.Error.Error(), bp)
		return
	}

	corr, ok := r.gwCorrelation.Get(gwMsgID)
	if !ok {
		corr = &correlation{
			GwMsgID:     gwMsgID,
			NorthConnID: connID,
			MSISDN:      destAddr,
			SubmittedAt: time.Now(),
		}
	}
	r.forwarded(corr, resp.MessageID, p)
}

// forwarded records a submit p the SMSC accepted: the Pebble record keyed by
// the SMSC id (replacing the one of an active delivery), the REST status and the message log. Only then is the SMSC id ->
// gateway id correlation published, so a receipt that follows at once finds
// everything in place; a receipt that came even earlier is routed now.
func (r *Router) forwarded(corr *correlation, smscMsgID string, p *PendingSubmit) {
	if r.store != nil {
		_ = r.store.StoreSubmit(&SubmitRecord{
			GwMsgID:     corr.GwMsgID,
			SmscMsgID:   smscMsgID,
			NorthConnID: corr.NorthConnID,
			MSISDN:      corr.MSISDN,
			SourceAddr:  p.SourceAddr,
			Payload:     p.RawBody,
			SubmittedAt: corr.SubmittedAt,
		})
		r.store.EndDelivery(corr.GwMsgID)

		// Update durable status for REST query.
		if corr.NorthConnID == "rest-api" {
			_ = r.store.UpdateMessageStatus(corr.GwMsgID, func(st *MessageStatus) {
				st.Status = "forwarded"
				st.SmscMsgID = smscMsgID
			})
		}

		_ = r.store.UpdateMessageLog(corr.GwMsgID, func(e *MessageLogEntry) {
			e.Status = "forwarded"
			e.SmscMsgID = smscMsgID
			e.Route, e.Pool = p.Route, p.Pool
		})
	}

	r.metrics.SubmitTotal.WithLabelValues("forwarded").Inc()
	r.totalForwarded.Add(1)

	r.logger.Info("submit forwarded",
		zap.String("conn_id", corr.NorthConnID),
		zap.String("gw_msg_id", corr.GwMsgID),
		zap.String("smsc_msg_id", smscMsgID),
		zap.String("dest", corr.MSISDN),
	)

	r.correlate(smscMsgID, corr)
}

// errNoServer: a receipt or MO came before SetServer. The SMSC gets a NACK
// and sends it again.
var errNoServer = errors.New("router has no northbound server yet")

// HandleDeliver is the DeliverHandler for the southbound SMPP pool.
// Called when the downstream SMSC sends deliver_sm (DLR or MO).
// Returns nil to ACK the downstream SMSC immediately.
//
// The PDU goes north unchanged (protocol_id, data_coding, esm_class and every
// TLV, e.g. an SMS-DELIVER-REPORT in a vendor TLV of a receipt). The only
// change is the message id in a receipt, from the SMSC's id to the gateway's.
//
// SetServer must come before the first pool connects; until then every
// deliver_sm is refused.
func (r *Router) HandleDeliver(d *smpp.Deliver) error {
	if r.server == nil {
		return errNoServer
	}
	start := time.Now()

	if smpp.IsDLR(d.ESMClass) {
		r.handleDLR(d, start)
		return nil
	}
	// An MO no client takes now is stored. The SMSC gets a NACK only for one
	// that could not be stored either, so that it keeps the message.
	_, err := r.handleMO(d, start)
	return err
}

// handleDLR routes a DLR deliver_sm to the engine that submitted the message.
// It translates the SMSC message ID to the gateway message ID that the
// engine knows about.
func (r *Router) handleDLR(d *smpp.Deliver, start time.Time) {
	r.totalDLRs.Add(1)

	// The downstream SMSC's message_id: receipted_message_id TLV, else the text.
	smscID := d.ReceiptMessageID()
	receipt := smpp.ParseDLRReceipt(string(d.Payload))
	if smscID == "" || receipt == nil {
		r.logger.Warn("unparseable DLR receipt", zap.String("payload", string(d.Payload)))
		r.metrics.DLRTotal.WithLabelValues("unknown", "false").Inc()
		return
	}

	corr := r.receiptCorrelation(d, smscID, receipt.Status, start)
	if corr == nil {
		return // held until its submit is correlated, or dropped
	}
	_ = r.routeReceipt(d, start, smscID, receipt.Status, corr, false)
}

// receiptCorrelation finds the submit a receipt belongs to. A receipt with
// an id the router does not know yet is held (see early_receipts.go); nil is
// returned then.
func (r *Router) receiptCorrelation(d *smpp.Deliver, smscID, status string, start time.Time) *correlation {
	if corr, ok := r.smscCorrelation.Get(smscID); ok {
		return corr
	}
	return r.unknownReceipt(d, smscID, status, start)
}

// routeReceipt sends a receipt to the engine that submitted its message,
// with the SMSC id replaced by the gateway id. later: it does not go out now
// but waits in the store for the retry loops.
func (r *Router) routeReceipt(d *smpp.Deliver, start time.Time, smscID, status string, corr *correlation, later bool) error {
	sourceAddr, destAddr, esmClass := d.SourceAddr, d.DestAddr, d.ESMClass

	// Translate the message ID in the receipt from SMSC ID to gateway ID.
	// The engine expects the same message ID it received in submit_sm_resp.
	body, err := smpp.RewriteReceiptID(d.Body, smscID, corr.GwMsgID)
	if err != nil {
		r.logger.Warn("cannot rewrite DLR receipt id", zap.String("smsc_msg_id", smscID), zap.Error(err))
		r.metrics.DLRTotal.WithLabelValues(status, "false").Inc()
		return err
	}

	connID := corr.NorthConnID

	// Update message log with DLR status.
	if r.store != nil {
		_ = r.store.UpdateMessageLog(corr.GwMsgID, func(e *MessageLogEntry) {
			e.Status = "delivered"
			e.DLRStatus = status
			if status != "DELIVRD" {
				e.Status = "failed"
			}
		})
	}

	// REST-originated submissions: there is no SMPP connection to deliver to.
	// The DLR callback IS the terminal delivery path.
	if connID == "rest-api" {
		r.deliverDLRCallback(corr.GwMsgID, status, destAddr, sourceAddr, later)

		// Update durable status for REST query.
		if r.store != nil {
			_ = r.store.UpdateMessageStatus(corr.GwMsgID, func(st *MessageStatus) {
				st.Status = "delivered"
				st.DLRStatus = status
			})
		}

		// Clean up correlation.
		r.smscCorrelation.Delete(smscID)
		r.gwCorrelation.Delete(corr.GwMsgID)
		if r.store != nil {
			_ = r.store.DeleteSubmit(smscID)
		}
		r.metrics.DLRTotal.WithLabelValues(status, "true").Inc()
		r.metrics.DeliverLatency.Observe(time.Since(start).Seconds())
		r.logReceipt(smscID, status, corr, "callback")
		return nil
	}

	// SMPP-originated submissions: deliver DLR back to engine via SMPP.
	delivered := false
	if later && r.store != nil {
		if err := r.store.EnqueueRetry(corr.GwMsgID, &PendingDeliver{TargetConnID: connID, MSISDN: corr.MSISDN, PDUBody: body,
			ESMClass: esmClass, SourceAddr: sourceAddr, DestAddr: destAddr, EnqueuedAt: time.Now()}); err != nil {
			r.logger.Error("cannot store a receipt", zap.String("gw_msg_id", corr.GwMsgID), zap.Error(err))
		}
	} else {
		delivered, _ = r.deliverWithGrace(connID, body, corr.MSISDN, esmClass, sourceAddr, destAddr, corr.GwMsgID, true)
	}

	if delivered {
		// Clean up correlation after DLR delivered.
		r.smscCorrelation.Delete(smscID)
		r.gwCorrelation.Delete(corr.GwMsgID)
		if r.store != nil {
			_ = r.store.DeleteSubmit(smscID)
		}
		r.metrics.DLRTotal.WithLabelValues(status, "true").Inc()
		r.metrics.DeliverLatency.Observe(time.Since(start).Seconds())
		r.logReceipt(smscID, status, corr, "delivered")

		// Also deliver DLR via REST callback if registered (SMPP submit
		// with callback_url set via a future hybrid path).
		r.deliverDLRCallback(corr.GwMsgID, status, destAddr, sourceAddr, false)
	} else {
		r.metrics.DLRTotal.WithLabelValues(status, "buffered").Inc()
		r.logReceipt(smscID, status, corr, "buffered")
	}
	return nil
}

func (r *Router) logReceipt(smscID, status string, corr *correlation, outcome string) {
	r.logger.Info("receipt routed",
		zap.String("conn_id", corr.NorthConnID),
		zap.String("gw_msg_id", corr.GwMsgID),
		zap.String("smsc_msg_id", smscID),
		zap.String("status", status),
		zap.String("outcome", outcome),
	)
}

// RouteMO routes an MO deliver_sm from a built-in next hop (the 5G module)
// as one from a pool, and reports whether a client took it at once. An MO
// that waits is in the store; an error means it is neither delivered nor
// stored, so the sender must not be told it was taken.
func (r *Router) RouteMO(d *smpp.Deliver) (delivered bool, err error) {
	if r.server == nil {
		return false, errNoServer
	}
	return r.handleMO(d, time.Now())
}

// errNotKept: an MO or receipt could not be delivered and not be stored.
var errNotKept = errors.New("no client took it and it could not be stored")

// handleMO routes an MO deliver_sm to the engine based on MO route table
// or MSISDN affinity fallback. The PDU body goes north unchanged. It reports
// whether a client (or the HTTP target) took it at once, and an error when it
// was neither taken nor stored.
func (r *Router) handleMO(d *smpp.Deliver, start time.Time) (bool, error) {
	r.totalMO.Add(1)
	sourceAddr, destAddr, esmClass, body := d.SourceAddr, d.DestAddr, d.ESMClass, d.Body

	// Check MO route table first.
	if r.moRoutes != nil {
		target, _ := r.moRoutes.Resolve(sourceAddr, destAddr)
		if target != nil {
			r.metrics.RouteResolutions.WithLabelValues("mo", "routed").Inc()
			if target.Type == "http" {
				delivered, err := r.deliverMOCallback(target.CallbackURL, sourceAddr, destAddr, d.Payload)
				if delivered {
					r.metrics.MOTotal.WithLabelValues("http_route").Inc()
					r.metrics.DeliverLatency.Observe(time.Since(start).Seconds())
				} else {
					r.metrics.MOTotal.WithLabelValues("buffered").Inc()
				}
				return delivered, err
			}
			if target.Type == "smpp" && target.ConnID != "" {
				// Route to specific SMPP connection.
				delivered, err := r.deliverWithGrace(target.ConnID, body, sourceAddr, esmClass, sourceAddr, destAddr, fmt.Sprintf("mo-%d", time.Now().UnixNano()), false)
				if delivered {
					r.metrics.MOTotal.WithLabelValues("smpp_route").Inc()
					r.metrics.DeliverLatency.Observe(time.Since(start).Seconds())
				} else {
					r.metrics.MOTotal.WithLabelValues("buffered").Inc()
				}
				return delivered, err
			}
		}
	}

	// Existing MSISDN affinity fallback.
	r.metrics.RouteResolutions.WithLabelValues("mo", "fallback").Inc()
	connID, ok := r.msisdnAffinity.Get(sourceAddr)
	if !ok {
		// No affinity: round-robin to any connected engine.
		connID = r.server.RoundRobinConnID()
		if connID == "" {
			r.logger.Warn("no engines connected for MO",
				zap.String("source", sourceAddr),
			)
			err := errNotKept
			if r.store != nil {
				err = r.store.EnqueueRetry(fmt.Sprintf("mo-%d", time.Now().UnixNano()), &PendingDeliver{
					MSISDN:     sourceAddr,
					PDUBody:    body,
					ESMClass:   esmClass,
					SourceAddr: sourceAddr,
					DestAddr:   destAddr,
					EnqueuedAt: time.Now(),
				})
			}
			r.metrics.MOTotal.WithLabelValues("buffered").Inc()
			return false, err
		}
	}

	delivered, err := r.deliverWithGrace(connID, body, sourceAddr, esmClass, sourceAddr, destAddr, fmt.Sprintf("mo-%d", time.Now().UnixNano()), false)

	if delivered {
		r.metrics.MOTotal.WithLabelValues("true").Inc()
		r.metrics.DeliverLatency.Observe(time.Since(start).Seconds())
	} else {
		r.metrics.MOTotal.WithLabelValues("buffered").Inc()
	}
	return delivered, err
}

// deliverWithGrace attempts to deliver a PDU to a specific engine connection.
// If the engine is disconnected but disconnected recently (within reconnect
// grace period), the message is buffered for retry — giving the engine time
// to reconnect with the same system_id and preserve affinity mappings.
//
// For DLRs (isDLR=true): NEVER falls back to round-robin. DLRs must always
// go back to the engine that submitted the message. If that engine is
// disconnected, the DLR is buffered until the engine reconnects or the
// retry TTL expires.
//
// For MO (isDLR=false): Falls back to round-robin after the grace period
// since MO routing is best-effort based on MSISDN affinity.
//
// Returns true if delivery succeeded (engine ACKed the deliver_sm), and an
// error when it did not and could not be stored for later either.
func (r *Router) deliverWithGrace(connID string, body []byte, msisdn string, esmClass byte, sourceAddr, destAddr, retryID string, isDLR bool) (bool, error) {
	// Try direct delivery first.
	_, err := r.server.DeliverToConn(connID, body)
	if err == nil {
		return true, nil
	}
	keep := func(pd *PendingDeliver) error {
		if r.store == nil {
			return errNotKept
		}
		return r.store.EnqueueRetry(retryID, pd)
	}

	// Engine disconnected. Check if it disconnected recently.
	disconnectTime, wasConnected := r.server.DisconnectedAt(connID)
	withinGrace := wasConnected && time.Since(disconnectTime) < r.reconnectGrace

	if withinGrace {
		// Buffer for retry — engine may reconnect soon with same system_id.
		r.logger.Debug("engine disconnected within grace period, buffering",
			zap.String("conn_id", connID),
			zap.Duration("since_disconnect", time.Since(disconnectTime)),
			zap.Duration("grace_period", r.reconnectGrace),
		)
		return false, keep(&PendingDeliver{
			TargetConnID: connID,
			MSISDN:       msisdn,
			PDUBody:      body,
			ESMClass:     esmClass,
			SourceAddr:   sourceAddr,
			DestAddr:     destAddr,
			EnqueuedAt:   time.Now(),
		})
	}

	// Grace period expired or engine was never connected.
	// DLRs: always buffer — never round-robin to a different engine.
	// MO: try round-robin fallback.
	if !isDLR {
		fallbackID := r.server.RoundRobinConnID()
		if fallbackID != "" {
			_, err = r.server.DeliverToConn(fallbackID, body)
			if err == nil {
				r.logger.Debug("MO delivered via round-robin fallback",
					zap.String("original_conn", connID),
					zap.String("fallback_conn", fallbackID),
				)
				return true, nil
			}
		}
	}

	// Buffer for retry.
	if isDLR {
		r.logger.Debug("DLR buffered — target engine disconnected, no round-robin",
			zap.String("conn_id", connID),
		)
	} else {
		r.logger.Debug("no engines available, buffering",
			zap.String("conn_id", connID),
		)
	}
	return false, keep(&PendingDeliver{
		TargetConnID: connID,
		MSISDN:       msisdn,
		PDUBody:      body,
		ESMClass:     esmClass,
		SourceAddr:   sourceAddr,
		DestAddr:     destAddr,
		EnqueuedAt:   time.Now(),
	})
}

// RunRetryLoop periodically drains buffered DLR/MO and attempts redelivery.
func (r *Router) RunRetryLoop(ctx context.Context, interval, maxAge time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			r.drainRetries(maxAge)
		case <-ctx.Done():
			return
		}
	}
}

func (r *Router) drainRetries(maxAge time.Duration) {
	if r.store == nil {
		return
	}

	pending, err := r.store.DrainRetries(maxAge, r.retryDrainLimit)
	if err != nil {
		r.logger.Warn("drain retries error", zap.Error(err))
		return
	}

	for _, p := range pending {
		isDLR := smpp.IsDLR(p.ESMClass)
		connID := p.TargetConnID

		if connID == "" || !r.server.canReceive(connID) {
			if isDLR {
				// DLRs must go back to the original engine — never round-robin.
				_ = r.store.EnqueueRetry(fmt.Sprintf("retry-%d", time.Now().UnixNano()), p)
				continue
			}
			// MO: another client gets it once the reconnect grace is over.
			if at, away := r.server.DisconnectedAt(connID); away && time.Since(at) < r.reconnectGrace {
				connID = ""
			} else {
				connID = r.server.RoundRobinConnID()
			}
		}
		if connID == "" {
			// No engines — re-enqueue.
			_ = r.store.EnqueueRetry(fmt.Sprintf("retry-%d", time.Now().UnixNano()), p)
			continue
		}

		if _, err := r.server.DeliverToConn(connID, p.PDUBody); err != nil {
			_ = r.store.EnqueueRetry(fmt.Sprintf("retry-%d", time.Now().UnixNano()), p)
		}
	}
}

// RunMetricsUpdater periodically updates gauge metrics.
func (r *Router) RunMetricsUpdater(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			r.metrics.AffinityTableSize.Set(float64(r.msisdnAffinity.Len()))
			r.metrics.CorrelationTableSize.Set(float64(r.smscCorrelation.Len()))
			if r.store != nil {
				r.metrics.StoreMessages.Set(float64(r.store.MessageCount()))
				r.metrics.RetryQueueSize.Set(float64(r.store.PendingRetryCount()))
			}
			if r.poolManager != nil {
				for _, h := range r.poolManager.AllHealth() {
					val := 0.0
					if h.Healthy {
						val = 1.0
					}
					r.metrics.PoolHealthGauge.WithLabelValues(h.Name).Set(val)
				}
			}
		case <-ctx.Done():
			return
		}
	}
}

// CleanupCorrelations removes expired correlations from in-memory maps.
// Uses two-phase collect-then-delete to avoid deadlock: Range() holds a
// read lock on each shard, and calling Delete() inside the callback would
// try to acquire a write lock on the same shard → deadlock.
func (r *Router) CleanupCorrelations(ctx context.Context, maxAge time.Duration) {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			cutoff := time.Now().Add(-maxAge)

			// Phase 1: collect expired keys.
			var smscExpired []string
			r.smscCorrelation.Range(func(key string, val *correlation) bool {
				if val.SubmittedAt.Before(cutoff) {
					smscExpired = append(smscExpired, key)
				}
				return true
			})
			// Phase 2: delete outside of Range iteration.
			for _, key := range smscExpired {
				r.smscCorrelation.Delete(key)
			}

			var gwExpired []string
			r.gwCorrelation.Range(func(key string, val *correlation) bool {
				if val.SubmittedAt.Before(cutoff) {
					gwExpired = append(gwExpired, key)
				}
				return true
			})
			for _, key := range gwExpired {
				r.gwCorrelation.Delete(key)
			}
		case <-ctx.Done():
			return
		}
	}
}

// AffinitySize returns the number of MSISDN affinity entries.
func (r *Router) AffinitySize() int { return r.msisdnAffinity.Len() }

// CorrelationSize returns the number of pending SMSC correlations.
func (r *Router) CorrelationSize() int { return r.smscCorrelation.Len() }

// SubmitRetryCount returns the number of pending submit retries from the store.
func (r *Router) SubmitRetryCount() int {
	if r.store != nil {
		return r.store.PendingSubmitRetryCount()
	}
	return 0
}

// TotalSubmits returns the total number of accepted submits since start.
func (r *Router) TotalSubmits() int64 { return r.totalSubmits.Load() }

// TotalDLRs returns the total number of DLRs received since start.
func (r *Router) TotalDLRs() int64 { return r.totalDLRs.Load() }

// TotalMO returns the total number of MO messages received since start.
func (r *Router) TotalMO() int64 { return r.totalMO.Load() }

// TotalForwarded returns the total number of successfully forwarded submits since start.
func (r *Router) TotalForwarded() int64 { return r.totalForwarded.Load() }

// TotalThrottled returns the total number of throttled submits since start.
func (r *Router) TotalThrottled() int64 { return r.totalThrottled.Load() }

// retryOrFail queues a failed submit for its next attempt, or ends it with a
// failure receipt when its retries are used up, so that the engine always
// learns about a failure. reason is why the last attempt failed; it is kept in
// the message log. noOutcome: that attempt counted no stage outcome
// (back-pressure), so giving up counts it as failed.
func (r *Router) retryOrFail(p *PendingSubmit, reason string, noOutcome bool) {
	next, stopping := p.RetryCount+1, r.Stopping()
	if stopping {
		next = p.RetryCount // the stop ended it: not an attempt that counts
	}
	if (p.RetryCount < r.maxSubmitRetries || stopping) && r.store != nil {
		err := r.store.EnqueueSubmitRetry(&PendingSubmit{
			GwMsgID:    p.GwMsgID,
			ConnID:     p.ConnID,
			MSISDN:     p.MSISDN,
			SourceAddr: p.SourceAddr,
			RawBody:    p.RawBody,
			RetryCount: next,
			EnqueuedAt: time.Now().Add(r.submitRetryDelay), // when it is due
		})
		if err == nil {
			_ = r.store.UpdateMessageLog(p.GwMsgID, func(e *MessageLogEntry) { e.Reason = reason })
			r.logger.Debug("submit queued for retry",
				zap.String("gw_msg_id", p.GwMsgID),
				zap.Int("retry", next),
				zap.Int("max", r.maxSubmitRetries),
			)
			return
		}
		r.logger.Error("cannot store a message for its next attempt", zap.String("gw_msg_id", p.GwMsgID), zap.Error(err))
	}

	if noOutcome {
		r.metrics.Stage.count(stageFailed)
	}
	r.sendUndelivered(p, reason)
}

// sendUndelivered ends a message with an UNDELIV receipt.
func (r *Router) sendUndelivered(p *PendingSubmit, reason string) {
	r.sendFinalReceipt(p.ConnID, p.GwMsgID, p.MSISDN, p.SourceAddr, finalReceipt{Stat: "UNDELIV", Err: "001", Reason: reason})
}

// sendSyntheticDLRWithErr sends the receipt of a submit the SMSC refused. It
// uses the gateway message id the engine received in submit_sm_resp.
func (r *Router) sendSyntheticDLRWithErr(connID, gwMsgID, destAddr, sourceAddr, errCode string) {
	r.sendFinalReceipt(connID, gwMsgID, destAddr, sourceAddr, finalReceipt{Stat: "UNDELIV", Err: errCode})
}

// sendFinalReceipt ends a message that was not delivered: log, REST status and
// callback, or a receipt to the engine.
func (r *Router) sendFinalReceipt(connID, gwMsgID, destAddr, sourceAddr string, f finalReceipt) {
	defer r.endDelivery(gwMsgID)
	receipt := fmt.Sprintf("id:%s sub:001 dlvrd:000 submit date:0000000000 done date:0000000000 stat:%s err:%s text:", gwMsgID, f.Stat, f.Err)

	r.metrics.SyntheticDLRTotal.Inc()

	// Update message log to failed.
	if r.store != nil {
		_ = r.store.UpdateMessageLog(gwMsgID, func(e *MessageLogEntry) {
			e.Status = "failed"
			e.DLRStatus = f.Stat
			e.Reason = f.Reason
		})
	}

	// REST-originated: update durable status, fire callback, no SMPP delivery.
	if connID == "rest-api" {
		if r.store != nil {
			_ = r.store.UpdateMessageStatus(gwMsgID, func(st *MessageStatus) {
				st.Status = "failed"
				st.DLRStatus = f.Stat
				st.Reason = f.Reason
			})
		}
		r.deliverDLRCallback(gwMsgID, f.Stat, destAddr, sourceAddr, false)
		r.gwCorrelation.Delete(gwMsgID)
		r.logger.Info("synthetic failure DLR for REST submission",
			zap.String("gw_msg_id", gwMsgID),
			zap.String("dest", destAddr),
		)
		return
	}

	body := BuildDeliverSMBody(sourceAddr, destAddr, 0x04, []byte(receipt)) // 0x04 = DLR esm_class
	body = append(body, f.TLVs.Encode()...)

	delivered, _ := r.deliverWithGrace(connID, body, destAddr, 0x04, sourceAddr, destAddr, fmt.Sprintf("synth-%s", gwMsgID), true)

	if delivered {
		r.logger.Info("synthetic failure DLR sent",
			zap.String("gw_msg_id", gwMsgID),
			zap.String("conn_id", connID),
			zap.String("dest", destAddr),
		)
	} else {
		r.logger.Warn("synthetic failure DLR buffered (engine unavailable)",
			zap.String("gw_msg_id", gwMsgID),
			zap.String("conn_id", connID),
		)
	}

	// Clean up correlation — this message is done.
	r.gwCorrelation.Delete(gwMsgID)
}

// RunSubmitRetryLoop sends the stored messages that are due: failed submits,
// messages held by a delivery policy and what did not fit in the forward queue.
// poll is how often it looks for them.
func (r *Router) RunSubmitRetryLoop(ctx context.Context, poll time.Duration) {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			for r.drainSubmitRetries(ctx) {
			}
		case <-ctx.Done():
			return
		}
	}
}

// submitRetryBatch is how many due messages are read from the store at a time.
const submitRetryBatch = 500

// drainSubmitRetries starts one batch of due messages, waiting for room in the
// forward queue, and returns whether more can be due.
func (r *Router) drainSubmitRetries(ctx context.Context) bool {
	if r.store == nil || !r.beginDelivery() {
		return false
	}
	defer r.deliveries.Done()

	pending, err := r.store.DrainSubmitRetries(submitRetryBatch)
	if err != nil {
		r.logger.Warn("drain submit retries error", zap.Error(err))
		return false
	}

	var held []*PendingSubmit
	for _, p := range pending {
		if !p.Deadline.IsZero() {
			held = append(held, p)
			continue
		}
		select {
		case r.forwardCh <- forwardTask{msg: p}:
		case <-ctx.Done():
			return false // all of them stay recorded as active
		}
	}
	r.retryHeld(held)
	return len(pending) == submitRetryBatch
}

// sendHeld sends a message under a delivery policy, or holds it on if there
// is no way south now (why).
func (r *Router) sendHeld(sub Submitter, pol *DeliveryPolicy, p *PendingSubmit, why *noWay) {
	if sub != nil {
		r.deliverSouth(sub, pol, p)
		return
	}
	r.metrics.Stage.count(stageFailed)
	p.AwaitHandset = false
	p.setDeadline(pol)
	r.holdSubmit(p, unroutedDelay, why.reason, false)
}

// retrySubmit sends one queued submit south again.
func (r *Router) retrySubmit(p *PendingSubmit) {
	r.metrics.SubmitRetryTotal.Inc()

	p.tried = nil
	sub, pol, why := r.resolveSouth(p)
	if pol == nil && !p.Deadline.IsZero() {
		pol = r.keepHeld(p, why)
	}
	if pol != nil {
		r.sendHeld(sub, pol, p, why)
		return
	}
	if sub == nil {
		r.metrics.Stage.count(stageFailed)
		r.retryOrFail(p, why.reason, false)
		return
	}

	defer r.handing(p)()
	resp, path, release, err := r.submitSouth(sub, p.MSISDN, p.RawBody)
	defer release()
	bp := r.metrics.Stage.attempt(resp, err, false, path)
	if err == nil && resp.Error != nil {
		if se, ok := resp.Error.(*smpp.StatusError); ok && !se.Transient() {
			r.awaitRejectReceipt(p.GwMsgID, p.ConnID, p.MSISDN, p.SourceAddr, se.Status)
			return
		}
	}
	if err != nil || resp.Error != nil {
		// Still failing: retry or give up.
		reason := ""
		if err != nil {
			reason = err.Error()
		} else {
			reason = resp.Error.Error()
		}
		r.retryOrFail(p, reason, bp)
		return
	}

	r.forwarded(&correlation{
		GwMsgID:     p.GwMsgID,
		NorthConnID: p.ConnID,
		MSISDN:      p.MSISDN,
		SubmittedAt: time.Now(),
	}, resp.MessageID, p)

	r.logger.Debug("submit retry succeeded",
		zap.String("gw_msg_id", p.GwMsgID),
		zap.String("smsc_msg_id", resp.MessageID),
		zap.Int("retry", p.RetryCount),
	)
}
