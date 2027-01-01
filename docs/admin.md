# Admin UI and admin API

go-smsc serves its management pages, the admin API and the dashboard widgets on `GW_HTTP_ADDR`
(default `:8080`). Everything is embedded in the binary: no CDN, no separate web server, so it
works on networks without internet access.

| Address | What | Sign-in |
| --- | --- | --- |
| `/admin/` | the admin UI (pages below) | yes |
| `/admin/api/…` | the admin API (JSON) | yes |
| `/admin/api/live` | live snapshot for the dashboard, server-sent events every 2 s | yes |
| `/ui/widgets.js` | the dashboard widgets, custom elements | no (holds no data) |
| `/.well-known/idnteq.json` | the manifest for the IDNTEQ console | no |
| `/` | redirects to `admin/` | |

## Pages

Every object has its own address, so a link can point at one account or one pool.

| Page | Address | What you can do | Least role |
| --- | --- | --- | --- |
| Dashboard | `/admin/` | session orbit, queue tower, session events, throttling; pick an ESME or a pool for its details | viewer |
| ESME accounts | `/admin/accounts`, `/admin/accounts/<system_id>` | create, edit, enable or disable, delete; per account its sessions, queue and recent messages | viewer (changes: admin) |
| Sessions | `/admin/sessions` | the clients bound now; kick a session | viewer (kick: operator) |
| Next-hop pools | `/admin/pools`, `/admin/pools/<name>` | create, edit (reconnects with the new settings, keeps the old pool when that fails), delete; live window and rate | viewer (changes: admin) |
| Routes | `/admin/routes` | MT and MO routes: create, edit, delete; route test ("which pool would this number take now") | viewer (changes: admin) |
| Queues | `/admin/queues` | per account: ready, waiting to retry, waiting for coverage, receipts to deliver; pause, resume, purge | viewer (actions: operator) |
| Messages | `/admin/messages` | search the message log by account, status, numbers and time; a refused message shows why, and a message with a callback how that is | viewer |
| CDRs | `/admin/cdrs` | records for billing per account, with a summary and a CSV download; how long they are kept and what is charged | viewer or billing (settings: admin) |
| Filters | `/admin/filters` | blocked numbers; sender ID and keyword rules; check whether a message would pass | viewer (numbers: operator, rules: admin) |
| Audit log | `/admin/audit` | who changed what, and every sign-in | viewer |
| API keys | `/admin/keys` | REST API keys: create (shown once), revoke | admin |
| Devices | `/admin/devices` | device route tokens: create (shown once), revoke; live connection | viewer (changes: admin) |
| Users | `/admin/users` | users and roles, reset a password | admin |
| Configuration | `/admin/config` | export the configuration to a file; import one with a preview of its changes | admin |
| Your password | `/admin/password` | change your own password (with the current one); not shown to users the console signs in | viewer |

## Roles

The same three roles as every IDNTEQ product, enforced by the API (the UI only hides what a role
cannot do):

- **viewer** sees every page except users, API keys and configuration.
- **operator** also kicks sessions, pauses, resumes and purges queues, and blocks and unblocks
  numbers.
- **admin** also changes configuration: accounts, pools, routes, filter rules, settings, API keys,
  devices and users, and exports and imports it.

go-smsc has one role of its own, **billing**: it sees the CDRs page (records, summary, CSV
download and the settings) and nothing else. Give it to a local user on the Users page, or in the
IDNTEQ console as the user's product role for go-smsc.

## Signing in

- **Own users.** On the first start with an empty store go-smsc creates the user `admin` with a
  random password, printed once in the log. It must be changed at the first sign-in, as must the
  first password of every user an admin creates. Ten wrong passwords from one address within a
  minute pause sign-in for that address until the minute ends; a wrong current password on the
  password page counts the same.
- **Session.** Signing in sets an HttpOnly, SameSite=Strict cookie (Secure over HTTPS) holding a
  token signed with `GW_JWT_SECRET`, valid 24 hours. Changing a password ends the sessions
  opened before it. Set `GW_JWT_SECRET` in production; without it every restart signs everyone
  out.
- **Scripts.** `POST /admin/api/login` also returns the token; send it as
  `Authorization: Bearer <token>`. A token from a user who must change the password only allows
  the password change.
- **IDNTEQ console.** Behind the console, the console signs its user in: it forwards the user and
  role in a signed `X-Idnteq-Identity` header (HS256, 60 seconds). go-smsc trusts it only when
  `GW_IDENTITY_SECRET_FILE` names a file with the shared key and the token is for this instance
  (`GW_INSTANCE`). Without the setting the header is ignored.

## Audit log

