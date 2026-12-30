# Stage metrics

A message chain has several processes: an application that sends, this gateway, a gateway into the mobile
network, the network itself. Each of them reports the same six series, so that one screen can show the
traffic through all of them and find the stage that limits it. The series of this gateway have the labels
`stage="go_smsc"` and `instance`, the value of `GW_INSTANCE` (default: the SMPP listen address).

| Series | Type | In this gateway |
|---|---|---|
| `pipeline_stage_inflight` | gauge | submits sent to the next SMSC and not answered yet: the SMPP window in use, all pools together |
| `pipeline_stage_capacity` | gauge | window size times connections, summed over the southbound pools |
| `pipeline_stage_rate_limit_per_second` | gauge | the submit rate limits of the bound clients added up (`max_tps` of the client, else `GW_RATE_LIMIT_TPS`); 0 if no client is bound or one has no limit |
| `pipeline_stage_queue_depth{queue}` | gauge | messages waiting, by queue (below); add them up for the total |
| `pipeline_stage_messages_total{outcome,path}` | counter | message attempts by how they left the gateway and the delivery path they took (below) |
| `pipeline_stage_backpressure_received_total` | counter | submits the next SMSC refused with `ESME_RTHROTTLED` or `ESME_RMSGQFUL`; they are sent again |

## Queues

| `queue` | Messages |
|---|---|
| `ready` | accepted and waiting for a forward worker, or stored because the forward queue was full |
| `retry` | waiting for the next attempt: after a failed submit, after back-pressure, or while their pool is down |
| `coverage` | waiting for the handset to come back: the last answer had `delivery_failure_reason` 0 (destination unavailable) |

## Outcomes

Each attempt has one outcome. A message that is tried again counts once per attempt. A refusal with
back-pressure is not an outcome, because the message is sent again; if it is not sent again after all (no
retries left, or the next attempt would be past its validity period), it counts as `failed`.

| `outcome` | The attempt ended because |
|---|---|
| `forwarded` | the next SMSC accepted it and reports the result in a receipt |
| `delivered` | a pool with `response_after_delivery` answered with success |
| `throttled` | the client went over its rate limit and got `ESME_RTHROTTLED` |
| `unknown_subscriber` | the answer had a `network_error_code` of type GSM with MAP error 1 |
| `absent_subscriber` | the same with MAP error 5, 6 or 27 |
| `rejected` | the source address or the prefix filter of the client, or a filter (blocked number, sender ID or keyword), refused it, or a REST request had no number or text |
| `failed` | any other error: no route, no answer, an error response, the store could not keep it, the validity period ended, or back-pressure and no further attempt |

All outcomes are reported from the start, at 0, on every path.

## Paths

The `path` label says which kind of next hop an attempt went to. Sum over it for the contract's
per-outcome series; the console and the PromQL below do.

| `path` | Next hop |
|---|---|
| `smpp` | an SMPP pool to an SMSC (pool `path` smpp, the default) |
| `map` | an SMPP pool to ss7-gateway (pool `path` map) |
| `diameter` | an SMPP pool to the Diameter gateway (pool `path` diameter) |
| `smsf` | the 5G module, delivered to or failed at an SMSF (SMS over NAS) |
| `ipsmgw` | the 5G module, IP-SM-GW (SMS over IP) |
| `smsrouter` | the 5G module, SMS Router |
| `5g` | the 5G module, ended at the routing lookup (UDM, NRF) before a node was chosen |
| `device` | the device route |
| `none` | ended before a next hop was chosen: refused here, throttled, no route |

An attempt the 5G module hands to the route's next pool ([5g.md](5g.md#paths-per-subscriber)) is
counted once, on the path that ended it. The gauges have no `path` label: the window of the 5G
module counts in `pipeline_stage_inflight` and `pipeline_stage_capacity` like a pool's.

```promql
# how full each gateway is
pipeline_stage_inflight{stage="go_smsc"} / (pipeline_stage_capacity{stage="go_smsc"} > 0)

# outcomes per second
sum by (instance, outcome) (rate(pipeline_stage_messages_total{stage="go_smsc"}[1m]))

# outcomes per second by delivery path
sum by (instance, path, outcome) (rate(pipeline_stage_messages_total{stage="go_smsc"}[1m]))
```

Scrape the gateway with `honor_labels: true`, so that its own `instance` label is kept.
