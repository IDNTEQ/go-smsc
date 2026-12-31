# Tuning limits

How many messages go-smsc sends at a time and per second, what each limit costs, and how to find the
one that holds messages back. For several of our products in a row see
[tuning-chain.md](tuning-chain.md).

## How throughput comes about

**messages per second = messages in flight / seconds per answer**

A message is in flight from its `submit_sm` until the `submit_sm_resp`. An SMSC that accepts first
answers in milliseconds. A network gateway that answers after the delivery takes as long as the
handset: often 1 to 5 seconds.

Example: an operator allows 100 messages per second and answers after 80 ms. In flight:
100 × 0.08 = 8. A window of 10 is enough. If the answers take 300 ms, 30 have to be in flight: a
window of 10 gives 10 / 0.3 = 33 messages per second. Ask for a window of 30, or for three
connections.

A larger window than that adds nothing to the rate. It adds messages whose outcome nobody knows
when something breaks.

## Two kinds of next hop

| | Somebody else's SMSC | Our own gateway |
|---|---|---|
| Pool setting | default | `response_after_delivery` |
| What counts | the agreement: messages per second first, then window and connections | our own capacity, and how many unknown outcomes a crash may cause |
| Defaults | 1 connection, window 10, and `max_tps` must be entered | 1 connection, window 5,000, no rate limit |

go-smsc does not guess an operator's rate. A new pool without `max_tps` is refused; 0 says that
there is no limit, for example for an SMSC of your own.

## Settings

