# Tuning a chain

For a system of several parts in a row: an application (for example an OTA engine), go-smsc, and
behind it an operator's SMSC, a MAP or Diameter gateway or a 5G core. The settings of go-smsc itself
are in [tuning.md](tuning.md); the other parts have their own guides.

```
application ──> go-smsc ──┬──> operator's SMSC          accepts first, receipt later
                          ├──> MAP or Diameter gateway  answers after the delivery
                          └──> 5G core                  answers after the delivery
```

## The rule

**messages per second = messages in flight / seconds per answer**, at every link. The chain is as
fast as its slowest link. A large window behind a small one does nothing, and a large one in front of
a small one only moves the queue.

| Link | Answer time | Messages in flight for 1,000 per second |
|---|---|---|
| Application to go-smsc, same site | 1 to 5 ms: go-smsc answers when the message is stored | 1 to 5 |
| Application to go-smsc, 50 ms away | about 55 ms | 55 |
| go-smsc to an operator's SMSC | 10 to 300 ms | 10 to 300; the agreed rate comes first |
| go-smsc to a gateway that answers after the delivery | 1 to 5 s | 1,000 to 5,000 |
| Gateway to the network | the same 1 to 5 s | 1,000 to 5,000 |

## Limits that fit each other

Set them from the network backwards.

1. **Network.** What may you send, and how long does an answer take? For somebody else's network ask
   for the rate. We found no published rate for SMS over SS7 or Diameter, so there is no usual value
   to fall back on.
2. **Gateway.** Messages in progress = rate × answer time. Every limit on the way must be at least
   that: per SMPP session, in total, and per connection to the network.
3. **go-smsc.** `connections` × `window_size` of the pool = the gateway's limit per client, not more.
   What is over it comes back as `ESME_RTHROTTLED` 5 seconds later.
4. **Application.** The window to go-smsc only covers the round trip: 100 is enough for 1,000 per
   second up to 100 ms away. go-smsc holds the queue.

Several senders in front of one gateway share its total. Two go-smsc with 5,000 each fill a gateway
that allows 10,000.

## Defaults

