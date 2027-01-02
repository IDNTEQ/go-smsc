# Changelog

## Unreleased (0.6.0)

### PostgreSQL

- **go-smsc needs a PostgreSQL database now** (15 or newer, `GW_DATABASE_URL`). Messages and settings were in a directory
  before (`GW_DATA_DIR`). Nothing is converted: drain the old version, export its configuration and import it
  ([docs/upgrade-postgresql.md](docs/upgrade-postgresql.md)). The gateway does not start while `GW_DATA_DIR` is set.
- A message is acknowledged only when the database has committed it. A crash could lose the last 10 ms before.
- While the database is away, new messages are refused and none is sent. `smscgw_database_up` shows it ([docs/postgresql.md](docs/postgresql.md)).
- `GW_SECRET_KEY_FILE` has no default any more. Without it a pool with a password cannot be stored.
- Message ids are 26 letters and digits instead of `GW-...`.
- `GET /api/v1/sms/{id}`: the `status` of a message that was not delivered is `failed`. It was `delivered`, with the result in `dlr_status`.
- Messages that wait for a connected handset app (the `device` pool) survive a stop and a crash: they are sent afterwards. One that the app
  had and did not answer ends as `UNKNOWN`. Before, both got no result.
- The client of an MO (the one that last sent to the number) is looked up in the database, and is still known after a restart. It
  is stored with the message, so an MO right after it finds it. Before, a table in
  memory grew by every number that ever got a message, about 200 bytes each. The metric `smscgw_affinity_table_size` and `affinity_size` of the
  admin API are gone. If the database does not answer, the SMSC gets an error and keeps the MO.