| Setting | Default | What it limits | Raise it when | Lower it when | What you risk |
|---|---|---|---|---|---|
| `max_tps` (pool) | required; none for our own gateways | messages per second over all connections of the pool, evenly spaced | the operator agreed to more | the operator answers `ESME_RTHROTTLED` or complains | too high: refused messages, a blocked account. Too low: a slow campaign |
| `window_size` (pool) | 10; 5,000 with `response_after_delivery` | messages in flight per connection. More wait | the pool is held back by its window and the other side allows more | the other side refuses with `ESME_RTHROTTLED`, or fewer unknown outcomes matter more than speed | every message in the window has an unknown outcome after a crash |
| `connections` (pool) | 1 | SMPP sessions; the window counts per connection | the operator allows more, and one lost connection must not stop the traffic | binds are refused | a bind past the agreed number is refused, or cuts off another one |
| `response_timeout_sec` (pool) | 30; 120 with `response_after_delivery` | how long a message waits for its answer | answers come later than that | a dead next hop must be noticed sooner | too short: a message that was delivered counts as failed or unknown, and other pools send it again |
| `enquire_link_sec` (pool) | 15 | time between two `enquire_link` per connection; 5 to 600 | the operator asks for fewer | the operator or a firewall drops quiet connections sooner | too long: a dead connection is found late. See [Keep-alive](#keep-alive) |
| `GW_FORWARD_QUEUE_SIZE` | 10,000 | messages in memory per next hop. More wait on the disk; none is lost | rarely | memory is short | memory: about 1 KB per message |
| `GW_5G_WINDOW` | 5,000 | deliveries in progress in the 5G core | it holds messages back | the UDM or SMSF answers 429 or 503 | as `window_size` |
| `GW_5G_MT_TIMEOUT` | 60 s | wait for the SMSF or IP-SM-GW | phones answer later | | too short: unknown outcomes |
| `max_tps` (client account) | no limit | what one client may send per second, over all its sessions. More gets `ESME_RTHROTTLED` | the client needs more | one client crowds out the others | |
| `max_binds` (client account) | no limit | sessions of one client | | a client opens too many | |
| `GW_RATE_LIMIT_TPS` | no limit | the same for clients without their own `max_tps` | | | |
| `GW_DRAIN_TIMEOUT_SEC` | 60 | how long a planned stop waits for the messages in flight | answers take longer than that | a restart must be quick | too short: unknown outcomes at every restart |
| `GW_MAX_SUBMIT_RETRIES`, `GW_SUBMIT_RETRY_INTERVAL_SEC` | 3, 10 s | attempts after an error of an SMSC that accepts first | the SMSC has short outages | | more attempts keep a dead message longer |
| `retry_schedule_sec`, `retry_max_age_min` | 1 min to 1 h, 24 h | attempts to an absent handset ([delivery-retry.md](delivery-retry.md)) | | the network must be spared | each attempt is one more lookup in the network |

Pool settings are in the admin UI under **Next-hop pools**. A saved change connects the pool again.
The bootstrap file only creates pools that do not exist yet.

Fixed limits: a full window holds up only the pool's own messages, each pool has its own queue and
workers. Up to 25,000 receipts per southbound connection queue in memory; after that go-smsc reads more slowly and the
SMSC waits. For the client side see [Slow and frozen clients](#slow-and-frozen-clients).

## Slow and frozen clients

A client session can delay only the receipts and MO messages that were already sent to it. Other clients, and other
sessions of the same client, are not affected.

- **Window.** Each client session has up to 100 `deliver_sm` without an answer. With 20 ms to the client that is 5,000 per
  second and session. When a session is full, the next message goes to another session of the client, or waits in the store
  until one has room.
- **Hand-over.** go-smsc waits 20 ms for room and the client's answer. After that the message is in the store, the SMSC gets its
  answer, and the southbound connection goes on with the next one. So one southbound connection passes on at least 5,000
  per second, however slowly the clients answer.
- **No answer.** A client has 10 seconds to answer. Then the message goes to a session that has room, usually within a
  second. The session that did not answer gets nothing until something comes from it, and then one message at a time until
  it answers one. When a session ends, what it had not answered goes to another one at once.

A message can come twice in one case: a session received it, and did not answer within 10 seconds or before it ended.
SMPP has no way to ask whether it was processed. That is at most 100 messages per frozen session. If the late answer comes
before the message was sent again, it counts and there is no second copy. Clients recognise a second receipt by its
message id.

A client whose sessions are all frozen gets its messages when one answers again or binds again. Until then they wait in the
store, for up to `GW_MAX_RETRY_AGE_MIN` (60 minutes).

## Slow and hanging webhooks

HTTP callbacks (receipts of REST messages with a `callback_url`, MO routes with an http target) go through a queue in the
store, one per target. A target is the scheme, host and port of the URL. A slow or hanging target delays only its own queue;
no pool, client or other target waits for it.

- **Requests at the same time.** A target gets up to 10 at first. The number grows by one with each callback it takes, up to 50, and
  halves with each failure. With 50 ms per answer, 50 are 1,000 callbacks per second. All targets together get up to 1,000.
- **A target that fails.** No answer within 10 seconds, no connection, 5xx, 408 and 429 count against the target. It soon gets
  one request at a time, with 5 seconds after each failure. When it answers again, the number grows back. Another
  4xx is about that one callback and does not slow the others.
- **Attempts.** A callback is sent again after 5 seconds, 30 seconds and 3 minutes. A receipt is given up after the
  fourth attempt, an MO after `GW_MAX_RETRY_AGE_MIN`. What waits for a failing target longer than that is given up too, even
  without four attempts, or its queue would grow for ever. A callback that is given up is in the log as an error and in
  the message log as `callback: failed`.
- **Memory and restart.** At most 64 waiting callbacks per target are in memory, the others in the store. All of them survive a restart.
  A request that a stop or crash cuts off is sent again, so its target can get it twice.

`smscgw_callbacks_waiting` is the number that waits, `smscgw_callback_total{status}` counts `success`, `retry` and `failed`.

Two webhooks on the same host and port are one target: if one path hangs, the other waits with it. Give them different host
names if that matters.

## Keep-alive

go-smsc sends an `enquire_link` on every connection of a pool every `enquire_link_sec`, also while messages flow. When no
answer comes within 10 seconds it closes the connection and connects again 5 seconds later at the latest. So a dead
connection is found within 25 seconds with the default. The messages in flight on it count as unknown or are sent again,
as after a crash. While its own receipt queue is full go-smsc does not read, and does not hold a missing answer against
the other side.

15 seconds suit every provider that publishes a value:

| | Published |
|---|---|
| [Vodafone Germany](https://www.vodafone.de/media/downloads/pdf/smpp.pdf) | sent by the client every 15 seconds |
| [OpenMarket](https://www.openmarket.com/docs/Content/apis/v4smpp/things-to-know.htm) | every 20 seconds recommended; the connection is dropped after 30 seconds without a PDU |
| [Infobip](https://www.infobip.com/docs/essentials/smpp-specification) | at least every 30 seconds; dropped after 75 |
| [Sinch](https://developers.sinch.com/docs/sms/smpp/connectivity), [OVHcloud](https://docs.ovhcloud.com/en/guides/web-cloud/messaging/sms/smpp-specification.md) | every 30 seconds |
| [Twilio](https://twilio.com/docs/smpp/key-concepts), [LINK Mobility](https://a.storyblok.com/f/151608/x/4cea9c0c2e/smsc-smpp-user-guide-1-4.pdf) | every 60 seconds |

We found nobody who refuses an `enquire_link` that comes more often. If an operator counts it towards the rate, one in 15
seconds per connection makes no difference.

For client connections, `GW_ENQUIRE_LINK_SEC` (15) is the time between two `enquire_link` and `GW_IDLE_TIMEOUT_SEC` (75) is
how long a connection can stay up without a single PDU from the client. They were 30 and 120. What they decide is when a
dead session gives back its place under `max_binds`, and when its client counts as away, so that its MO messages can go to
another client. They no longer decide how long receipts wait.

- A client that answers `enquire_link` is never cut off, on a slow link either: it would have to miss five in a row. Any
  other PDU counts too.
- 75 seconds also leave room for a client that ignores ours and sends its own every 60, the longest interval in the table
  above. Infobip uses the same 75.
- Lower values find a frozen client sooner, but they also end sessions that are only paused, for example during a long
  garbage collection or a VM migration. A session that comes back has lost nothing.

## What happens at a limit

| Limit | What go-smsc does |
|---|---|
| `window_size`, `max_tps` of a pool, `GW_5G_WINDOW` | the message waits, in memory or on the disk |
| The next hop answers `ESME_RTHROTTLED` or `ESME_RMSGQFUL` | the message is sent again after 5 seconds, for up to 24 hours. It does not count as an attempt |
| `max_tps` of a client, `GW_RATE_LIMIT_TPS` | the client gets `ESME_RTHROTTLED`; nothing is stored |
| `max_binds` | the bind gets `ESME_RBINDFAIL` |

## Find what holds messages back

The dashboard names it: "smsc-a is held back by its window: 10 of 10, 1,240 waiting". The page of the
pool shows the same. In Prometheus:

| Metric | Meaning |
|---|---|
| `smscgw_pool_waiting{pool}` | messages waiting for this next hop. 0: it is not the bottleneck |
| `smscgw_pool_in_flight` / `smscgw_pool_window` | near 1 while messages wait: the window |
| `smscgw_pool_held_back_total{pool,limit}` | messages that came while `window` or `rate` was at its limit |
| `rate(smscgw_pool_held_back_total{limit="rate"}[1m])` | above 0: this pool is at its `max_tps` (`smscgw_pool_max_tps`) |
| `rate(smscgw_submit_total{status="forwarded"}[1m])` | messages per second of all pools together |
| `pipeline_stage_backpressure_received_total` | the next hop refuses messages as too many |
| `smscgw_throttled_total` | go-smsc refuses a client's messages |

1. Messages wait and the limit is `rate`: the agreed rate is used up. That is the most you can get
   from this operator.
2. Messages wait and the limit is `window`: look at the answer time. If it is normal, raise the
   window. If it has grown, the next hop is slow and a larger window only makes its queue longer.
3. Messages wait and no limit is named: go-smsc itself is busy. Look at the CPU and the disk.
4. Nothing waits: the bottleneck is in front of go-smsc, often the client's own window.

## Recipes

### The operator says 100 messages per second with a window of 10

```json
{"name": "operator", "host": "smsc.example.com", "port": 2775, "system_id": "us", "password_env": "OPERATOR_PASSWORD",
 "connections": 1, "window_size": 10, "max_tps": 100, "enquire_link_sec": 15}
```

Ask how often the operator wants an `enquire_link`. Ask whether the window and the rate count per connection or for the whole account. `max_tps` counts
all connections of the pool, `window_size` each one. With answers after more than 100 ms this pool
stays below 100 per second; then ask for a larger window. Ask also whether receipts count towards
the rate: with some operators they do.

Measured with `max_tps` 100 and 1,000 against a mock SMSC: 99 and 984 per second, whatever the client
sent, and no message lost.

### Send a campaign as fast as possible

Give each part what the next one takes: window = target rate × answer time. For 2,000 per second
through a network gateway that answers after 2 seconds that is 4,000, below the default of 5,000.
Towards an operator only the agreement helps.

### Never overload the network

Set `max_tps` also for a pool with `response_after_delivery`. A window alone does not limit the rate:
5,000 in flight at 0.1 seconds are 50,000 per second.

### Fewest unknown outcomes after a crash

Every message in the window at a crash ends as unknown: go-smsc does not send it again, because the
handset may have it (an SMSC that accepts first can get it twice). So the window is the largest
number of doubtful messages. Set it to rate × answer time and not more: at 200 per second and 2
seconds that is 400 instead of 5,000.

Measured with `kill -9`, a pool with `response_after_delivery` and answers after 5 seconds:

| Window | Unknown outcomes | Serves again after |
|---|---|---|
| 100 | 100 | 0.4 s |
| 1,000 | 1,000 | 0.6 s |
| 5,000 | 5,000 | 1.0 s |
| 10,000 | 10,000 | 1.6 s |

A planned stop is not a crash: go-smsc then waits for the messages in flight ([stopping](../README.md#stopping)).

Messages that wait for room in the window are not among them. Whatever the window, a crash can also lose the messages
accepted in the last 10 ms or so, without a receipt: they were not on the disk yet
([delivery-retry.md](delivery-retry.md)). In front of an SMSC that accepts first, a window of
1,000 left 1,000 messages at the SMSC twice.

### The network answers slowly

Answers after 5 seconds and a window of 5,000: 1,000 per second. Raise `window_size`, then check that
the next hop allows as many in progress. Keep `response_timeout_sec` well above the slowest answers.
The other pools are not affected.

## What operators allow

What mobile operators and aggregators publish about their SMPP access, read in December 2026. Your
contract decides.

| | Window | Connections | Messages per second | Kind of source |
|---|---|---|---|---|
| [SMPP 3.4, 2.9](https://smpp.org/SMPP_v3_4_Issue1_2.pdf) | 10 recommended at most | | | specification |
| [Telia Company](https://cdn.messaging.teliacompany.com/documents/developer/index.html) | 10, more are rejected | per service | | operator |
| [Elisa Estonia](https://elisa.ee/files/ariklient/lisateenused/grupi-sms/SMPP_Implementation_Guide.pdf) | 10 unless agreed | 2 | | operator |
| [Swisscom](https://documents.swisscom.com/product/filestore/lib/fc6991f7-4bfa-4102-a23f-e2167aaa3d11/sms_la_smpp_manual_v2.0.pdf) | 1, up to 10 | up to 5 | 10, receipts and queries included | operator |
| [Telia Estonia](https://telia.ee/images/documents/juhendid/eng/MultiSMS_manual_eng.pdf) | 300 | 4 | 10 | operator |
| [Sinch](https://developers.sinch.com/docs/sms/smpp/connectivity) | 10 | 2 | 10 per connection | aggregator |
| [LINK Mobility](https://a.storyblok.com/f/151608/x/4cea9c0c2e/smsc-smpp-user-guide-1-4.pdf) | 20 | | 10 per account | aggregator |
| [OVHcloud](https://docs.ovhcloud.com/en/guides/web-cloud/messaging/sms/smpp-specification.md) | 10 | 1 | 20 per connection | aggregator |
| [BulkSMS](https://bulksms.com/developer/smpp/) | 20 | 10 | 40 | aggregator |
| [8x8](https://developer.8x8.com/connect/docs/smpp-connection) | | 4 | 50 per connection | aggregator |

Eight of the 13 providers that publish a window say 10. Rates start between 5 and 50 per second, most
often at 10, and are raised on request; whether they count per connection or per account differs.
Over the rate most answer `ESME_RTHROTTLED`; BulkSMS writes that it later drops messages without an
answer and may end the session. Answer times to allow for are 10 to 60 seconds. We found no published
limits of many large operators, among them Orange, Telefónica, Deutsche Telekom, MTN, Verizon and
AT&T, so this table says nothing about them.
