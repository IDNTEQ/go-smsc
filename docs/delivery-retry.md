# Retries when the SMSC does not store messages

Most SMSCs accept a message at once, try to deliver it for hours, and send a receipt at the end.
Some systems do not: a protocol gateway in front of a mobile network tries the delivery once and
answers `submit_sm` with the result. It has no message store, so keeping the message and trying
again is up to the sender.

Set `response_after_delivery` on the pool for such a system. All other pools work as before. The
5G module (the built-in pool `5g`, [5g.md](5g.md)) answers the same way and has the same
settings as `GW_5G_*` variables.

```json
{
  "name": "network",
  "path": "map",
  "host": "127.0.0.1",
  "port": 2775,
  "system_id": "smsc",
  "password_env": "NETWORK_SMPP_PASSWORD",
  "connections": 1,
  "response_after_delivery": true,
  "request_alert": true
}
```

| Field | Default | Meaning |
|-------|---------|---------|
| `response_after_delivery` | `false` | The response is the result of the delivery |
| `response_timeout_sec` | `120` (other pools: `30`) | How long to wait for a response |
| `window_size` | `5000` (other pools: `10`) | Messages in progress per connection |
| `max_tps` | no limit (other pools: required) | Messages per second over all connections ([tuning.md](tuning.md)) |
| `enquire_link_sec` | `15` (all pools) | Seconds between two `enquire_link` per connection ([tuning.md](tuning.md#keep-alive)) |
| `interface_version` | `5.0` (other pools: `3.4`) | Must be 5.0, see [Reason of a failure](#reason-of-a-failure) |
| `retry_schedule_sec` | `[60, 120, 300, 600, 1800, 3600]` | Wait before each new attempt; the last value repeats |
| `retry_max_age_min` | `1440` | Give up after this time, or at the end of the message's `validity_period` if that comes first |
| `request_alert` | `false` | Ask to be told when an absent handset is back |
| `alert_fallback_min` | `60` | Try again after this time when an alert was promised but did not come |
| `password_env` | | Environment variable with the password (any pool) |
| `path` | `smpp` | What is behind the pool, for the stage metrics and the dashboard: `smpp` (an SMSC), `map` (ss7-gateway) or `diameter` (the Diameter gateway). `map` and `diameter` need `response_after_delivery` |
| `fallback_on` | | Results of the subscriber lookup on which the message goes to the route's next pool, see [Next pool of the route](#next-pool-of-the-route). Only for `path` `map` and `diameter`; empty: never |

## Results

| Response | What the gateway does |
|----------|-----------------------|
| Success | `forwarded`; the receipt follows as usual |
| Temporary failure | Keeps the message and tries again on the schedule |
| Refused because the network gateway stops or has no network | Goes to the route's next pool at once; without one it is a temporary failure |
| `ESME_RTHROTTLED`, `ESME_RMSGQFUL` | Tries again after 5 seconds; does not count as an attempt |
| Permanent failure | Receipt with `UNDELIV` |
| Outcome unknown | Receipt with `UNKNOWN`; the message is not sent again |
| Still failing at the end of the retry time | Receipt with `EXPIRED` and the last error |

The optional parameter `delivery_failure_reason` decides between temporary and permanent: 0
(destination unavailable) and 3 (temporary network error) are temporary, 2 (permanent network
error) is permanent. With 1 (destination address invalid) or without it the `command_status`
decides, in the same way as for other pools.

If the route of a waiting message changes, to a pool without `response_after_delivery`, to pools that
are all down, or because no route matches any more, the message keeps its deadline and is tried on the
default schedule (every 30 seconds while there is no way south). It is not lost, and an unknown
outcome is still not sent again. Each such attempt is a warning in the log and counts in
`smscgw_held_route_changed_total`, because the change can also be a mistake.

A pool with `response_after_delivery` can also answer that it does not know the outcome, with
`command_status` 0x00000400.

Receipts that the gateway creates for a failed message carry the network error in `err` and
`network_error_code`, and any vendor parameters (0x1400 to 0x3FFF) of the response. The text of the
error is in the message log, in `reason` of `GET /api/v1/sms/{id}`, and in the log file.

## Next pool of the route

A route's `failover` strategy skips a pool that is down. A network gateway that is up can still be the
wrong one for a subscriber: diameter-gateway cannot reach a handset whose HSS entry names only an MSC.
`fallback_on` of the pool lists when such a message goes to the route's next pool in the same attempt, as
`GW_5G_FALLBACK_ON` does for the 5G module ([5g.md](5g.md#paths-per-subscriber)). It is routing policy,
so it is empty unless you set it: the message then fails with that result, or is tried again on the
same route.

| Condition | Meaning | Causes in `0x1401` |
|---|---|---|
| `not_diameter` | the HSS names only nodes without a Diameter identity: they need MAP (`path` `diameter` only) | code 315 |
| `unknown_user` | the HLR or HSS does not know the subscriber | MAP 1, Diameter 5001 |
| `absent` | the HLR or HSS says that the subscriber is absent | MAP 6 and 27, Diameter 5550 |
| `no_lookup` | the HLR or HSS could not be asked or did not answer | codes 301 and 302, temporary failures of TCAP, SCCP or Diameter |

Only failures of the lookup, before anything was sent to the handset, count. A failed delivery, an answer
of the handset and an unknown outcome (a timeout, a broken connection, `command_status` 0x00000400)
never move a message to another pool: the handset could get it twice. Without a next pool in
the route the result stays what it was. If there is one but it is not connected (its gateway restarts, for example),
nobody can say yet that the message cannot be delivered: it waits and is tried again every 30 seconds until its deadline,
from the first pool on. `smscgw_path_fallback_total{from, to, reason}` counts the hand-overs, and a
later attempt starts with the first pool again.

Example: 4G over Diameter, MAP for subscribers that are only on 2G or 3G.

```json
{
  "pools": [
    {"name": "sgd", "path": "diameter", "host": "127.0.0.1", "port": 2776, "system_id": "smsc",
     "password_env": "SGD_PASSWORD", "response_after_delivery": true, "fallback_on": ["not_diameter", "unknown_user"]},
    {"name": "ss7", "path": "map", "host": "127.0.0.1", "port": 2775, "system_id": "smsc",
     "password_env": "SS7_PASSWORD", "response_after_delivery": true}
  ],
  "mt_routes": [{"prefix": "*", "strategy": "failover", "pools": [{"name": "sgd"}, {"name": "ss7"}]}]
}
```

### When a gateway goes

With two gateways in a route (`round_robin` or `failover`), a message that one of them did not get goes to the other at
once, in the same attempt. `fallback_on` is not needed for this. It applies to two kinds of message:

- Not sent yet when the connection was lost (`reason` `not_connected`). This also holds for pools without
  `response_after_delivery`. A connection that hangs counts as lost when an `enquire_link` gets no answer.
- Refused by a network gateway (`path` `map` or `diameter`) before it did anything, because it stops or has no connection to
  the network (`reason` `not_ready`): cause `0x1401` with stage 3, class temporary, layer 4 and code 301.

A message that was sent and has no answer when the connection breaks has an unknown outcome and never goes to the other
gateway. If no other pool of the route is connected, a message that was not sent waits for the connection, and a refused one
is tried again on the schedule.

## Unknown outcomes

This holds for every pool, also for an SMSC that accepts first. The outcome of a message is unknown when it was sent and no
answer came: the response timed out, the connection broke, or go-smsc itself crashed. The next hop may have the message, and a second copy of
a SIM OTA command is a replay, so go-smsc never sends it again. It sends again only what was certainly not sent, or what the next hop
refused.

The sender decides, and can see it in these places:

| Where | What |
|---|---|
| SMPP | a receipt with `stat:UNKNOWN` |
| `GET /api/v1/sms/{id}` | `dlr_status` `UNKNOWN`; `status` is `failed` |
| HTTP callback, CDR | `status` `UNKNOWN` |
| Message log | `dlr_status` `UNKNOWN` with the reason |
| Metric | `smscgw_submit_total{status="failed_unknown"}` |

At most the messages in the window end this way. A client that sends such a message again has to accept that the handset can get it twice.

## Reason of a failure

The reason comes in the optional parameters of the negative `submit_sm_resp`. SMPP 5.0 is not
consistent here: section 4.2.5 defines them for that PDU, but section 3.2.1.3 says that a response
with an error should have no body and that the receiver should ignore one. The SMSC has to send
them. Without them the gateway only has the `command_status`.

## Alerts

A mobile network can report when a handset that was switched off, out of coverage or out of memory
is back. This costs extra signalling for each failed message, so it is off by default. The first of
these that is set decides:

1. `set_dpf` (0x0421) in the client's `submit_sm`, or `request_alert` in the REST request
2. `request_alert` of the client account
3. `request_alert` of the pool

If the response says that the alert is set (`dpf_result` 1), the message waits for it, with
`alert_fallback_min` as the safety net. On `alert_notification` the messages for that number are
sent within about 10 seconds, one after the other. The start is spread at random, so that many
handsets coming back together do not cause a burst. An alert also releases messages that did not
ask for one.

## Throughput

With answers after the delivery, throughput per connection is the window divided by the delivery
time: a window of 10 and 2 seconds per delivery give 5 messages per second, a window of 5000 gives
2,500. [tuning.md](tuning.md) has the settings and the trade-offs.

Each pool has its own queue and its own workers, as many as its window. Messages that come in faster
than a pool can deliver them wait, in memory and then in the store, and follow as soon as there is
room. A pool that is slow or does not answer holds up its own messages only.

## Stop and crash

An accepted message stays in the store until its result is stored there, also while it waits in
memory for its turn. After a stop or a crash the gateway sends what was not sent yet. The outcome of a message
that was sent and had no answer is [unknown](#unknown-outcomes). These are the messages in the window at that moment; one that
still waited for its turn was not sent and follows.

A pool with `response_after_delivery` sends the receipt of a delivered message right behind its answer, and only once. If
the gateway stopped or crashed between the two, or before the client or the store had the receipt, it waits 10 seconds
after the restart for the pool's own receipt. Then the client gets one from the gateway: `DELIVRD`, as the pool had answered,
with the time of that answer as `done date`. It has no vendor parameters such as an OTA proof of receipt. A receipt that comes
later still is dropped, and the message is not sent again. Its `reason` says that the gateway made the receipt. After a crash in the
moment in which a receipt was being handed over, the client can get a second one for the same message id, which can say `UNKNOWN`. The
first one counts. If a pool sends no receipts at all, this concerns only the messages of the last two minutes before the stop.

Other pools are SMSCs: they keep a receipt that the gateway did not confirm and send it again, and it can come hours
later. The gateway knows the message for `GW_MESSAGE_TTL_HOURS` (24) and sends no receipt of its own. SMPP has no time limit for receipts.

A message is acknowledged only when it is in the database, so a crash loses none ([postgresql.md](postgresql.md#what-is-safe-when)).

## Metrics

- `smscgw_submit_total{status="failed_temporary|failed_throttled|failed_permanent|failed_unknown"}`
- `smscgw_alert_total{result="released|nothing_held"}`
- `smscgw_held_route_changed_total{route_now="pool_without_policy|pool_down|no_route"}`
- The stage metrics ([stage-metrics.md](stage-metrics.md)) count each attempt as `delivered`, `absent_subscriber`,
  `unknown_subscriber` or `failed`, and a refusal with `ESME_RTHROTTLED` or `ESME_RMSGQFUL` as back-pressure received
  (and as `failed` when the message then runs out of time).
  `pipeline_stage_queue_depth{queue="coverage"}` are the messages that wait for the handset to come back.