| Link | Default | Reason |
|---|---|---|
| Application to go-smsc | 100 per connection | more brought nothing in the measurements below |
| go-smsc to our own gateway | 5,000 | 1,000 per second with 5 seconds per delivery |
| go-smsc to an operator | 10, and the agreed rate must be entered | what most operators publish ([tuning.md](tuning.md#what-operators-allow)) |

## What a crash costs

| What stops | Messages with an unknown outcome |
|---|---|
| The application | those it had sent to go-smsc and not seen answered: a few |
| go-smsc, in front of an SMSC that accepts first | its window. They are sent again, so the SMSC can have them twice |
| go-smsc, in front of a gateway that answers after the delivery | its window. They are not sent again; the sender gets a receipt with `UNKNOWN` |
| The gateway, or the network behind it | all it had in progress, reported in the same way |

go-smsc writes to the disk every 10 ms. When it crashes, messages it accepted in the last 10 ms or so
can be lost without a receipt, waiting ones too: at 1,000 per second about ten. The window does not
change that.

So the window between go-smsc and a gateway is most of the price of a crash. If a doubtful message is
expensive, as for a SIM command, set it to rate × answer time and no higher.

## A slow or dead part

- go-smsc keeps the messages of each next hop apart. One that does not answer holds up its own
  messages only.
- Behind one gateway the messages of all networks share a window. A serving node that does not answer
  keeps each message for the whole delivery timeout: 100 per second to a dead node with a timeout of
  30 seconds take 3,000 places. The gateway should stop sending to such a node after a few messages
  and refuse them as temporary failures; then go-smsc tries again on its schedule. Give a network you
  do not trust its own pool and its own gateway client.
- If answers get slower, a larger window keeps the rate up but does not make the network faster. If
  the answer time grows with the window, the network is full: lower the window.

## Find the bottleneck

Every part reports `pipeline_stage_inflight` and `pipeline_stage_capacity`
([stage-metrics.md](stage-metrics.md)). Start at the network and walk back:

1. `pipeline_stage_inflight / pipeline_stage_capacity` near 1: this part's limit holds the chain
   back, or the part behind it is slow. Compare the answer time with the usual one.
2. Not near 1, but `pipeline_stage_queue_depth` grows: the part itself is busy (CPU, disk, database).
3. Neither: look one part further to the front.

With enough window the limit is mostly the CPU and, in front of go-smsc, the application's database.
In a load test of an OTA platform on one server with 4 cores (December 2026) the chain reached 860 to
1,070 cards per second, the server had no CPU left and Postgres used about half of it. go-smsc used
half a core. A larger window would not have helped there. The same chain with a window of 400 instead
of 5,000 towards a gateway with 2 seconds per delivery reached 196 per second.

## Recipes

| Goal | Application | go-smsc | Gateway |
|---|---|---|---|
| Operator says 100 per second, window 10 | window 100 | `max_tps` 100, `window_size` 10 | |
| Campaign as fast as possible, 2 s per delivery, 1,500 per second | window 100 | `window_size` 5,000 (1,500 × 2 = 3,000) | at least 3,000 in progress, and per network connection |
| Never overload the network | a throttle per campaign | `max_tps` on the pool | a rate limit per client |
| Fewest unknown outcomes, 200 per second, 2 s | window 10 | `window_size` 400 | |
| Answers after 5 s, 1,500 per second | window 100 | two connections with 5,000 (1,500 × 5 = 7,500) | at least 7,500 in progress |
| SCTP loses packets | | | larger socket buffers first, then fewer messages in flight |

### SCTP loses packets

On Linux an SCTP socket has a receive buffer of about 200 KB by default, and the kernel counts about
a kilobyte for every small message. A few hundred answers at the same moment fill it. The kernel then
drops packets, and the association stands still until they are sent again, about a second later.
Throughput falls to a fraction although the CPU is idle.

```bash
cat /proc/net/sctp/snmp | grep -E 'SctpInPktDiscards|SctpT3RtxExpireds'   # growing: this is it
sysctl -w net.core.rmem_max=4194304 net.core.wmem_max=4194304             # and ask for it in the program
sysctl -w net.sctp.rto_min=300                                            # ms; not below the peer's SACK delay of 200
```

Measured with a Diameter gateway and 10,000 messages in flight on one association: 3,010 messages per second and 2,300
dropped packets with the default buffers on both sides, 20,400 and none with 4 MB. Some programs, osmo-stp among them, do not
ask for a size; they get `net.core.rmem_default`.

If the other side drops the packets, only fewer messages in flight help, or more associations.

## Measured

30 December 2026, on one shared x86 server (Ryzen 5 3600) in containers with 7 of its 12 threads and, for the chain,
another 4 for Postgres. Other work ran on it, so figures vary by a fifth and more between runs.

**go-smsc alone**, one connection to a mock that answers after the delivery, one client. Messages per second:

| Answer after | Window 1,000 | 5,000 | 10,000 |
|---|---|---|---|
| 1 s | 895 | 4,270 | 6,910 |
| 5 s | 191 | 766 | 1,490 |

With a window of 5,000 and answers at once or after 100 ms it reached 8,000 to 9,200 per second: there the gateway
itself is the limit. It used 1 to 3 cores and 120 to 460 MB. The runs for 5 s last two answer times, so their start and end weigh on them.

**Application to go-smsc.** With 20 ms round trip a window of 10 gave 460 per second and 100 gave 2,800 to 3,500. A window
of 500 or 1,000 was not faster. On the same machine 50 were enough for 5,800 per second.

**The whole chain** with 1 s per delivery: an OTA engine with its database, go-smsc, a gateway and an emulated network;
20,000 cards, two runs each:

| Chain | Cards per second | p50 | p99 | Not completed |
|---|---|---|---|---|
| through the Diameter gateway | 621, 598 | 1.06 s | 1.2 s | 0 |
| through the MAP gateway | 577, 635 | 1.07 s | 1.3 to 1.7 s | 0 |

At most 1,240 messages were in flight, a quarter of the window: the engine and its database were the limit, not the
windows. Ten times the limit in the gateway did not change the rate.

**One dead next hop** beside a healthy one at 1,000 per second: the healthy one delivered all 20,000 messages at 988 per
second, p50 0.12 s, the same as with the other one idle.

**5G core**, a mock SMSF with 100 streams per connection: 4,350 per second with 1 s per answer and the window of 5,000,
over 50 HTTP/2 connections; 971 with a window of 1,000.
