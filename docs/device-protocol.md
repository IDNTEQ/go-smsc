# Device protocol v1: a handset app as a route of go-smsc

A **device** is a desktop app (SimProbe Handset, in SIM Explorer) that plays the phone for a
real or virtual SIM in a local PC/SC reader. It keeps one WebSocket open to go-smsc's
**device gateway**. go-smsc treats the device like a southbound SMSC for one MSISDN:

```
OTA platform ──submit_sm──> go-smsc router ──MT route "device"──> device gateway ══WebSocket══> app ──PC/SC──> SIM
             <──deliver_sm (receipt + TLV 0x1400 / MO)──┘                         <══ results, MO, BIP ══
```

- MT `submit_sm` for the device's MSISDN becomes an SMS-DELIVER TPDU (`sms.mt`). The app gives it
  to the card (ENVELOPE SMS-PP DOWNLOAD, TS 31.111 7.1) and answers with the RP-ACK or RP-ERROR
  and its SMS-DELIVER-REPORT. go-smsc turns that into a delivery receipt with the report in
  vendor TLV `0x1400`, exactly as ss7-gateway does, so the OTA platform needs no change.
- A short message the card sends (SEND SHORT MESSAGE, e.g. a PoR via SMS-SUBMIT) comes back as
  `sms.mo` and goes north as an MO `deliver_sm`.
- A BIP channel the card opens (OPEN CHANNEL, TCP or UDP client) can be **tunnelled** through the
  same WebSocket to a target the gateway allows (by default the platform's SCP81 admin
  endpoint), so it works behind NAT with no extra ports. The app can instead connect directly
  to an allow-listed host; the gateway is not involved then.
- The app never takes APDUs from the platform. The protocol has no APDU message: only SMS TPDUs
  and BIP byte streams for channels the card itself opened.

## Transport

| | |
|---|---|
| URL | `wss://<host>:<port>/device/v1` (`ws://` only where plaintext is allowed, below) |
| Subprotocol | `Sec-WebSocket-Protocol: smsc-device.v1`; the gateway refuses an upgrade without it (HTTP 400) |
| Authentication | `Authorization: Bearer <device token>` on the upgrade request. A missing, unknown, expired or revoked token gets HTTP 401 before the upgrade, with no detail |
| Frames | Text frames, one JSON object (UTF-8) per frame. A binary frame closes the connection (1003) |
| Size | At most `limits.max_frame` bytes per frame (default 65536); larger closes with 4413 |
| Liveness | The gateway sends a WebSocket ping every `heartbeat_s` (default 20 s) and closes after two missed pongs. Either side may ping |

**TLS.** Production listeners use TLS (`GW_DEVICE_TLS_CERT`, `GW_DEVICE_TLS_KEY`). Without TLS
the gateway starts only if the listen address is loopback or inside
`GW_DEVICE_PLAINTEXT_CIDRS` (e.g. the lab WireGuard net `10.13.13.0/24`), and it then also
refuses plaintext connections from remote addresses outside those ranges (HTTP 403). A
wildcard bind (`:8812`, `0.0.0.0:8812`) or a host name never counts as loopback. The app likewise
refuses `ws://` unless the host is a loopback or private address (RFC 1918, RFC 6598, ULA),
and says so in the UI.

**Tokens.** A device token is a random 32-byte value, base64url, prefixed `dvt_`. An admin
creates it for one card; the gateway stores only its SHA-256 (lowercase hex of the whole token
string, `dvt_` included: `printf %s "$TOKEN" | sha256sum`). It is shown once, never
logged (neither by the gateway nor by the app), and can be revoked, which also closes a live
connection (4410). Scope of a token:

| Field | Meaning |
|---|---|
| `name` | Label shown to admins and in logs |
| `msisdn` | Required. The number the device receives messages for (digits only, no `+`). Routing key |
| `iccid` | Optional. If set, `hello.card.iccid` must match (digits; a trailing `F` is ignored) |
| `imsi` | Optional. If set, `hello.card.imsi` must match |
| `tunnel` | Whether this device may use the BIP tunnel (default true) |
| `expires_at` | Optional expiry |

