# Changelog

## Unreleased (0.6.0)

### Admin UI

- New admin UI on the IDNTEQ admin kit, embedded in the binary: no CDN and no JavaScript build.
  It replaces the earlier UI.
- Every object has its own page and address: ESME accounts, sessions, next-hop pools, routes,
  queues, messages, audit log, API keys, devices and users.
- Edit pools (the pool reconnects with the new settings and keeps the old one when that fails)
  and MT and MO routes, with a route test.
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

### IDNTEQ console

- Manifest at `/.well-known/idnteq.json`, embedded mode, proxy prefix support and the console's
  signed user header (`GW_IDENTITY_SECRET_FILE`, `GW_INSTANCE`).
- `GW_MODE` (`lab` or `production`) shown in the UI.

### Removed

- The WebSocket feed of the old UI (replaced by server-sent events at `/admin/api/live`).
