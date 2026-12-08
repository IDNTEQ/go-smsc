# Codex re-review of the device route fixes (2026-12-08)

Re-review of commits b4b43d9, a900d2d and d52b2b0 against the findings in `2026-12-08-device-route-codex.md`. Run with `codex exec` (read-only sandbox), prompt: verify each fix, look for regressions (draining set, terminate(), lock order, auth limiter, data_coding mapping, shutdown), report medium/high only.

**No medium or high findings.**

Reviewed `git diff de06d7d..HEAD -- . ':!docs'`, the earlier findings and fixes, relevant surrounding code, tests, and protocol documentation.

| # | Earlier finding | Verdict | Verification |
|---|---|---|---|
| 1 | BIP draining bypasses resource limits | **fixed** | Draining channels remain counted, have a 10-second deadline, and are included in disconnect/termination cleanup. Removal checks channel identity, protecting a reused ID. |
| 2 | Replaced/revoked connections retain authority | **fixed** | `terminate()` marks closing and closes tunnels synchronously. Dispatch ignores closing connections; MO and MT results check current session ownership. |
| 3 | Oversized UDP replies bypass byte limiting | **fixed** | All received bytes are charged before oversized datagrams are discarded. Drop logging is limited per connection. |
| 4 | Unbounded failed-authentication tracking | **fixed** | The limiter has its own mutex, bounded storage, IPv6 `/64` grouping, and window reset without scanning existing entries. |
| 5 | SMPP `data_coding` treated as TP-DCS | **fixed** | Explicit mappings preserve OTA `F6`, `16`, and `04`, including payload and UDH bytes. IA5/Latin-1 conversion handles GSM extensions and UCS2 fallback; size limits apply after conversion, including UDH and packing overhead. |
| 6 | DNS rebinding through allow-listed names | **fixed** | Configured targets require literal IP addresses and ports. Dialing uses the validated literal target. |
| 7 | Pre-hello connections survive shutdown | **fixed** | Connections are registered before their loops start. Shutdown prevents further registration/attachment, terminates tracked connections, and forces transport closure after the grace period. |
| 8 | Header-only GSM7 padding | **fixed** | Nonzero fill bits allocate the required padding octet even without text septets. |
| 9 | Decoder accepts lengths below 16 | **fixed** | `DecodePDU` rejects undersized declared lengths; boundary tests and the fuzz invariant cover this. |

Additional checks:

- Found no medium/high race, persistent leak, or lock-order deadlock in draining-set cleanup and `terminate()`. Tunnel-table locks are released before channel shutdown; the auth-limiter lock does not nest with gateway/channel locks.
- **An unauthenticated attacker able to exhaust the global budget can block every new device connection**, including valid credentials, until the window resets. Existing connections remain active. The protocol explicitly documents reconnect lockout as the accepted trade-off; this is intentional behavior, not an undisclosed regression.
- Connection registration and the stopped check share the gateway mutex, preventing a positive wait-group addition after shutdown starts waiting.

Validation was static. Attempted `go test ./gateway ./smpp -race -count=1 -timeout 300s`, but the read-only sandbox denied creation of Go’s temporary build directory. No files were modified.
## Outcome

All nine findings fixed; no new medium or high findings. The global auth budget lockout is the documented trade-off (docs/device-protocol.md), not a regression.