A device receives only messages addressed to its token's `msisdn`. One live connection per
token: a new one replaces the old one (closed with 4409), so a reconnect from a new network
works even while the old TCP connection is half-open.

## Messages

Every message has `type`. A message that expects an answer has `id` (string, at most 64
characters, unique per sender within a session; the gateway uses `g-<n>`, the app `d-<n>`).
An answer carries `re` = that id. Unknown fields are ignored; an unknown `type` gets an
`error` (`unknown_type`) and the connection stays open. Hex is lowercase on output, either case
on input.

### hello (device → gateway), first message, within 10 s

```json
{"type": "hello", "id": "d-1", "protocol": 1,
 "client": {"name": "SimProbe Handset", "version": "0.1.0", "os": "windows-x64"},
 "card": {"iccid": "89999010000000000996", "imsi": "001010000000096", "msisdn": "99910000096"},
 "terminal": {"imei": "353000000000045", "profile": "<terminal profile hex>"},
 "bip": {"tunnel": true, "channels": 7},
 "resume": {"session": "s-7f3a…"}}
```

`card` is what the app read from the card (`msisdn` only if EF.MSISDN holds one; it is shown,
never used for routing). `resume` only when reconnecting (see Resume).

### welcome (gateway → device)

```json
{"type": "welcome", "re": "d-1", "session": "s-7f3a…", "resumed": false, "msisdn": "99910000096",
 "heartbeat_s": 20,
 "limits": {"max_frame": 65536, "mt_timeout_ms": 30000, "mt_queue": 16, "mo_per_minute": 30,
            "bip_channels": 7, "bip_window": 65536, "bip_chunk": 4096, "bip_bytes_per_second": 262144},
 "bip": {"tunnel": true, "targets": ["127.0.10.61:8443"], "default_target": "127.0.10.61:8443"}}
```

If the card does not fit the token's scope the gateway sends
`{"type": "error", "re": "d-1", "code": "identity_mismatch", "message": "…"}` and closes with 4403.

### sms.mt (gateway → device)

```json
{"type": "sms.mt", "id": "g-17", "tpdu": "440c9199…", "sc": "99900040", "expires_ms": 30000}
```

- `tpdu`: an SMS-DELIVER (TS 23.040 9.2.2.1) built by the gateway from the `submit_sm`: TP-OA from
  `source_addr` (TON/NPI kept; decimal digits with TON 5 alphanumeric go out as an international
  number, as ss7-gateway sends them, so that a PoR by SMS-SUBMIT can be addressed back), TP-PID = `protocol_id`, TP-DCS from `data_coding` (table below),
  TP-UDHI from `esm_class` bit 6, TP-MMS set (no more messages), TP-SCTS = gateway time, TP-UD
  from `short_message` or `message_payload`. GSM 7-bit text is packed after the UDH and its fill
  bits (a UDH without text still gets the fill octet); anything else is copied. User data longer
  than 140 octets is refused at submit (`ESME_RINVMSGLEN`); concatenation is the ESME's job. A
  destination no device holds is refused with `ESME_RINVDSTADR`, a `data_coding` not in the
  table with `ESME_RINVDCS`, a `submit_sm` the gateway cannot parse with `ESME_RSUBMITFAIL`.

  | `data_coding` (SMPP) | TP-DCS | User data after the UDH |
  |---|---|---|
  | `0x00` SMSC default | `0x00` | GSM 7-bit, one septet per octet; packed |
  | `0x01` IA5, `0x03` Latin-1 | `0x00`, or `0x08` if a character has no GSM 7-bit form | converted to GSM 7-bit (packed) or to UCS2 |
  | `0x02`, `0x04` octets | `0x04` | copied |
  | `0x08` UCS2 | `0x08` | copied |
  | `0x10`–`0x1B`, `0xC0`–`0xFF` (GSM coding groups with a message class, message waiting, data coding / message class; e.g. `0x16`, `0xF6` for SIM data download) | the same value | packed if the group means GSM 7-bit, else copied byte for byte |
  | anything else | refused | |
- `sc`: the service centre address for the ENVELOPE (`GW_DEVICE_SC_ADDRESS`), optional.
- `expires_ms`: how long the gateway waits for the result.

