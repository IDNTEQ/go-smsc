# Codex review of PR #4 (device route), 2026-12-08

Reviewed `git diff 53d6dac..HEAD`, the contract, implementation, and tests. The main risks are BIP channel cleanup and authorization during connection replacement/revocation. MO originators are correctly forced to the device MSISDN, and the new admin endpoints use the existing JWT middleware.

No files changed. Tests could not run: the read-only sandbox denied Go’s temporary build directory. Findings below are based on static analysis; conditional cases are marked.

1. **High — Closing BIP channels bypasses resource limits and disconnect cleanup**  
   **Location:** `gateway/device_tunnel.go:285`, `:303`, `:389`

   `bip.close` immediately deletes the channel from `t.chans`, although its writer may still be draining queued data, waiting for byte-rate credit, or blocked in a socket write. Reopening that ID allocates another socket and goroutines without counting the old channel. `closeAll` and idle cleanup only inspect `t.chans`, so they also miss these draining channels.

   Repeated open/data/close cycles can accumulate sockets, buffers, and goroutines beyond the seven-channel limit, including after WebSocket disconnection.

   **Fix:** Track draining channels until shutdown finishes; count them against a bounded resource limit, impose an overall drain deadline, and cancel every tracked channel on disconnect.

2. **Medium — Replaced or revoked connections can still perform authorized operations while closing**  
   **Location:** `gateway/device_registry.go:452`, `gateway/device_tunnel.go:113`, `gateway/device_conn.go:210`

   Revocation/replacement queues a WebSocket close behind existing output. The read loop continues processing messages until the transport closes. Unlike `mtResult`, `mo` does not verify `s.conn == c` or that the session remains registered; BIP operations use the cached device authorization.

   A closing connection can therefore forward additional MOs or use the tunnel after losing ownership. Outbound backpressure extends this interval.

   **Fix:** Invalidate operational authorization synchronously, reject dispatch once `closing` is set, verify current session ownership, and cancel BIP sockets immediately when replacing or revoking a connection.

3. **Medium — Oversized UDP replies bypass the BIP byte-rate limiter**  
   **Location:** `gateway/device_tunnel.go:449`

   UDP datagrams larger than `BIPChunk` are dropped and logged before `rate.wait` or byte accounting. The loop immediately reads another datagram. Such traffic consumes neither credit nor the advertised per-device byte budget.

   An allow-listed UDP service returning oversized responses can consume unrestricted receive bandwidth and generate a log flood. Exploitability depends on the configured UDP target.

   **Fix:** Charge all received bytes—including discarded datagrams—to the rate limiter, and rate-limit drop logging.

4. **Medium — Failed-authentication tracking has no hard bound and becomes expensive under attack**  
   **Location:** `gateway/device_gateway.go:369`

   Once `authFails` exceeds 10,000 entries, every failed authentication scans the entire map under the gateway’s main mutex. Only expired entries are removed; fresh entries remain unlimited.

   An unauthenticated attacker using many source addresses, particularly IPv6 addresses, can grow memory and force repeated full scans that block session, MT, and authentication operations.

   **Fix:** Use a strictly bounded expiring limiter with incremental cleanup, a separate lock, and a global authentication budget.

5. **Medium — SMPP `data_coding` is incorrectly treated as TP-DCS**  
   **Location:** `gateway/device_tpdu.go:154`, `:165`

   The builder interprets SMPP `data_coding` directly through the GSM TP-DCS classifier and copies it unchanged. Those coding namespaces differ. For example, the repository defines SMPP `0x03` as Latin-1, but this path treats it as GSM septets: bytes above `0x7f` are rejected and other characters can be corrupted. IA5 `0x01` also requires alphabet conversion.

   The contract currently repeats this incorrect equivalence.

   **Fix:** Define explicit SMPP-to-TP-DCS mappings and payload conversions, preserving supported OTA DCS values deliberately. Reject unsupported mappings and update the contract and tests.

6. **Medium, conditional — Allow-listed hostnames remain vulnerable to DNS rebinding**  
   **Location:** `gateway/device_gateway.go:190`, `gateway/device_tunnel.go:163`

   Target validation checks address syntax and port, but accepts hostnames. `DialContext` resolves those names on each open; no resolved-address validation or pinning occurs.

   **Prerequisite:** An attacker must influence DNS for an allow-listed hostname. With that capability, the hostname can resolve to an unintended internal address. Literal-IP configurations do not have this issue, and arbitrary device-supplied names are correctly excluded.

   **Fix:** Require literal IP targets, or resolve and validate configured names into pinned permitted addresses and dial those addresses directly.

7. **Medium — Connections awaiting `hello` can survive gateway shutdown**  
   **Location:** `gateway/device_gateway.go:274`, `gateway/device_registry.go:283`

   `Stop` closes connections found through `g.sessions`, but an upgraded connection is added there only after `hello`. HTTP server shutdown does not close hijacked WebSocket connections. `attach` also does not reject `g.stopped`.

   A connection upgraded immediately before shutdown can send `hello` afterward and establish an active session whose loops continue running.

   **Fix:** Track all upgraded connections before starting their loops, close and await them during shutdown, and reject attachment once stopped.