Every change made through the admin API is recorded with the time, user, role, how they signed
in (own user, token or console), the address, the action, the object and what changed
(`max_tps 50 → 100`; secrets show only as "changed"). Sign-ins and failed sign-ins are recorded
too. Entries cannot be changed through the API; they are removed after `GW_AUDIT_RETENTION_DAYS`
(default 400).

## Filters

Every submit passes the filters, from an SMPP account or the REST API, before it is accepted:

- **Blocked numbers**: a message to a listed number is refused with `ESME_RINVDSTADR`. The
  number is compared as digits (a leading `+` and spaces do not count). Operators keep this list;
  a large list is best loaded with a configuration import.
- **Sender IDs**: a message from a listed sender ID is refused with `ESME_RINVSRCADR`. A rule is
  a sender ID (case does not count) or digits ending in `*` for every number that starts with
  them.
- **Keywords**: a text message containing a listed word or phrase is refused with
  `ESME_RSUBMITFAIL`. A rule matches whole words (default) or anywhere in the text; case and the
  spaces between words do not count. Only text is checked (GSM 7-bit, Latin-1, IA5 and UCS-2;
  8-bit data such as SIM OTA is not), and each part of a long message on its own.

A sender ID or keyword rule can leave out accounts (`except`, by system_id; `rest-api` for the
REST API). A refused message is in the message log as `rejected` with the reason, in the CDRs,
and counted in `smscgw_filtered_total{filter="number|sender|keyword"}`. The REST API answers 422
with the reason.

The filters live in the store and apply at once. The earlier `GW_BLACKLIST_FILE` is gone: to move
a list over, paste it into Block numbers or put it in a configuration file under
`filters.numbers` and import it. The gateway does not start while `GW_BLACKLIST_FILE` is set.

## Configuration export and import

`GET /admin/api/config/export` returns the running configuration as one JSON file
(`format` `go-smsc-config`, `version` 1): `settings`, `accounts`, `pools`, `mt_routes`,
`mo_routes` and `filters` (`numbers`, `senders`, `keywords`). Users, API keys and device tokens
are not in it.

No secret is in clear. An account's password hash and a pool's password are sealed with this
gateway's secret key (`GW_SECRET_KEY_FILE`) in `password_sealed`, so they open only on a gateway
with the same key. To move a configuration to a gateway with another key, give the password in
clear as `password` in the file instead (or `password_env` for a pool). An existing account or
pool whose sealed password does not open keeps its current one, with a warning.

An import sets each section the file has to what the file lists: it creates, changes and deletes.
A section the file leaves out (or sets to null) stays as it is. `POST config/preview` with the
file checks it and returns the changes, errors and warnings, and `base`, the fingerprint of the
running configuration. `POST config/apply` with `{"config": <file>, "base": "<base>"}` makes the
changes, but only while the configuration is still the one the preview was made for (otherwise
409: preview again). Pools come first, since a pool must bind to its next hop: a pool that
fails to connect stops the import before anything else changed. Sessions of accounts the import
deletes or disables are closed. An export and an import are each one audit entry.

## CDRs

go-smsc writes a CDR for every submit and every delivery receipt:

| `event` | `outcome` | When |
| --- | --- | --- |
| `submit` | `accepted` | the next hop accepted it |
| `submit` | `rejected` | go-smsc refused it (filters, address rules, rate limit) |
| `submit` | `failed` | it failed before the next hop accepted it |
| `delivery` | `delivered` | the receipt says delivered |
| `delivery` | `failed` | the receipt says not delivered (`status` holds its state) |

Each record has the account (system_id, or `rest-api`), the numbers, the MT route prefix and pool
that carried it, the message ids, the receipt's status, the reason of a refusal, and the cost:
the account's `cost_per_sms` on the accepted submit, or on the delivered receipt when the setting
`cdr_charge_on` is `delivery`; other records cost 0.

`GET /admin/api/cdrs` lists them newest first (`from`, `to`, `account`, `event`, `outcome`,
`before`, `limit`; `from` and `to` are RFC 3339 times or dates, `to` is not included).
`GET cdrs/summary` sums them per account. `GET cdrs/export` downloads the same filter as CSV,
oldest first, and is recorded in the audit log. CDRs are kept for `cdr_retention_days` (default
90; 0 writes none and deletes the ones there), set on the CDRs page or `PUT /admin/api/settings`.

## Queues

The queue keeps every accepted message in the database until it has an outcome:

- **ready**: accepted, waiting for a free slot in a next-hop window;
- **waiting to retry**: the last attempt failed for a reason that may pass;
- **waiting for coverage**: the handset was absent; the message waits for an alert or the next
  scheduled attempt ([delivery-retry.md](delivery-retry.md));
- **receipts to deliver**: receipts and MO for a client that is not bound now.