The gateway sends one `sms.mt` at a time per device (a card handles one download at a time) and
queues up to `mt_queue` more. A full queue refuses further submits with `ESME_RMSGQFUL` (0x14,
transient, so the router retries).

### sms.mt.result (device → gateway)

```json
{"type": "sms.mt.result", "re": "g-17", "outcome": "rp-ack", "report": "40077ff629027100…"}
{"type": "sms.mt.result", "re": "g-17", "outcome": "rp-error", "cause": 111, "report": "00d500"}
```

- `outcome`: `rp-ack` or `rp-error` (what a phone would send in RP-ACK / RP-ERROR, TS 24.011).
- `report`: the SMS-DELIVER-REPORT TPDU (TS 23.040 9.2.2.1a) for that RP-ACK / RP-ERROR, if
  there is one. For a SIM data download its TP-UD is the card's response packet (the PoR).
- `cause`: RP-cause for `rp-error` (TS 24.011 8.2.5.4), e.g. 111 protocol error.
- `detail`: optional, at most 200 characters, for logs and UIs.

The app maps the card's answer to the ENVELOPE per TS 31.111 7.1.1.2: `90 00`/`91 XX` without
data → `rp-ack` without report; response data → `rp-ack` with a DELIVER-REPORT whose TP-UD is
the data (TP-PID and TP-DCS copied from the SMS-DELIVER, TP-UDHI set if the SMS-DELIVER had
it); `93 00` → `rp-error` cause 111, TP-FCS `D4`; `62 XX`, `63 XX` and other errors →
`rp-error` cause 111, TP-FCS `D5`, with the card's data if any. A TPDU that is not an
SMS-DELIVER → `rp-error` cause 96. A message that is not a SIM data download (TP-PID ≠ `7F`) is
shown to the user and answered `rp-ack`; the app never writes it to the card.

**The receipt.** The gateway answers the ESME with a `deliver_sm` receipt, built like
ss7-gateway's: `esm_class` `0x04`, `source_addr` = the device MSISDN (TON 1, NPI 1),
`destination_addr` = the submit's `source_addr`, text
`id:<id> sub:001 dlvrd:<001|000> submit date:YYMMDDhhmm done date:YYMMDDhhmm stat:<stat> err:<err> text:`
(`dlvrd:000` for UNDELIV, as ss7-gateway; dates in UTC),
and TLVs `receipted_message_id` (0x001E), `message_state` (0x0427) and, when there is a report,
`0x1400` = the DELIVER-REPORT bytes.

| Result | stat | err | message_state | 0x1400 |
|---|---|---|---|---|
| `rp-ack` | DELIVRD | 000 | 2 | report, if any |
| `rp-error` | UNDELIV | cause (3 digits) | 5 | report, if any |
| no result within `expires_ms` | UNDELIV | 998 | 5 | — |
| device not connected before the hold time ends | UNDELIV | 999 | 5 | — |

A receipt is sent only if the submit asked for one (`registered_delivery`).

### sms.mo (device → gateway) and sms.mo.result

```json
{"type": "sms.mo", "id": "d-5", "tpdu": "0100099199…"}
{"type": "sms.mo.result", "re": "d-5", "outcome": "rp-ack"}
{"type": "sms.mo.result", "re": "d-5", "outcome": "rp-error", "cause": 42}
```

`tpdu` is an SMS-SUBMIT (TS 23.040 9.2.2.2), as the card gave it in SEND SHORT MESSAGE (packed by
the app first if the card asked for packing). The gateway turns it into an MO `deliver_sm`:
`source_addr` = the device MSISDN (TON 1, NPI 1), `destination_addr` = TP-DA (its TON/NPI),
`esm_class` `0x40` if TP-UDHI, `protocol_id` = TP-PID, `data_coding` from TP-DCS (the general
group without a message class, `0x00`–`0x0F`, becomes `0x00`, `0x04` or `0x08` by its alphabet;
any other value is copied), the user data in
`short_message` (or `message_payload` past 254 octets; seven-bit data unpacked to one septet per
octet). TP-SRR is ignored: no status report goes back to the device. Causes: 96 malformed TPDU,
42 over the MO rate (`mo_per_minute`), 21 refused by the gateway.

### BIP tunnel