8. **Low — Header-only GSM7 MTs omit required padding**  
   **Location:** `gateway/device_tpdu.go:196`, `:208`

   `packSeptets` returns `nil` whenever there are no text septets, even when UDH alignment requires fill bits. For UDH `05 00 03 01 02 01`, the builder announces seven septets but emits only six user-data octets. The MO parser’s existing header-only test expects the additional padding octet.

   **Fix:** Allocate padding for nonzero `fill` even with zero text septets, and add a header-only MT encoding test.

9. **Low — `DecodePDU` still accepts lengths below the header size; pre-existing gap**  
   **Location:** `smpp/pdu.go:88`

   The decoder adds the upper cap but still accepts `command_length` values `0–15` when supplied at least 16 bytes. The fuzz test explicitly skips these successfully decoded inputs.

   All three socket reader paths found—gateway, SMPP client, and mock SMSC—correctly enforce `16 <= command_length <= MaxPDULength` before allocation. This is an exported-decoder validation gap, not an uncapped network-reader path introduced by this change.

   **Fix:** Reject `cmdLen < pduHeaderLen` in `DecodePDU`; test 0, 15, 16, the cap, and cap plus one.

## Fixes

1. **BIP close.** A channel the device closes moves from the open table to a draining set. It
   still counts against `bip_channels`, gets a 10 s drain deadline (then the socket is closed
   regardless), and `closeAll` (disconnect, replace, revoke, stop) closes draining channels too.
   Nothing is sent for the channel after its `bip.close`: data read from the target while
   draining is discarded, and no `bip.close` goes back for a channel the device closed. Test:
   `TestDeviceGateway_BIPDraining` (limit while draining, reopen after, disconnect cuts a drain).
2. **Closing connections.** Replacing (4409), revoking or expiring (4410) and stopping now call
   `deviceConn.terminate`, which marks the connection closing and closes its tunnel sockets
   synchronously; `handle` ignores every message once closing. `mo` and `mtResult` check that
   the connection still owns the device's current session (`ownsLocked`), again right before
   the MO goes to the router. Test: `TestDeviceGateway_ReplacedConnectionLosesAuthority`.
3. **UDP.** Every received datagram is charged to the byte-rate limiter before the size check,
   so dropped oversize datagrams count; drops are logged at most once per 10 s per connection
   with a count. Test: `TestDeviceGateway_UDPOversizeCharged`.
4. **Failed-auth tracking.** Replaced by `authLimiter` (own mutex): fixed one-minute windows, a
   per-address limit (IPv6 per /64) and a global budget of 100x the per-address limit (1000).
   An address is recorded only with a failure and nothing is recorded once the budget is spent,
   so the table never exceeds the budget; a new window starts with an empty table (no scan).
   Past the budget every upgrade gets 429 until the window ends (documented trade-off). Test:
   `TestAuthLimiter`.
5. **data_coding.** `mtCoding` maps SMPP `data_coding` explicitly: `0x00` GSM 7-bit; `0x01` IA5
   and `0x03` Latin-1 converted to GSM 7-bit, or to UCS2 (TP-DCS `0x08`) when a character has no
   GSM 7-bit form; `0x02`/`0x04` to TP-DCS `0x04`; `0x08` UCS2; the GSM coding groups
   `0x10`-`0x1B` and `0xC0`-`0xFF` (e.g. `0x16`, `0xF6`) kept as TP-DCS. Anything else is
   refused with `ESME_RINVDCS`. MO goes the other way through `moDataCoding` (`0x00`-`0x0F`
   become `0x00`/`0x04`/`0x08`). The doc has the table. Tests: `TestMTCoding`,
   `TestMODataCoding`, `TestBuildSMSDeliver_OTACodings` (UDHI, PID 7F, data_coding F6/16/04
   byte for byte), ESME_RINVDCS in `TestDeviceGateway_SubmitRefusals`.
6. **DNS rebinding.** Tunnel targets and the default target must be literal `ip:port`
   (`netip.ParseAddrPort`); names are refused at start-up. The card's address matches only as a
   literal IP. Test: `TestDeviceGateway_TunnelTargetsLiteralIP`.
7. **Shutdown.** Every upgraded connection is tracked from the upgrade (before `hello`); `Stop`
   terminates all of them with 1001, waits up to 5 s for the close handshakes, then drops what
   is left and waits for the connection goroutines. An upgrade completing after `Stop` is closed
   at once, and `attach` refuses once stopped. Test:
   `TestDeviceGateway_StopClosesConnectionsBeforeHello`.
8. **GSM 7-bit UDH-only MT.** `packSeptets` returns the fill octet when there are fill bits and
   no septets: UDH `05 00 03 01 02 01` gives TP-UDL 7 with 7 octets. Test:
   `TestBuildSMSDeliver_7bitUDHOnly`.
9. **DecodePDU.** Rejects `command_length` below 16. Test: `TestDecodePDU_CommandLengthBounds`
   (0, 15, 16, the cap, cap+1, 0xFFFFFFFF); the fuzz target now fails on any decoded length
   outside 16..MaxPDULength instead of skipping short ones.