**Pause** stops sending an account's queued messages; new submits from it are still accepted and
stored. **Resume** sends them again. **Purge** removes the account's queued messages; each ends as
failed and the client gets a failure receipt where it asked for one. Messages already handed to a
pool are not affected. Pauses survive a restart.

## The IDNTEQ console

go-smsc implements version 2 of the IDNTEQ product integration contract:

- the manifest at `/.well-known/idnteq.json` lists its pages and widgets;
- `/ui/widgets.js` serves `idnteq-smsc-orbit`, `idnteq-smsc-queue-tower`, `idnteq-smsc-throttle`
  and `idnteq-smsc-events`; they read `<base>admin/api/live` and style themselves only with the
  shared design tokens;
- pages work under the console's proxy prefix (`X-Forwarded-Prefix`) and, opened inside the
  console (`X-Idnteq-Embed: 1` or `?embed=1`), leave out their own navigation;
- the signed identity header, above, with the product role (version 2): a user whose product
  role for go-smsc is `billing` gets that role instead of the console role; a product role
  go-smsc does not know makes it ignore the header. The CDRs page in the manifest lists
  `billing` in `roles`.

The console's config names the instance with the same id as `GW_INSTANCE`, its URL, and the
metrics URL (`GW_METRICS_ADDR` serves `/metrics` on its own port).

## The admin kit

The look comes from the IDNTEQ admin kit, vendored in `gateway/webui/kit/` (its version is in
`kit/VERSION`). It holds the design tokens, plain CSS components, the admin shell and the widget
base class, as plain ES modules: go-smsc needs no JavaScript build. Do not edit the copy; replace
it with a newer kit.

## Admin API

JSON over HTTP under `/admin/api`. Errors are `{"error": "..."}` with a 4xx or 5xx status.
Request bodies are limited to 1 MiB.

| Method and path | Role | What |
| --- | --- | --- |
| `POST login`, `POST logout`, `GET me` | | sign in, sign out, who am I |
| `GET stats` | viewer | counters |
| `GET live` | viewer | server-sent events, `snapshot` every 2 s |
| `GET connections`, `GET connections/{id}` | viewer | bound sessions |
| `DELETE connections/{id}` | operator | kick the sessions of a system_id |
| `GET/POST connconfigs`, `GET/PUT/DELETE connconfigs/{system_id}` | viewer / admin | ESME accounts |
| `GET/POST pools`, `GET/PUT/DELETE pools/{name}` | viewer / admin | next-hop pools; passwords are never returned |
| `GET/POST routes/mt`, `PUT/DELETE routes/mt/{prefix}` | viewer / admin | MT routes |
| `GET routes/mt/resolve?msisdn=` | viewer | route test |
| `GET/POST routes/mo`, `PUT/DELETE routes/mo/{dest[:source]}` | viewer / admin | MO routes |
| `GET queues` | viewer | queues per account |
| `POST queues/{account}/pause`, `resume`, `purge` | operator | queue actions |
| `GET messages` | viewer | message log (`conn_id`, `status`, `from`, `to`, `after`, `before`, `limit`) |
| `GET filters` | viewer | how many numbers and rules there are |
| `GET filters/numbers` | viewer | blocked numbers (`q` digits, `after`, `limit`) |
| `POST filters/numbers`, `DELETE filters/numbers/{number}` | operator | block numbers (`numbers`, `note`; at most 10000), unblock one |
| `GET/POST filters/senders`, `PUT/DELETE filters/senders/{id}` | viewer / admin | sender ID rules (`pattern`, `except`, `note`) |
| `GET/POST filters/keywords`, `PUT/DELETE filters/keywords/{id}` | viewer / admin | keyword rules (`pattern`, `match` word or contains, `except`, `note`) |
| `POST filters/check` | viewer | would `account`, `from`, `to`, `text` pass |
| `GET cdrs`, `GET cdrs/summary`, `GET cdrs/export` | viewer or billing | CDRs, totals per account, CSV |
| `GET settings` | viewer or billing | `cdr_retention_days`, `cdr_charge_on` |
| `PUT settings` | admin | change them |
| `GET config/export`, `POST config/preview`, `POST config/apply` | admin | configuration export and import |
| `GET audit` | viewer | audit log (`limit`, `before`, `user`, `q`) |
| `GET/POST apikeys`, `DELETE apikeys/{id}` | admin | REST API keys |
| `GET/POST devices`, `DELETE devices/{id}` | viewer / admin | device tokens |
| `GET/POST users`, `PUT/DELETE users/{name}` | admin | users and roles |
| `PUT users/{name}/password` | self or admin | change your own password (`old_password` required) or, as an admin, reset another user's |
