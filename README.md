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

    // Create a pool of 5 SMPP connections
    cfg := smpp.Config{
        Host:     "smsc.example.com",
        Port:     2775,
        SystemID: "myapp",
        Password: "secret",
    }
    poolCfg := smpp.DefaultPoolConfig()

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
- **Windowed flow control** — per-connection submit windows prevent overloading the SMSC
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

No image is published; build it from the repository:

```bash
docker build -f cmd/smsc-gateway/Dockerfile -t smsc-gateway .
docker run -p 2776:2776 -p 8080:8080 -p 9090:9090 \
  -e GW_SMSC_HOST=smsc.example.com \
  -e GW_SMSC_PORT=2775 \
  -e GW_SMSC_SYSTEM_ID=myapp \
  -e GW_SMSC_PASSWORD=secret \
  smsc-gateway
```

### Run from Source

```bash
go run ./cmd/smsc-gateway
```

### Build Static Binary

```bash
CGO_ENABLED=0 go build -o smsc-gateway ./cmd/smsc-gateway
```

### Gateway Features

- **MSISDN-sticky routing** — DLR and MO always route back to the client that submitted
- **Store-and-forward** — Pebble-backed disk persistence, survives restarts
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
- **Rate limiting** — per-connection TPS limits
- **Graceful shutdown** — drain in-flight messages before stopping
- **Device route** — a handset app with a SIM in a PC/SC reader acts as the SMSC for one MSISDN over a WebSocket (SMS-PP download, MO, BIP tunnel)
- **5G service based SMS** — SMS-GMSC and SMS-IWMSC of a 5G core (TS 23.540): NRF registration and discovery, routing information from the UDM, MT to the IP-SM-GW or SMSF over HTTP/2, MO from them, alerts from the UDM; per subscriber with fallback to MAP or Diameter ([docs/5g.md](docs/5g.md))
- **Delivery paths** — per route and prefix: SMPP to an SMSC, MAP via ss7-gateway, Diameter via the Diameter gateway (both SMPP 5.0 with answers after the delivery), the 5G core, the device route

### Embed in Your Application