```json
{"type": "bip.open", "id": "d-9", "channel": 1, "transport": "tcp", "host": "127.0.0.1", "port": 8443, "buffer": 1400}
{"type": "bip.opened", "re": "d-9", "channel": 1, "target": "127.0.10.61:8443"}
{"type": "bip.error", "re": "d-9", "channel": 1, "code": "not_allowed", "message": "…"}
{"type": "bip.data", "channel": 1, "data": "<base64>"}
{"type": "bip.ack", "channel": 1, "bytes": 1460}
{"type": "bip.close", "channel": 1, "reason": "card"}
```

- `bip.open`: `channel` 1–7 (the card's channel id), `transport` `tcp` or `udp`, `host`/`port`
  from the card's OPEN CHANNEL (data destination address and transport level; `host` empty if
  the card gave none). The gateway picks the target: no host → `default_target`; `host:port` in
  `targets` → that; otherwise, only if `GW_DEVICE_TUNNEL_REDIRECT` is on (labs whose triggers
  name `127.0.0.1`), `default_target`; else `bip.error` `not_allowed`. Targets
  (`GW_DEVICE_TUNNEL_TARGETS`, `GW_DEVICE_TUNNEL_DEFAULT`) are literal IP addresses with a port,
  so no DNS answer can move them; only a literal IP from the card can match one. The gateway
  never resolves names, neither the card's nor its own.
- Error codes: `not_allowed`, `unreachable` (dial failed or timed out, 10 s), `limit` (too many
  channels), `busy` (channel id already open), `disabled` (tunnel off for this token).
- `bip.data`: raw bytes, base64, at most `bip_chunk` bytes per message. For UDP one message is
  one datagram; a datagram from the target larger than `bip_chunk` is dropped. A `bip.data`
  from the app larger than `bip_chunk` gets `error` `too_large` and is ignored (the channel
  stays open).
- **Flow control.** Each side may have at most `bip_window` bytes per channel sent and not yet
  acknowledged. The receiver sends `bip.ack` with the number of bytes it has passed on: the
  gateway after writing them to the socket, the app after the card has taken them with RECEIVE
  DATA. While the window is full the gateway stops reading the socket, so TCP pushes back on the
  server. Sending past the window is a protocol error (close 4400).
- `bip.close`: either side, no answer. The gateway sends it when the remote end closes or fails
  (`remote`, `error`) or after `GW_DEVICE_BIP_IDLE` without traffic (`idle`, default 5 min). The
  app sends it when the card closes the channel (`card`) or the user stops (`user`). Nothing
  more is sent for a channel after its `bip.close`, by either side. After the app's
  `bip.close` the gateway writes the data it already took (at most 10 s more), then closes the
  socket; the channel id is free at once, but until the socket is closed the channel still
  counts against `bip_channels`, and what the target sends meanwhile is discarded.
- Rate: `bip_bytes_per_second` per device, both directions together; above it the gateway
  delays reading. Every byte received from a target counts, including UDP datagrams dropped for
  being larger than `bip_chunk`.

### error

```json
{"type": "error", "re": "d-4", "code": "bad_message", "message": "…"}
```

Codes: `bad_message`, `unknown_type`, `unknown_id`, `identity_mismatch`, `rate_limited`,
`too_large`, `internal`.

## Resume

The app reconnects after a drop with backoff (1, 2, 4, … 30 s, with jitter) and sends `hello`
with `resume.session`. Within the hold time (`GW_DEVICE_HOLD`, default 60 s) the gateway keeps
the session:

- `welcome.resumed` is true;
- every `sms.mt` sent and not answered is sent again **with the same id**. The app keeps the
  results of the last 32 MTs for 10 minutes and answers a repeated id from that cache without
  touching the card, so a download never reaches the card twice;
- MTs queued while the device was away are sent;
- BIP channels do not survive: the gateway closes their sockets when the WebSocket drops, and the
  app reports "link dropped" to the card (Channel status event).

After the hold time the session ends: unanswered and queued MTs get `err:998`/`err:999`
receipts, and a later `hello` starts a new session. MTs for a device that never connected wait
the same hold time.

A `hello` without `resume`, or with a session the gateway does not know, starts a new session
even within the hold time: an MT that was sent and not answered gets `err:998` (the card may
have it, so it is not sent again), MTs not yet sent move to the new session.

