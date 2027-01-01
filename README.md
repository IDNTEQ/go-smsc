# go-smsc

An SMPP 3.4 / 5.0 library and SMSC gateway for Go.

Four packages, one module:

- **`smpp/`** — SMPP client library with connection pooling, windowed flow control, and TLS
- **`gateway/`** — Embeddable SMSC gateway with MSISDN-sticky routing, store-and-forward, REST API, admin UI, and prefix-based routing
- **`mocksmsc/`** — Mock SMSC server for testing
- **`sbi/`** — 5G service based interface for SMS: HTTP/2 client, NRF, UDM, SMSF, IP-SM-GW and SMS-IWMSC operations, RP and CP layer

Plus a standalone binary: **`cmd/smsc-gateway/`**

[![CI](https://github.com/IDNTEQ/go-smsc/actions/workflows/ci.yml/badge.svg)](https://github.com/IDNTEQ/go-smsc/actions/workflows/ci.yml)

## Requirements

- Go 1.26 or later

## Install

```bash
go get github.com/idnteq/go-smsc/smpp      # SMPP library only
go get github.com/idnteq/go-smsc/gateway    # embeddable gateway
go get github.com/idnteq/go-smsc/mocksmsc   # mock SMSC for tests
```

## SMPP Library

A production-grade SMPP 3.4 / 5.0 client with connection pooling, windowed backpressure, automatic reconnection, TLS, and OpenTelemetry instrumentation.

### Quick Start

```go
package main

import (
    "context"
    "log"

    "github.com/idnteq/go-smsc/smpp"
    "go.uber.org/zap"
)

func main() {
    logger, _ := zap.NewProduction()
    ctx := context.Background()

    // Two SMPP connections. Set what your operator allows (docs/tuning.md)
    cfg := smpp.Config{
        Host:     "smsc.example.com",
        Port:     2775,
        SystemID: "myapp",
        Password: "secret",
    }
    poolCfg := smpp.PoolConfig{Connections: 2, WindowSize: 10, MaxTPS: 50}

    pool := smpp.NewPool(cfg, poolCfg, func(src, dst string, esm byte, body []byte) {
        log.Printf("Received deliver_sm from %s", src)
    }, logger)

    if err := pool.Connect(ctx); err != nil {
        log.Fatal(err)
    }
    defer pool.Close()

    // Submit a message
    resp, err := pool.Submit(&smpp.SubmitRequest{
        DestAddr:   "+27821234567",
        SourceAddr: "MyApp",
        Payload:    []byte("Hello, world!"),
    })
    if err != nil {
        log.Fatal(err)
    }
    log.Printf("Message ID: %s", resp.MessageID)
}
```

### Features

- **Connection pooling** — round-robin across N connections with automatic reconnection
- **Windowed flow control** — per-connection submit windows and an even rate limit (`MaxTPS`) prevent overloading the SMSC
- **TLS** — optional TLS with custom `tls.Config`
- **DLR parsing** — `ParseDLRReceipt()` handles real-world SMSC receipt format variations
- **OpenTelemetry** — built-in metrics for deliver queue depth, backpressure, and drops
- **Pure Go** — `CGO_ENABLED=0` compatible, no C dependencies

## SMSC Gateway

A standalone SMSC gateway that sits between SMPP clients and upstream SMSCs. Accepts SMPP connections on the northbound side, forwards messages via SMPP pools on the southbound side.

```
 Client 1 ──┐                         ┌──> SMSC (MNO 1)
 Client 2 ──┤── SMPP ──> Gateway ─────┤──> SMSC (MNO 2)
 Client N ──┘             │            └──> Mock SMSC
                    REST API (HTTP)
                    Admin UI
                    Prometheus
```

### Run with Docker

It needs a PostgreSQL database, version 15 or newer ([docs/postgresql.md](docs/postgresql.md));
[deploy/compose.yaml](deploy/compose.yaml) starts both. No image is published; build it from the repository. `bootstrap.json` names the next-hop SMSC and
the route to it:

```json
{
  "pools": [
    {"name": "smsc", "host": "smsc.example.com", "port": 2775, "system_id": "myapp",
     "password_env": "SMSC_PASSWORD", "connections": 2, "window_size": 10, "max_tps": 50, "interface_version": "3.4"}
  ],
  "mt_routes": [{"prefix": "*", "strategy": "failover", "pools": [{"name": "smsc"}]}]
}
```

```bash
openssl rand -hex 32 > secret.key   # seals the pool passwords in the database; keep a copy
docker build -f cmd/smsc-gateway/Dockerfile -t smsc-gateway .
docker run --stop-timeout 75 -p 2776:2776 -p 8080:8080 -p 9090:9090 \
  -e GW_DATABASE_URL=postgres://smsc:its-password@db:5432/smsc \
  -v "$PWD/secret.key:/etc/smsc/secret.key:ro" -e GW_SECRET_KEY_FILE=/etc/smsc/secret.key \
  -v "$PWD/bootstrap.json:/etc/smsc/bootstrap.json:ro" -e GW_BOOTSTRAP_FILE=/etc/smsc/bootstrap.json \
  -e SMSC_PASSWORD=secret \
  -e GW_BOOTSTRAP_CLIENTS=esme1:its-password \
  smsc-gateway
```

### Stopping

On SIGTERM or SIGINT the gateway takes no new messages (`submit_sm` gets `ESME_RSYSERR`, REST gets 503) and hands no more to
the next hops. Clients stay bound, so receipts and MO still reach them.

- **With a next hop, no result yet:** the gateway waits, at most `GW_DRAIN_TIMEOUT_SEC` (60). One delivery through a protocol
  gateway such as ss7-gateway takes up to 50 seconds. Its receipt follows the result and is sent only once, so the gateway
  waits for that too, at most 3 seconds.
- **Not with a next hop yet:** they stay in the store and go out after the restart.
- **At the limit** the log says for which clients and pools messages were still in progress, how many, and since when. Their
  outcome is unknown: the client gets an `UNKNOWN` receipt and they are not sent again
  ([unknown outcomes](docs/delivery-retry.md#unknown-outcomes)).
- **A second signal** ends the wait and exits at once. Everything is in the store. If the receipt of a delivered message was
  still on its way, the client gets a `DELIVRD` one from the gateway after the restart ([delivery retries](docs/delivery-retry.md#stop-and-crash)).

After the wait the gateway needs up to 15 seconds to close everything, and it must not be killed before that:

| | Its limit | With the default of 60 |
|---|---|---|
| Docker | 10 s unless set | too short: `--stop-timeout 75`, or `stop_grace_period: 75s` as in [deploy/compose.yaml](deploy/compose.yaml) |
| systemd | `TimeoutStopSec`, 90 s unless set | fits; set in [deploy/smsc-gateway.service](deploy/smsc-gateway.service) |
| Kubernetes | `terminationGracePeriodSeconds`, 30 unless set | too short: 75 |

A killed gateway loses nothing either: a message is accepted only once it is in the database.

### Run from Source

```bash
GW_DATABASE_URL=postgres://smsc:secret@localhost:5432/smsc go run ./cmd/smsc-gateway
```

### Next hops

The gateway connects only to the pools it is given: in the bootstrap file, in the admin UI, or with
the admin API. The file's pools are created when no pool of that name is stored, its routes are
created or replaced by prefix at every start, and a field the gateway does not know is an error. The
pool fields are `name`, `host`, `port`, `system_id`, `password` or `password_env` (the name of an
environment variable), `connections` (default 1), `window_size` (messages waiting for an answer per
connection, default 10), `max_tps` (messages per second over all connections: the rate agreed with
the operator, required, 0 for no limit; [docs/tuning.md](docs/tuning.md)), `enquire_link_sec` (seconds between two
`enquire_link`, 5 to 600, default 15), `bind_mode` (`transceiver`, `transmitter`,
`receiver`), `interface_version` (`3.4`, `5.0`), `source_addr` with `source_addr_ton` and
`source_addr_npi`, `tls_enabled`, and the settings of
[docs/delivery-retry.md](docs/delivery-retry.md).

A pool whose SMSC cannot be reached at start is tried again every 5 seconds, whether it comes from the
store or from the file. Until it connects it is listed as down and can be edited or deleted.

A gateway without pools or MT routes starts, connects to nothing and waits for an admin to add them.
The log has a warning, the dashboard a notice, and `GET /admin/api/stats` lists what is missing in
`setup`. A message that no MT route matches, or whose pools are all down, gets a failure receipt
after its retries. The message log says why, and `smscgw_route_resolutions_total{type="mt"}` counts
each such attempt as `no_route` or `pool_down`.

How to choose window, connections and rate, and how to find what holds messages back:
[docs/tuning.md](docs/tuning.md); for several systems in a row: [docs/tuning-chain.md](docs/tuning-chain.md).

### Build Static Binary

```bash
CGO_ENABLED=0 go build -o smsc-gateway ./cmd/smsc-gateway
```

### Gateway Features

- **MSISDN-sticky routing** — DLR and MO always route back to the client that submitted
- **Store-and-forward** — every message is in PostgreSQL before it is acknowledged ([docs/postgresql.md](docs/postgresql.md))
- **Prefix-based MT routing** — route messages to different SMSCs by MSISDN prefix
- **MO routing** — route incoming messages to specific clients by pattern
- **REST API** — HTTP API for SMS submission with DLR webhook callbacks
- **Admin UI** — management pages for accounts, sessions, pools, routes, queues, messages, users and the audit log, plus a live dashboard; all embedded in the binary, nothing loaded from outside ([docs/admin.md](docs/admin.md))
- **Roles and audit log** — viewer, operator and admin, enforced by the admin API, plus a billing role that sees only the CDRs; every change recorded with who made it
- **Filters** — blocked numbers, sender ID rules and keyword rules for every submit, managed in the admin UI ([docs/admin.md](docs/admin.md#filters))
- **CDRs** — a record per submit and delivery receipt with account, route, pool and cost, with a CSV download for billing ([docs/admin.md](docs/admin.md#cdrs))
- **Configuration export and import** — the whole configuration as one file, passwords sealed; an import shows its changes before it applies them
- **IDNTEQ console** — a manifest, dashboard widgets and signed sign-in for the IDNTEQ console; go-smsc works the same without it
- **API key auth** — SHA-256 hashed API keys with per-key rate limits
- **Admin auth** — bcrypt passwords, sessions in an HttpOnly cookie, sign-in limits
- **TLS** — optional TLS for both SMPP and HTTP
- **Prometheus metrics** — 20+ gauges and counters, plus the stage metrics that every process of a message chain shares: how full the gateway is and how each message left it ([docs/stage-metrics.md](docs/stage-metrics.md))
- **Retry with backoff** — automatic retry for failed southbound submits
- **Delivery retries** — schedule, alert-triggered retry and outcome handling for SMSCs without a message store ([docs/delivery-retry.md](docs/delivery-retry.md))
- **Rate limiting** — messages per second per client and per next hop; a slow next hop holds up only its own messages
- **Graceful shutdown** — messages that are with a next hop finish, the others stay stored and go out after the restart ([stopping](#stopping))
- **Device route** — a handset app with a SIM in a PC/SC reader acts as the SMSC for one MSISDN over a WebSocket (SMS-PP download, MO, BIP tunnel)
- **5G service based SMS** — SMS-GMSC and SMS-IWMSC of a 5G core (TS 23.540): NRF registration and discovery, routing information from the UDM, MT to the IP-SM-GW or SMSF over HTTP/2, MO from them, alerts from the UDM; per subscriber with fallback to MAP or Diameter ([docs/5g.md](docs/5g.md))
- **Delivery paths** — per route and prefix: SMPP to an SMSC, MAP via ss7-gateway, Diameter via the Diameter gateway (both SMPP 5.0 with answers after the delivery), the 5G core, the device route

### Embed in Your Application

```go
package main

import (
    "context"
    "os/signal"
    "syscall"
    "time"

    "github.com/idnteq/go-smsc/gateway"
    "go.uber.org/zap"
)

func main() {
    logger, _ := zap.NewProduction()
    ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
    defer stop()

    cfg, err := gateway.LoadConfig() // reads the GW_* variables
    if err != nil {
        logger.Fatal("configuration", zap.Error(err))
    }
    metrics := gateway.NewMetrics(cfg.InstanceName())
    store, err := gateway.NewMessageStore(cfg.DataDir, logger)
    if err != nil {
        logger.Fatal("store", zap.Error(err))
    }
    defer store.Close()

    router := gateway.NewRouter(store, metrics, cfg, logger)
    accounts := gateway.NewConnectionConfigStore(store) // the SMPP clients that may bind
    if _, err := gateway.BootstrapClients(accounts, cfg.BootstrapClients); err != nil {
        logger.Fatal("accounts", zap.Error(err))
    }
    server := gateway.NewServer(cfg, accounts, metrics, logger)
    server.SetRouter(router)
    router.SetServer(server)

    // Next hops, and the routes to them
    agreedTPS := 50 // messages per second, as agreed with the operator
    pools := gateway.NewPoolManager(router.HandleDeliver, logger)
    router.SetPoolManager(pools)
    defer router.StopDeliveries() // after the pools, before the store
    defer pools.Close()
    if err := pools.Add(ctx, &gateway.SouthboundPoolConfig{
        Name: "smsc", Host: "smsc.example.com", Port: 2775,
        SystemID: "myapp", PasswordEnv: "SMSC_PASSWORD", InterfaceVersion: "3.4", MaxTPS: &agreedTPS,
    }); err != nil {
        logger.Fatal("pool", zap.Error(err))
    }
    router.SetMTRoutes([]*gateway.MTRoute{{
        Prefix: "*", Strategy: "failover", Pools: []gateway.RoutePool{{Name: "smsc"}},
    }})
    if err := router.RecoverDeliveries(); err != nil {
        logger.Fatal("queued messages", zap.Error(err))
    }
    router.StartForwardWorkers(cfg.ForwardWorkers)
    go router.RunSubmitRetryLoop(ctx, time.Second)
    go router.RunRetryLoop(ctx, cfg.RetryInterval, cfg.MaxRetryAge)

    if err := server.Start(); err != nil {
        logger.Fatal("listener", zap.Error(err))
    }
    defer server.Stop()

    <-ctx.Done()
    server.StopAccepting()
    router.Drain(time.Duration(cfg.DrainTimeoutSec)*time.Second, nil) // what is with a pool finishes
}
```

### REST API

Submit SMS via HTTP:

```bash
# Submit a single message
curl -X POST http://localhost:8080/api/v1/sms \
  -H "Authorization: Bearer sk_live_..." \
  -H "Content-Type: application/json" \
  -d '{"to": "+27821234567", "from": "MyApp", "body": "Hello!"}'

# Query message status
curl http://localhost:8080/api/v1/sms/{id} \
  -H "Authorization: Bearer sk_live_..."

# A message a filter refuses gets 422 with {"status": "rejected", "reason": ...}

# Batch submit
curl -X POST http://localhost:8080/api/v1/sms/batch \
  -H "Authorization: Bearer sk_live_..." \
  -H "Content-Type: application/json" \
  -d '{"messages": [{"to": "+27821234567", "body": "Hello!"}]}'
# 503: the callback hosts could not be looked up within 10 seconds; no message was accepted
```

With a `callback_url` (per message or per batch) the receipt is sent there as a `POST`:

```json
{"event":"dlr","id":"06HD46DFOG...","status":"DELIVRD","to":"+27821234567","from":"MyApp","reference":"...","timestamp":"..."}
```

Answer 2xx within 10 seconds, best before you process it. Anything else is an error, and the callback comes again after 5
seconds, 30 seconds and 3 minutes, over a restart too. After the fourth failed attempt it is given up. A callback can come
twice, so use the `id` to recognise it. The order is not guaranteed. The message log shows the state as `callback` (`waiting`,
`delivered`, `failed`) and the last error as `callback_reason`. What a slow or hanging target means for the others is in
[docs/tuning.md](docs/tuning.md#slow-and-hanging-webhooks).

### Device route

A device is a desktop app that plays the phone for a SIM in a local card reader. It keeps one
WebSocket (`/device/v1`, subprotocol `smsc-device.v1`) open to the gateway's device listener.
An MT route to the reserved pool `device` delivers `submit_sm` for the device's MSISDN as an
SMS-DELIVER to the app; the result comes back as a receipt with the card's
SMS-DELIVER-REPORT in TLV `0x1400` (like ss7-gateway). Short messages the card sends go north
as MO `deliver_sm`, and BIP channels the card opens can be tunnelled to allow-listed targets.
The protocol, limits and close codes are in [docs/device-protocol.md](docs/device-protocol.md).

```bash
# Listener: TLS, or plaintext on loopback / GW_DEVICE_PLAINTEXT_CIDRS only
GW_DATABASE_URL=postgres://smsc:secret@localhost:5432/smsc GW_DEVICE_ADDR=127.0.0.1:8812 GW_DEVICE_TUNNEL_TARGETS=127.0.0.1:8443 ./smsc-gateway

# Admin JWT, then a device token (shown once; only its SHA-256 is stored)
JWT=$(curl -s -X POST http://localhost:8080/admin/api/login   -d '{"username":"admin","password":"..."}' | jq -r .token)
curl -s -X POST http://localhost:8080/admin/api/devices -H "Authorization: Bearer $JWT"   -d '{"name":"lab card 96","msisdn":"99910000096","iccid":"89999010000000000996"}'
curl -s http://localhost:8080/admin/api/devices -H "Authorization: Bearer $JWT"
curl -s -X DELETE http://localhost:8080/admin/api/devices/dev_... -H "Authorization: Bearer $JWT"
```

Route the number with an MT route `{"prefix":"99910000096","pools":[{"name":"device"}]}`
(admin API or `GW_BOOTSTRAP_FILE`). The bootstrap file can also list devices by
`token_sha256` (`printf %s "$TOKEN" | sha256sum`).

### 5G service based SMS

With `GW_5G_SBI_ADDR` set, go-smsc is also the SMS-GMSC and SMS-IWMSC of a 5G core: the built-in
pool `5g` asks the UDM which SMSF or IP-SM-GW serves a subscriber (Nudm_UECM_SendRoutingInfoForSM),
delivers with MtForwardSm (Nipsmgw_SMService, Nsmsf_SMService; IMS first, then NAS, configurable),
and serves MoForwardSm (Niwmsc_SMService) for MO. It registers with the NRF and discovers its peers
there, or uses static peers. Results map to the same SMPP 5.0 codes and optional parameters as
ss7-gateway's, so retries, alerts (from UDM event notifications) and receipts with the OTA proof of
receipt (`0x1400`) work the same. A subscriber the 5G core does not serve goes to the route's next
pool, e.g. MAP:

```bash
GW_DATABASE_URL=postgres://smsc:secret@localhost:5432/smsc GW_5G_SBI_ADDR=127.0.10.20:7777 GW_5G_SC_ADDRESS=99990000001 GW_5G_SBI_OPEN=true \
GW_5G_NRF_URI=http://127.0.10.10:7777 GW_5G_PEER_SCHEME=http ./smsc-gateway
# MT route: {"prefix":"*","strategy":"failover","pools":[{"name":"5g"},{"name":"ss7"}]}
```

Specifications, operations, configuration and limitations: [docs/5g.md](docs/5g.md). The `sbi/`
package holds the protocol side (HTTP/2 client, multipart bodies, NRF, UDM, SMSF, IP-SM-GW, RP and
CP layer) and can be used on its own.

### Configuration

All settings come from environment variables (`GW_5G_*` for the 5G module:
[docs/5g.md](docs/5g.md#configuration)). An empty variable counts as unset. The gateway does not
start when a value cannot be used, a required setting is missing, or a variable of an earlier
version is set; the error names all of them at once, without their values.

| Variable | Default | Description |
|----------|---------|-------------|
| `GW_DATABASE_URL` | required | PostgreSQL database for messages and settings: `postgres://user:password@host:5432/database` ([docs/postgresql.md](docs/postgresql.md)) |
| `GW_LISTEN_ADDR` | `:2776` | Northbound SMPP listen address |
| `GW_SERVER_SYSTEM_ID` | `smscgw` | system_id in the bind responses to clients. A client that binds with SMPP 5.0 also gets `sc_interface_version` |
| `GW_BOOTSTRAP_CLIENTS` | | Client accounts to create at the start if they do not exist: `system_id:password`, comma-separated. Every SMPP client needs an account; more settings are in the admin UI |
| `GW_BOOTSTRAP_FILE` | | JSON file with next-hop pools, MT routes and devices ([Next hops](#next-hops)) |
| `GW_INSTANCE` | the SMPP listen address | Name of this gateway: the `instance` label of the stage metrics, the manifest, and the audience of console sign-ins. A restart under the same name takes over the messages at once, under another one after 15 seconds. Every one of [several gateways](docs/postgresql.md#several-gateways) needs a name of its own. Without a host in the listen address, the host name is used |
| `GW_MODE` | `production` | `lab` or `production`, shown as a badge in the admin UI |
| `GW_HTTP_ADDR` | `:8080` | REST API and admin UI address |
| `GW_HTTP_TLS_CERT`, `GW_HTTP_TLS_KEY` | | TLS of the REST API and admin UI. The SMPP certificate is not used for them |
| `GW_HTTP_PLAINTEXT` | `false` | Needed to serve HTTP without TLS while the SMPP listener has it (`GW_TLS_CERT`), for example behind a proxy that ends TLS |
| `GW_TLS_CERT`, `GW_TLS_KEY` | | TLS of the northbound SMPP listener |
| `GW_METRICS_ADDR` | `:9090` | Prometheus metrics address |
| `GW_JWT_SECRET` | | Signs admin sessions. Without it a random key is used: a restart signs everyone out, and a sign-in counts at one instance only |
| `GW_IDENTITY_SECRET_FILE` | | Key shared with the IDNTEQ console; when set, the console's signed user header is accepted ([docs/admin.md](docs/admin.md)) |
| `GW_SECRET_KEY_FILE` | | Key (32 bytes or more; `openssl rand -hex 32`) that seals the passwords of next-hop pools in the database (AES-256-GCM). Without it a pool with a password cannot be stored. The gateway does not start with another key than the one the database was used with first |
| `GW_AUDIT_RETENTION_DAYS` | `400` | Days the audit log is kept |
| `GW_CALLBACK_ALLOW` | | Internal addresses HTTP callbacks may reach (MO routes with an http target and the REST `callback_url`), comma-separated: addresses, networks (`10.1.0.0/16`) or host names. Public addresses need no entry; loopback, private, link-local (`169.254.169.254` too), unspecified, multicast and other reserved addresses are refused unless listed. Checked when the URL is set and again at every connection, so a name that later resolves to an internal address is refused. Redirects are not followed |
| `GW_FORWARD_WORKERS` | `64` | Goroutines that choose the next hop of each message. Every pool has its own for sending: connections x window |
| `GW_FORWARD_QUEUE_SIZE` | `10000` | Messages waiting in memory for each next hop; more wait in the store |
| `GW_RATE_LIMIT_TPS` | `0` | Max submits/sec per client account, over all its sessions (0 = unlimited) |
| `GW_MAX_SUBMIT_RETRIES` | `3` | Retries before synthetic failure DLR |
| `GW_SUBMIT_RETRY_INTERVAL_SEC` | `10` | Wait before a failed submit is sent again |
| `GW_RETRY_INTERVAL_SEC` | `5` | How often receipts and MO waiting for a client are tried again |
| `GW_RETRY_DRAIN_LIMIT` | `200` | How many of them per client and try. While a client takes them, the next ones follow at once |
| `GW_MAX_RETRY_AGE_MIN` | `60` | How long they are kept. Also how long HTTP callbacks wait for a target that fails; an MO is sent again until then |
| `GW_RECONNECT_GRACE_SEC` | `60` | How long an MO waits for its client to bind again before another client gets it |
| `GW_REJECT_RECEIPT_WAIT_MS` | `3000` | After a permanent refusal: wait for the SMSC's failure receipt before the gateway makes one |
| `GW_EARLY_RECEIPT_WAIT_MS` | `5000` | How long a receipt that overtook its `submit_sm_resp` is held |
| `GW_MESSAGE_TTL_HOURS` | `24` | How long submitted messages are kept for their receipts |
| `GW_CLEANUP_INTERVAL_MIN` | `5` | How often older ones are deleted |
| `GW_BIND_FAIL_LIMIT` | `10` | Failed northbound binds (wrong password, unknown account) from one address before its binds are refused with `ESME_RBINDFAIL` and the connection closed, until the window ends; 0 = no limit. IPv6 counts per /64. Counted in `smscgw_bind_refused_total` (`reason` auth or limited) |
| `GW_BIND_FAIL_WINDOW` | `1m` | Window of `GW_BIND_FAIL_LIMIT` |
| `GW_ENQUIRE_LINK_SEC` | `15` | Seconds between two `enquire_link` to a client ([why](docs/tuning.md#keep-alive)) |
| `GW_IDLE_TIMEOUT_SEC` | `75` | Close a client connection after this many seconds without a PDU from it |
| `GW_DRAIN_TIMEOUT_SEC` | `60` | How long a stop waits for messages that are with a next hop ([stopping](#stopping)). Docker and systemd must wait 15 s longer |
| `GW_DEVICE_ADDR` | | Device listener address(es), comma-separated (empty = off) |
| `GW_DEVICE_TLS_CERT`, `GW_DEVICE_TLS_KEY` | | Device listener TLS |
| `GW_DEVICE_PLAINTEXT_CIDRS` | | Networks where `ws://` is allowed besides loopback |
| `GW_DEVICE_SC_ADDRESS` | | Service centre address sent with each MT |
| `GW_DEVICE_MT_TIMEOUT` | `30s` | Wait for the device's result (then `err:998`) |
| `GW_DEVICE_HOLD` | `60s` | Resume window; how long MTs wait for an offline device (then `err:999`) |
| `GW_DEVICE_TUNNEL_TARGETS` | | Allowed BIP tunnel targets, literal `ip:port`, comma-separated |
| `GW_DEVICE_TUNNEL_DEFAULT` | | Tunnel target (literal `ip:port`) for an OPEN CHANNEL without an address |
| `GW_DEVICE_TUNNEL_REDIRECT` | `false` | Send unlisted tunnel addresses to the default target (labs) |
| `GW_DEVICE_BIP_IDLE` | `5m` | Close an idle tunnel channel |

## Mock SMSC

A test SMSC server for development and integration testing:

```go
import (
    "github.com/idnteq/go-smsc/mocksmsc"
    "go.uber.org/zap"
)

logger, _ := zap.NewDevelopment()
srv := mocksmsc.NewServer(mocksmsc.Config{
    Port:           2775,
    DLRDelayMs:     100,
    DLRSuccessRate: 0.95,
    EnableMO:       true,
    MOPayload:      []byte("response"),
}, logger)

srv.Start()
defer srv.Stop()
```

`cmd/mock-smsc` is the same server as a program, for load tests and local stacks
(`go run ./cmd/mock-smsc -h` lists the options; `cmd/mock-smsc/Dockerfile` builds an image). By default it
answers a submit after the delivery, as an SMSC in front of an SS7 network does.
This one answers at once, then sends a receipt and an MO:

```bash
go run ./cmd/mock-smsc -response-after-delivery=false -delay 50ms -mo-payload 000B0A01020300000000000000
```

`tools/smpp-loadgen` submits messages at a set rate and window and measures the time to the
response and to the receipt. `LOADGEN_*` variables configure it (`loadConfig` in its `main.go`):

```bash
LOADGEN_TARGET_HOST=127.0.0.1 LOADGEN_RATE_TPS=500 LOADGEN_MESSAGES=10000 go run ./tools/smpp-loadgen
```

## Architecture

```
┌──────────────────────────────────────────────────┐
│  smpp/ — SMPP 3.4 Protocol Library               │
│  ├─ Client     TCP + TLS, bind, submit, deliver  │
│  ├─ Pool       N connections, round-robin, window │
│  ├─ PDU        Encode/decode, TLV support         │
│  └─ Handler    DLR receipt parsing                │
├──────────────────────────────────────────────────┤
│  gateway/ — SMSC Gateway                          │
│  ├─ Server        Northbound SMPP listener        │
│  ├─ Connection    Per-session state machine       │
│  ├─ Router        Affinity, correlation, forward  │
│  ├─ Store         PostgreSQL (store-and-forward)  │
│  ├─ RouteTable    Prefix-based MT/MO routing      │
│  ├─ PoolManager   Multiple southbound pools       │
│  ├─ REST API      HTTP submit + DLR callbacks     │
│  ├─ Admin API     Management endpoints            │
│  ├─ Admin UI      Pages and dashboard widgets     │
│  ├─ ShardMap      64-shard concurrent map         │
│  └─ Metrics       Prometheus counters/gauges      │
├──────────────────────────────────────────────────┤
│  mocksmsc/ — Test SMSC Server                     │
│  └─ Configurable DLR delay, success rate, MO      │
└──────────────────────────────────────────────────┘
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