```go
package main

import (
    "context"

    "github.com/idnteq/go-smsc/gateway"
    "github.com/idnteq/go-smsc/smpp"
    "go.uber.org/zap"
)

func main() {
    logger, _ := zap.NewProduction()
    ctx := context.Background()

    cfg := gateway.LoadConfig()                        // reads GW_* env vars
    metrics := gateway.NewMetrics(cfg.InstanceName())
    store, _ := gateway.NewMessageStore(cfg.DataDir, logger)
    defer store.Close()

    router := gateway.NewRouter(store, metrics, cfg, logger)
    server := gateway.NewServer(cfg, metrics, logger)
    server.SetRouter(router)
    router.SetServer(server)

    // Create southbound SMPP pool
    pool := smpp.NewPool(smpp.Config{
        Host: cfg.SMSCHost, Port: cfg.SMSCPort,
        SystemID: cfg.SMSCSystemID, Password: cfg.SMSCPassword,
    }, smpp.DefaultPoolConfig(), router.HandleDeliver, logger)
    router.SetSouthbound(pool)
    pool.Connect(ctx)
    defer pool.Close()

    server.Start()
    defer server.Stop()

    <-ctx.Done()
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
```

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
GW_DEVICE_ADDR=127.0.0.1:8812 GW_DEVICE_TUNNEL_TARGETS=127.0.0.1:8443 ./smsc-gateway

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
GW_5G_SBI_ADDR=127.0.10.20:7777 GW_5G_SC_ADDRESS=99990000001 \
GW_5G_NRF_URI=http://127.0.10.10:7777 GW_5G_PEER_SCHEME=http ./smsc-gateway
# MT route: {"prefix":"*","strategy":"failover","pools":[{"name":"5g"},{"name":"ss7"}]}
```

Specifications, operations, configuration and limitations: [docs/5g.md](docs/5g.md). The `sbi/`
package holds the protocol side (HTTP/2 client, multipart bodies, NRF, UDM, SMSF, IP-SM-GW, RP and
CP layer) and can be used on its own.

### Configuration

All settings via environment variables (`GW_5G_*` for the 5G module: [docs/5g.md](docs/5g.md#configuration)):

| Variable | Default | Description |
|----------|---------|-------------|
| `GW_LISTEN_ADDR` | `:2776` | Northbound SMPP listen address |
| `GW_INSTANCE` | the listen address | Name of this gateway in the stage metrics (`instance` label). Without a host in the listen address, the host name is used |
| `GW_SERVER_PASSWORD` | `password` | Password for SMPP client auth |
| `GW_SMSC_HOST` | `localhost` | Upstream SMSC host |
| `GW_SMSC_PORT` | `2775` | Upstream SMSC port |
| `GW_SMSC_SYSTEM_ID` | `smppclient` | Upstream SMSC system_id |
| `GW_SMSC_PASSWORD` | `password` | Upstream SMSC password |
| `GW_SMSC_SOURCE_ADDR` | | source_addr of the gateway's own submit_sm. Digits (with or without `+`) go out as an international number (TON 1, NPI 1), text as alphanumeric (TON 5, NPI 0) |
| `GW_SMSC_SOURCE_ADDR_TON` / `_NPI` | | Replace the derived TON / NPI (0 to 255), e.g. TON 2 for a national short code. In a pool configuration: `source_addr_ton`, `source_addr_npi` |
| `GW_POOL_CONNECTIONS` | `5` | Southbound connections per pool |
| `GW_POOL_WINDOW_SIZE` | `100` | Submit window per connection. Throughput is at most window / response time: with 100 ms, 1,000 messages/s per connection. Set it to what your SMSC allows |
| `GW_DATA_DIR` | `/tmp/smscgw-data` | Pebble data directory |
| `GW_MAX_MESSAGES` | `1000000` | Max stored messages |
| `GW_HTTP_ADDR` | `:8080` | REST API + Admin UI address |
| `GW_METRICS_ADDR` | `:9090` | Prometheus metrics address |
| `GW_TLS_CERT` | | TLS certificate file |
| `GW_TLS_KEY` | | TLS key file |
| `GW_JWT_SECRET` | | Signs admin sessions. Without it a random key is used and a restart signs everyone out |
| `GW_INSTANCE` | | Instance id: stage metrics, the manifest, and the audience of console sign-ins |
| `GW_MODE` | `production` | `lab` or `production`, shown as a badge in the admin UI |
| `GW_IDENTITY_SECRET_FILE` | | Key shared with the IDNTEQ console; when set, the console's signed user header is accepted ([docs/admin.md](docs/admin.md)) |
| `GW_SECRET_KEY_FILE` | `secret.key` in `GW_DATA_DIR` | Key (32 bytes or more) that seals the passwords of next-hop pools in the store (AES-256-GCM). Without it the gateway makes `secret.key` in the data directory at the first start (mode 0600); keep that directory private or point this at a key kept elsewhere, such as a systemd credential. A pool whose stored password does not open with the key is left out at start with an error in the log: create it again |
| `GW_AUDIT_RETENTION_DAYS` | `400` | Days the audit log is kept |
| `GW_CALLBACK_ALLOW` | | Internal addresses HTTP callbacks may reach (MO routes with an http target and the REST `callback_url`), comma-separated: addresses, networks (`10.1.0.0/16`) or host names. Public addresses need no entry; loopback, private, link-local (`169.254.169.254` too), unspecified, multicast and other reserved addresses are refused unless listed. Checked when the URL is set and again at every connection, so a name that later resolves to an internal address is refused. Redirects are not followed |
| `GW_FORWARD_WORKERS` | `64` | Southbound forwarding goroutines. Every pool adds connections x window |
| `GW_RATE_LIMIT_TPS` | `0` | Max submits/sec per connection (0 = unlimited) |
| `GW_MAX_SUBMIT_RETRIES` | `3` | Retries before synthetic failure DLR |
| `GW_SUBMIT_RETRY_INTERVAL_SEC` | `10` | Wait before a failed submit is sent again |
| `GW_BIND_FAIL_LIMIT` | `10` | Failed northbound binds (wrong password, unknown account) from one address before its binds are refused with `ESME_RBINDFAIL` and the connection closed, until the window ends; 0 = no limit. IPv6 counts per /64. Counted in `smscgw_bind_refused_total` (`reason` auth or limited) |
| `GW_BIND_FAIL_WINDOW` | `1m` | Window of `GW_BIND_FAIL_LIMIT` |
| `GW_ENQUIRE_LINK_SEC` | `30` | Keep-alive interval for client connections |
| `GW_IDLE_TIMEOUT_SEC` | `120` | Close idle connections after this |
| `GW_DRAIN_TIMEOUT_SEC` | `10` | Graceful shutdown drain timeout |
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
│  ├─ Store         Pebble KV (store-and-forward)   │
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