Sessions live in the gateway's memory: a gateway restart drops them. MTs that were not sent to the device
yet are sent after the restart. One that was sent and not answered gets an `UNKNOWN` receipt and is not sent again.

## Limits and abuse

When a newer connection replaces an older one (4409), or the token is revoked or expires (4410),
the older connection loses its authority at once: its tunnel sockets close, and whatever it
still sends before the close completes is ignored. A gateway that stops closes every
connection with 1001, including those that have not said `hello` yet.

Per device: one connection; `mt_queue` queued MTs; `mo_per_minute` MOs; `bip_channels` channels;
`bip_bytes_per_second`; at most 100 frames per second in (above that for 5 s: close 4429; 100
leaves room for the 64 full `bip.data` frames a second that the default byte rate allows). Per
remote address (IPv6: per /64): at most 10 failed authentications per minute (then HTTP 429).
In all: at most 1000 failed authentications per minute; past that every upgrade request gets
HTTP 429 until the minute ends, which bounds the gateway's work and memory under a distributed
attack at the price of locking out devices that reconnect in that minute. Hex and base64
fields are checked against their limits before decoding.

## Close codes

| Code | Meaning |
|---|---|
| 1000 | Normal close |
| 1003 | Binary frame |
| 4400 | Protocol error (bad first message, flow control broken, …) |
| 4403 | The card does not fit the token's scope |
| 4408 | No `hello` within 10 s |
| 4409 | Replaced by a newer connection with the same token |
| 4410 | Token revoked or expired |
| 4413 | Frame too large |
| 4429 | Rate limit |

## Gateway configuration

| Variable | Default | |
|---|---|---|
| `GW_DEVICE_ADDR` | empty (off) | Listen address(es), comma-separated, e.g. `127.0.10.26:8812,10.13.13.5:8812` |
| `GW_DEVICE_TLS_CERT`, `GW_DEVICE_TLS_KEY` | empty | TLS certificate and key (PEM) |
| `GW_DEVICE_PLAINTEXT_CIDRS` | empty | Where `ws://` is allowed besides loopback |
| `GW_DEVICE_SC_ADDRESS` | empty | Service centre address sent with `sms.mt` |
| `GW_DEVICE_MT_TIMEOUT` | `30s` | Wait for `sms.mt.result` |
| `GW_DEVICE_HOLD` | `60s` | Resume window, and how long MTs wait for an offline device |
| `GW_DEVICE_TUNNEL_TARGETS` | empty | Allowed tunnel targets, literal `ip:port` (`[v6]:port`), comma-separated |
| `GW_DEVICE_TUNNEL_DEFAULT` | empty | Target for an OPEN CHANNEL without an address (literal `ip:port`) |
| `GW_DEVICE_TUNNEL_REDIRECT` | `false` | Send unlisted addresses to the default target (labs) |
| `GW_DEVICE_BIP_IDLE` | `5m` | Close an idle tunnel channel |

Durations take Go syntax (`30s`, `5m`) or whole seconds. The other limits in `welcome.limits`
are fixed at their defaults.

Routes: the pool name `device` is reserved for the device gateway. An MT route
`{"prefix": "99910000096", "pools": [{"name": "device"}]}` sends that number (or prefix) to
whichever device holds a token for the exact destination number.

Tokens: admin API (under the gateway's other admin endpoints and their JWT)
`POST /admin/api/devices` (returns the token once), `GET /admin/api/devices` (with connection
state, never the token), `DELETE /admin/api/devices/{id}` (revoke). For unattended setups the
bootstrap file (`GW_BOOTSTRAP_FILE`) may list devices with `token_sha256` instead of a token, so
the plaintext never reaches the gateway's files:

```json
{"mt_routes": [{"prefix": "99910000096", "pools": [{"name": "device"}]}],
 "devices": [{"name": "lab card 96", "msisdn": "99910000096", "iccid": "89999010000000000996",
              "tunnel": true, "token_sha256": "<sha256 of the token>"}]}
```

Applying the file again changes nothing; a device with the same `token_sha256` is updated, one
holding the same MSISDN with another token is replaced.
