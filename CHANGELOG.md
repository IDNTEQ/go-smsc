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

### IDNTEQ console

- Manifest at `/.well-known/idnteq.json`, embedded mode, proxy prefix support and the console's
  signed user header (`GW_IDENTITY_SECRET_FILE`, `GW_INSTANCE`).
- `GW_MODE` (`lab` or `production`) shown in the UI.

### Removed

- The WebSocket feed of the old UI (replaced by server-sent events at `/admin/api/live`).