- CDRs are written in the same transaction as the change of the message, so none is missing or there twice after a crash.
- The message log and the CDRs are removed in whole partitions: of 6 hours or a day for the log, of a day for the CDRs.
- **Several gateways can share one database** ([docs/postgresql.md](docs/postgresql.md#several-gateways)). They divide the connections and the rate of each next-hop pool,
  clients and handset apps can connect to any of them, and when one dies another takes over its messages after 15 seconds. None is sent twice: what
  was with a next hop then ends as `UNKNOWN`. The admin UI shows all of them.
- Messages that waited for a handset follow each other at once when it is back. One that came while another was being sent waited 15 to 30 seconds.
- Library: `smpp.Pool` has `ConnectShare`, `SetShare` and `Drop`, for programs that share the connections and the rate of a pool.
- Library: `NewMessageStore` takes a context, the database URL and the instance name; `Config.DataDir`, `SecretKey` and `SecretKeyPath` are gone, `Config.SecretBox` is new.

### Load signal

- Clients that bind with SMPP 5.0 get `congestion_state` in `submit_sm_resp` and `enquire_link_resp`: 90 means that a message waits 3 seconds
  for its first attempt. `query_sm` is answered, it was refused before. Metrics `smscgw_account_unsent` and
  `smscgw_account_congestion_state` ([docs/load-signal.md](docs/load-signal.md)).
- Messages that a pool refused as one too many, or whose pool is down, are in the queue `ready` and no longer in `retry`: no next hop has had them.
- Library: `Congestion` and `EnquireLink` of `smpp.Client` and `smpp.Pool`, `Pool.QuerySM`, vendor parameters in `QuerySMResponse.TLVs`, and a
  refused operation is a `*smpp.StatusError`.

### Stopping

- A stop waits up to 60 s (`GW_DRAIN_TIMEOUT_SEC`, was 10) for messages that are with a next hop, for REST and retried ones
  too, and logs at the limit which clients and pools still had some. What is not with a next hop yet stays stored and goes
  out after the restart. A second signal exits at once. Set Docker's stop timeout to 75 s.
- A stop also waits for the receipts that follow the last results of a pool with `response_after_delivery`. Such a pool sends
  a receipt only once, so a client could miss the receipts of the last messages before a stop.
- If the gateway is cut off between the answer of a pool with `response_after_delivery` and its receipt, the client gets a
  receipt from the gateway 10 seconds after the restart, unless the pool's own still comes. It is `DELIVRD`, as the pool had
  answered. Before, the client got none.
- Library: `Router.Drain`, `Router.InProgress` and `Server.StopAccepting`; `Server.Stop` no longer waits.

### Unknown outcomes

- A message that was sent and got no answer is never sent again, whatever the pool: after a timeout, a lost connection or a crash of go-smsc the
  client gets a receipt with `UNKNOWN` and decides. Before, only pools with `response_after_delivery` worked that way, and
  other pools sent the message again, so the SMSC could have it twice ([docs/delivery-retry.md](docs/delivery-retry.md#unknown-outcomes)).
  **Check your application:** it has to handle `stat:UNKNOWN`.

### Two gateways in a route

- When a gateway is lost, messages that still waited for room in its window go to the next pool of the route at once. Up to 64
  of them waited until it was back or for three minutes. What it may have delivered still ends as `UNKNOWN` and is not sent again.
- When a network gateway stops and refuses messages, they go to the next pool at once. They waited for the retry schedule, a
  minute by default ([docs/delivery-retry.md](docs/delivery-retry.md#when-a-gateway-goes)).
- `smscgw_path_fallback_total` counts both, with the reasons `not_connected` and `not_ready`.
- Library: `smpp.ErrNotBound` marks a submit that the SMSC did not get, and `Pool.ReserveUnless` ends the wait for a lost
  connection when the caller has another way.

### Receipts

- A client session that hangs with its connection still up no longer holds up receipts and MO messages of other clients, or
  of other sessions of the same client. Before, each receipt sent to it kept one of the 100 workers of a southbound
  connection for 10 seconds. Now a worker waits 20 ms and the receipt goes on from the store; a session has at most 100
  without an answer, and what it does not answer within 10 seconds goes to another session
  ([docs/tuning.md](docs/tuning.md#slow-and-frozen-clients)).
- Client sessions get an `enquire_link` every 15 seconds (was 30) and are closed after 75 seconds without a PDU (was 120).
- A receipt that neither the client nor the store could take is refused, so that the SMSC sends it again. It was lost.
- An MO that its client refuses or does not answer waits for that client. It went to any other one at once.
- Library: `Connection.RegisterDeliverWait` and `ResolveDeliverResp` are gone.
- The receipts go-smsc makes itself (`UNKNOWN`, `EXPIRED`, `DELETED`, a refused submit) had the addresses of the message the
  wrong way round. Now the source is the subscriber and the destination the sender, each with its TON and NPI, as SMPP
  asks and as in the receipts of an SMSC.
- Receipts slow down the messages of a client less when the gateway is at its limit. PDUs that come during a write to a
  client go out together in the next one, so the answer to a `submit_sm` no longer queues behind every receipt.

### HTTP callback queue

- A webhook that hangs or is slow no longer holds up receipts and MO messages of others. Each callback kept one of the 100
  workers of a southbound connection for up to 10 seconds, and the retries of all receipts went out one after the other.
  Now every target has its own queue in the store ([docs/tuning.md](docs/tuning.md#slow-and-hanging-webhooks)).
- A receipt callback that was being retried when the gateway stopped is no longer lost.
- The message log shows the state of a receipt's callback: `callback` and `callback_reason`.
- `smscgw_callbacks_waiting`.
- Library: `Router.RunCallbackRetryLoop` is gone. `RecoverDeliveries` starts what waited, `StopDeliveries` ends it.

### 5G service based SMS

- go-smsc can be the SMS-GMSC and SMS-IWMSC of a 5G core (TS 23.540, Release 18): the built-in
  pool `5g` with Nudm_UECM_SendRoutingInfoForSM, Nipsmgw/Nsmsf/Nrouter MtForwardSm, the served
  Niwmsc MoForwardSm, UDM event subscriptions for alerts, NRF registration, heartbeat, discovery
  and OAuth2 tokens, over HTTP/2 with TLS or h2c. Configured with `GW_5G_*` ([docs/5g.md](docs/5g.md)).
- Results map to ss7-gateway's SMPP 5.0 codes, with the UE's SMS-DELIVER-REPORT (the OTA proof of
  receipt) in `0x1400`, the failure details in `0x1401` and the node in `0x1403`.
- After a restart of the NRF go-smsc registers again within 10 seconds, or at once when a discovery or token request
  shows that the NRF lost its data. It took up to 60. The time is the heart-beat timer that go-smsc proposes, `GW_5G_HEARTBEAT`; the
  NRF's answer still decides.
- A pool that does not serve a subscriber (the 5G module for one the UDM does not know, or one
  without SBI support) hands the message to the route's next pool in the same attempt
  (`smscgw_path_fallback_total`).
- A message waits when a pool does not serve the subscriber and the route's next pool is not connected. It failed for good
  (`UNDELIV`), so a restart of the network gateway behind the 5G module lost messages.
- MoForwardSm is protected: with `GW_5G_OAUTH2` it needs an access token signed by the NRF
  (`GW_5G_NRF_TOKEN_KEY`; signature, expiry, audience, scope and PLMN are checked). The gateway does
  not start with a 5G module that has neither OAuth2, nor mutual TLS (`GW_5G_TLS_CLIENT_CA`), nor
  `GW_5G_SBI_OPEN=true` for a closed network. Package `sbi`: `TokenVerifier`.
- Alerts also for SMS over IP: the module subscribes to `REACHABILITY_FOR_SMS_OVER_IP` when an
  IP-SM-GW serves the subscriber or no node does, so a handset registered only through IMS releases
  its messages. The first report ends the subscription at the UDM.
- Pools have a `path` (`smpp`, `map`, `diameter`): what is behind them. `map` and `diameter` need
  `response_after_delivery`; the gateway refuses others.
- `pipeline_stage_messages_total` has a `path` label (smpp, map, diameter, smsf, ipsmgw, smsrouter,
  5g, device, none). Sum over it for the previous series.
- Admin UI: page **5G core**, dashboard widgets `idnteq-smsc-paths` and `idnteq-smsc-core`, pool
  path in the pool form; the manifest lists them.

### Tools

- `mock-smsc` has a Dockerfile and new options: `-dlr-success-rate`, `-mo-payload`, `-mo-delay` and
  `-v`. The mock SMSC also sends its MO when it answers the submit after the delivery.
- `tools/smpp-loadgen`, the SMPP load generator, moved here from ota-platform. `LOADGEN_TARGET_HOST`
  is required, and a malformed setting stops it.

### Admin UI

- Admin kit 1.1.1: an address with an invalid percent-encoding shows "not found", and names with a
  percent sign open.
- The device gateway with handsets connected is shown as up, with their number, and counts in "Next
  hops up"; it said that no device was connected.
- New admin UI on the IDNTEQ admin kit, embedded in the binary: no CDN and no JavaScript build.
  It replaces the earlier UI.
- Every object has its own page and address: ESME accounts, sessions, next-hop pools, routes,
  queues, messages, audit log, API keys, devices and users.
- Edit pools (the pool reconnects with the new settings and keeps the old one when that fails)
  and MT and MO routes, with a route test.
- A pool edit that finishes after the pool was deleted closes the new connections and leaves
  the pool deleted; before, the edit brought the pool back.
- Kick a session. Queues per account (ready, waiting to retry, waiting for coverage, receipts to
  deliver) with pause, resume and purge.
- Dashboard with the session orbit, queue tower, session events and throttling, served as custom
  elements at `/ui/widgets.js`.

### Limits towards the next hops

- `max_tps` of a pool: messages per second over all its connections, evenly spaced. A new or changed
  pool without `response_after_delivery` must have it, in the admin UI and API, the bootstrap file
  and an import: enter the rate agreed with the operator, or 0 for no limit. A stored pool without
  it keeps running without a limit, and the dashboard says so.
- Defaults of a pool to somebody else's SMSC: one connection and a window of 10 (were 2 and 100;
  the bootstrap file already had one connection). Pools with `response_after_delivery` keep 5,000,
  and have one connection too.
- `enquire_link_sec` of a pool: the time between two `enquire_link`, 5 to 600 seconds. The default is 15, it was a fixed
  30: too slow for operators that ask for 15 or drop a quiet connection after 30. The SMPP library has the same default.
- An import checks all settings of a pool before it changes anything.
- Each next hop has its own queue and workers. One that did not answer took all of them after a
  while, and the messages of the other next hops waited too.
- A crash: only messages that were really sent count as unknown. Those that waited for room in the
  window did too. The start after a crash ends the open deliveries side by side; with 5,000 of them
  it took a minute and a half on a slow disk.
- A message the SMSC refuses with `ESME_RTHROTTLED` or `ESME_RMSGQFUL` is sent again after 5
  seconds for up to a day. It was given up after `GW_MAX_SUBMIT_RETRIES`.
- Metrics `smscgw_pool_in_flight`, `_window`, `_max_tps`, `_waiting` and `_held_back_total{limit}`;
  the dashboard names the limit that holds messages back.
- `GW_5G_WINDOW` is 5,000 (was 1,000). Requests to a peer of the 5G core share HTTP/2 connections, 100
  at a time on each. When more were in progress than the peer allowed on one connection, nearly
  every request opened a new one: 12,000 connections for 5,000 messages at a time, now 50.
- SMPP library: `PoolConfig.MaxTPS` limits the messages per second over all connections of a pool,
  evenly spaced; `Pool.Reserve` waits for the turn of a message without sending it, and `Pool.Stats`
  says which limit holds submits back. The defaults of `DefaultPoolConfig` are one connection with a
  window of 10, what operators allow without asking (were 5 and 1,000).

### Several sessions of one client

- A client can hold several sessions under one `system_id`: more connections, or a transmitter and
  a receiver. Each new bind closed the earlier session, so that a client with two or more
  connections lost one about every second. Receipts and MO go to the sessions that can receive,
  in turn, never to a transmitter.
- A bind past `max_binds` of the account gets `ESME_RBINDFAIL`; it was accepted and then cut off.
- `max_tps` of an account, and `GW_RATE_LIMIT_TPS`, count all sessions of a client together.

### Access

- Roles viewer, operator and admin, enforced by the admin API. Users can be managed in the UI.
- Audit log of every change and sign-in (`GW_AUDIT_RETENTION_DAYS`).
- Sessions in an HttpOnly SameSite=Strict cookie; a first password must be changed; tokens
  issued before a password change stop working; sign-in attempts are limited per address.
- A password change that an admin asks for also applies to the user's open sessions.
- Request bodies limited to 1 MiB. REST message reads are scoped to the API key that sent them.

### Security

- Pool passwords are sealed in the store with AES-256-GCM under a key from `GW_SECRET_KEY_FILE`
  (or `secret.key` in the data directory, made at the first start). The admin API never returns
  them. A stored pool with a plain text password (from an earlier version) or one that does not
  open with the key is left out at start with an error in the log; create it again (the admin
  API and the bootstrap file do so by name).
- HTTP callbacks (MO routes with an http target, the REST `callback_url`) cannot reach loopback,
  private, link-local, unspecified or other internal addresses unless `GW_CALLBACK_ALLOW` lists
  them. The URL is checked when it is set (the request is refused) and the address at every
  connection, so DNS rebinding does not get around it. A batch whose callback hosts cannot be
  looked up within 10 seconds is answered with 503, and none of its messages is accepted. Redirects are not followed, and a proxy
  from the environment is not used.
- Failed SMPP binds are limited per source address: after `GW_BIND_FAIL_LIMIT` (10) within
  `GW_BIND_FAIL_WINDOW` (1 minute), binds from that address get `ESME_RBINDFAIL` and are closed
  until the window ends. Metric `smscgw_bind_refused_total` (`reason` auth or limited).
- Every user signed in here can change their own password on the new page Your password (not
  shown to users the console signs in). A wrong current password counts like a failed sign-in.

### Filters, CDRs and configuration

- Filters for every submit (SMPP and REST): blocked numbers (`ESME_RINVDSTADR`), sender ID rules
  (`ESME_RINVSRCADR`) and keyword rules (`ESME_RSUBMITFAIL`), with accounts a rule does not
  apply to. New page Filters and API `/admin/api/filters`. Operators block numbers; admins keep
  the rules. A refused message is in the message log as `rejected` with the reason; the REST
  API answers 422 with the reason.
- CDRs for billing: one record per submit (accepted, rejected, failed) and per delivery receipt,
  with account, route, pool, cost from the account's `cost_per_sms` and outcome. New page CDRs
  with a summary per account and a CSV download; API `/admin/api/cdrs`. Settings
  `cdr_retention_days` (default 90) and `cdr_charge_on` (submit or delivery) on the page and at
  `/admin/api/settings`.
- Configuration export and import: settings, accounts, pools, routes and filters as one JSON
  file, with passwords sealed under the gateway's secret key. An import is previewed as a list of
  changes and applied only if nothing changed since. New page Configuration (admin).
- A message is charged once: two receipts for it at the same time wrote two delivery records. A
  delivered message stays delivered, whatever comes later. CDRs keep their order when the clock
  gives the same time twice (Windows).
- An import preview is also out of date after a change of only a pool password; applying it
  brought the old password back.
- New role `billing` (go-smsc's own): sees the CDRs only.
- REST submits are in the message log (account `rest-api`).

### IDNTEQ console

- Manifest at `/.well-known/idnteq.json`, embedded mode, proxy prefix support and the console's
  signed user header (`GW_IDENTITY_SECRET_FILE`, `GW_INSTANCE`).
- `GW_MODE` (`lab` or `production`) shown in the UI.
- Contract version 2: the console's `product_role` (go-smsc knows `billing`) replaces the
  console role; an unknown product role makes go-smsc ignore the header. Manifest pages list
  their product roles in `roles`.

### Releases

- A version tag builds and tests (fast tier, fuzzing, multi-arch image build, lab gate) and keeps
  the release binaries with the workflow run. Nothing is published: no GitHub release, no image
  on GHCR, no package. Build the image from the repository (README).

### Configuration

- The gateway does not start with a setting it cannot use. Malformed numbers, durations and
  booleans, values out of range, missing required settings and removed variables are named all at
  once, without their values. Before, a malformed value silently became the default.
- `GW_DATA_DIR` is required. It was `/tmp/smscgw-data`, which a reboot empties.
- The HTTP server has TLS only with `GW_HTTP_TLS_CERT` and `GW_HTTP_TLS_KEY`; it no longer borrows
  the SMPP certificate. With `GW_TLS_CERT` set the gateway asks for them, or for
  `GW_HTTP_PLAINTEXT=true`, so that no gateway goes from HTTPS to HTTP unnoticed.
- An HTTP or metrics address that is taken, or a certificate that does not load, stops the start.
- A gateway without pools or MT routes connects to nothing. It starts, warns in the log and on the
  dashboard, and lists what is missing as `setup` in `/admin/api/stats` and the live snapshot.
- Unknown fields and invalid pool settings in the bootstrap file are errors.
- SMPP 5.0 is negotiated per client: one that binds with 5.0 gets `sc_interface_version`.

### Receipts and queues

- Receipts and MO that wait in the store for their client follow as fast as the client takes them.
  Before, it was 200 every 5 seconds for all clients together, the oldest first, so that one client
  that was away with more than 200 of them held up those of all others. They stay in the store until
  the client has taken them.
- Up to 100 receipts per southbound connection wait for their client at the same time (was 16).
- A receipt whose text is in the `message_payload` parameter goes north with the gateway's message
  id; it kept the SMSC's.
- Refused submits of two senders to one handset: the SMSC's failure receipt goes to the sender it
  names, not to the older one.
- A receipt that came before its submit's response no longer keeps a forward worker busy until the
  client has taken it.
- Pausing an account also holds its messages that already waited for a forward worker.
- A relative `validity_period` runs from when the message was accepted, not from its first attempt.

### Connections

- A pool made in the admin UI whose SMSC is down when the gateway starts is tried again every 5
  seconds, like one from the bootstrap file; it stayed away until the next restart. Such a pool is
  listed as down, routes can name it, and it can be edited or deleted.
- A pool that connects or closes no longer keeps messages for the other pools waiting.
- `smpp`: each connection of a `Pool` reconnects on its own, and `Client.Connect` waits for a deliver
  handler of the last session only until its context ends.
- An SMPP client that does not read what the gateway sends loses its session after 10 seconds.

### Routing

- `fallback_on` of a pool with path `map` or `diameter` lists the results of the HLR or HSS lookup on
  which a message goes to the route's next pool in the same attempt: `not_diameter` (the HSS names only
  an MSC), `unknown_user`, `absent`, `no_lookup`. Empty (the default): never. A message that may have
  reached the handset is never handed over ([docs/delivery-retry.md](docs/delivery-retry.md#next-pool-of-the-route)).
- A message goes south only by an MT route. One that no route matches, or whose pools are down, ends
  with a failure receipt after its retries, with the reason in the message log.
  `smscgw_route_resolutions_total{type="mt"}` has the results `routed`, `no_route` and `pool_down`
  (new; it was part of `no_route`); `fallback` is gone.
- The message log has the reason of a failed attempt for every pool, not only for those with
  `response_after_delivery`.
- `smscgw_held_route_changed_total{route_now}` and a warning in the log for messages that wait under
  a delivery policy while their route no longer leads to a pool with one. They keep their deadline.
  A pool without a policy now gets them as submitted, without `set_dpf`, and they count as
  `forwarded`, not `delivered`.
- The HTTP server ends its requests before the store closes at a stop.

### HTTP callbacks

- An MO whose HTTP target does not answer 2xx is stored and sent again (after 5 s, 30 s, then every
  3 minutes, up to `GW_MAX_RETRY_AGE_MIN`). Before, it was lost and counted as delivered, and a 5G
  handset that asked for a status report was told so.
- A receipt callback that is sent again has the message's real status and numbers. Before, every
  repeated callback said `DELIVRD`.

### Removed

- The single next hop from the environment: `GW_SMSC_HOST`, `GW_SMSC_PORT`, `GW_SMSC_SYSTEM_ID`,
  `GW_SMSC_PASSWORD`, `GW_SMSC_SOURCE_ADDR`, `GW_SMSC_SOURCE_ADDR_TON`, `GW_SMSC_SOURCE_ADDR_NPI`,
  `GW_POOL_CONNECTIONS`, `GW_POOL_WINDOW_SIZE`, `GW_BIND_MODE` and `GW_SMPP_VERSION`. Pools come from
  `GW_BOOTSTRAP_FILE`, the admin UI or the admin API, each with its own settings. A pool and route
  that these variables created in an earlier version are in the store and stay in use.
- The shared client password: `GW_SERVER_PASSWORD` and `GW_ALLOWED_ENGINES`. Every client has an
  account.
- `GW_CONGESTION_THRESHOLD` and `GW_MAX_MESSAGES`, which had no effect.
- The gateway does not start while one of these variables is set.
- Go API, package `smpp`: `EncodeBindTransceiver`. Use
  `EncodeBind(BindTransceiver, systemID, password, systemType, 0x34)`.
- Go API, package `gateway`: `Router.SetSouthbound`, `Router.SetSouthboundSubmitter` (use a
  `PoolManager` and MT routes), `PoolManager.Get` and `SMPPSubmitter.Pool` (use `GetSubmitter`),
  `PoolManager.PoolNames` (`Names` is sorted), `MTRouteTable.PoolsFor`, `Server.SetConnConfigStore`
  (an argument of `NewServer`), `ParseAddrByte`, `ParseBindTransceiver`, `EncodeBindTransceiverResp`,
  `EncodeSubmitSMResp`, `ParseSubmitSMRespBody`, and the `Config` fields of the variables above.
  `LoadConfig` returns an error and validates.
- `has_config` of `/admin/api/connections`: every bound client has an account.
- The WebSocket feed of the old UI (replaced by server-sent events at `/admin/api/live`).
- `GW_BLACKLIST_FILE`: blocked numbers are kept in the store and managed on the Filters page. To
  move a list over, paste it into Block numbers or import it as `filters.numbers` in a
  configuration file. The gateway does not start while the variable is set; the error says how
  to move the list.
- Metric `smscgw_blacklisted_total`, replaced by `smscgw_filtered_total{filter}` (`number`,
  `sender`, `keyword`).
- Package `proto/smscv1` (USSD and management gRPC definitions) and the gRPC dependency. Nothing in
  go-smsc used them: network gateways connect over SMPP. ss7-gateway keeps its own definitions.
