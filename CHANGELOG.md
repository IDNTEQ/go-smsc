# Changelog

## Unreleased (0.6.0)

### 5G service based SMS

- go-smsc can be the SMS-GMSC and SMS-IWMSC of a 5G core (TS 23.540, Release 18): the built-in
  pool `5g` with Nudm_UECM_SendRoutingInfoForSM, Nipsmgw/Nsmsf/Nrouter MtForwardSm, the served
  Niwmsc MoForwardSm, UDM event subscriptions for alerts, NRF registration, heartbeat, discovery
  and OAuth2 tokens, over HTTP/2 with TLS or h2c. Configured with `GW_5G_*` ([docs/5g.md](docs/5g.md)).
- Results map to ss7-gateway's SMPP 5.0 codes, with the UE's SMS-DELIVER-REPORT (the OTA proof of
  receipt) in `0x1400`, the failure details in `0x1401` and the node in `0x1403`.
- A pool that does not serve a subscriber (the 5G module for one the UDM does not know, or one
  without SBI support) hands the message to the route's next pool in the same attempt
  (`smscgw_path_fallback_total`).
- Pools have a `path` (`smpp`, `map`, `diameter`): what is behind them. `map` and `diameter` need
  `response_after_delivery`; the gateway refuses others.
- `pipeline_stage_messages_total` has a `path` label (smpp, map, diameter, smsf, ipsmgw, smsrouter,
  5g, device, none). Sum over it for the previous series.
- Admin UI: page **5G core**, dashboard widgets `idnteq-smsc-paths` and `idnteq-smsc-core`, pool
  path in the pool form; the manifest lists them.

### Admin UI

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

### Access

- Roles viewer, operator and admin, enforced by the admin API. Users can be managed in the UI.
- Audit log of every change and sign-in (`GW_AUDIT_RETENTION_DAYS`).
- Sessions in an HttpOnly SameSite=Strict cookie; a first password must be changed; tokens
  issued before a password change stop working; sign-in attempts are limited per address.
- Request bodies limited to 1 MiB. REST message reads are scoped to the API key that sent them.

### Security

- Pool passwords are sealed in the store with AES-256-GCM under a key from `GW_SECRET_KEY_FILE`
  (or `secret.key` in the data directory, made at the first start). The admin API never returns
  them. A stored pool with a plain text password (from an earlier version) or one that does not
  open with the key is left out at start with an error in the log; create it again (the admin
  API, the bootstrap file and `GW_SMSC_*` do so by name).
- HTTP callbacks (MO routes with an http target, the REST `callback_url`) cannot reach loopback,
  private, link-local, unspecified or other internal addresses unless `GW_CALLBACK_ALLOW` lists
  them. The URL is checked when it is set (the request is refused) and the address at every
  connection, so DNS rebinding does not get around it. Redirects are not followed, and a proxy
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

### Removed

- The WebSocket feed of the old UI (replaced by server-sent events at `/admin/api/live`).
- `GW_BLACKLIST_FILE`: blocked numbers are kept in the store and managed on the Filters page. To
  move a list over, paste it into Block numbers or import it as `filters.numbers` in a
  configuration file. The gateway does not start while the variable is set; the error says how
  to move the list.
- Metric `smscgw_blacklisted_total`, replaced by `smscgw_filtered_total{filter}` (`number`,
  `sender`, `keyword`).
- Package `proto/smscv1` (USSD and management gRPC definitions) and the gRPC dependency. Nothing in
  go-smsc used them: network gateways connect over SMPP. ss7-gateway keeps its own definitions.
