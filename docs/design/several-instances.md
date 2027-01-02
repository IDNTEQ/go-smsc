# Several instances

How go-smsc can run as several instances on several servers, so that losing a server does not stop messages, and a
second server adds capacity.

Status: built, in the pull requests 65 to 72. This document has the reasons and the measurements; how to run it is in
[postgresql.md](../postgresql.md). Where the code came out different from the first plan, the text says so.

## Where we were

Before this, one instance had everything: the client sessions, the queues, the store. The store is Pebble, a database inside the
process that writes to a local directory. A restart loses nothing, but:

- when the server is gone for good, every message that waited on it is gone too,
- a second instance knows nothing about the first: accounts, routes, rate limits and held messages are separate,
- a receipt that arrives at the wrong instance is dropped, because only the other one knows the message id.

What existed only once:

| State | Where | With two instances as they are |
|---|---|---|
| Accepted and waiting messages, stored receipts and MO, HTTP callbacks | Pebble | lost with the server |
| Id of the next SMSC → our id | memory and Pebble | receipts at the other instance are dropped |
| Which client an MO belongs to (the last one that wrote to the number) | memory | MO goes to any client |
| Accounts, routes, pools, API keys, users, filters, settings, devices | Pebble | changed on one instance only |
| `max_binds`, `max_tps` of a client | memory | each instance allows the full number |
| `max_tps`, `connections` of a pool | memory | the operator gets twice the agreed rate and too many binds |
| Messages waiting for an absent handset | Pebble | an alert at the other instance releases nothing |
| Message ids | a counter that starts from the clock | two instances can give the same id |
| 5G: subscriptions at the UDM, NF instance ids | memory, Pebble | a notification at the other instance is unknown |
| Message log, CDRs, audit log | Pebble | two halves |

## Guarantees

These decide the design. "Sent" means: a `submit_sm` or a 5G request may have left for the next hop.

1. **A message is never sent twice because an instance died, froze or was replaced.** That a message is about to be sent
   is stored before it is sent, in a place that survives the server. What is stored as sent is not sent again by
   anybody, unless its next hop answered that it did not deliver it.
2. **An accepted message is not lost.** The client gets its `submit_sm_resp` when the database has committed the message, with a
   synchronous standby on two servers. Before, a crash could lose the last 10 ms.
3. **Unknown is reported, not guessed.** A message that was sent and has no answer when its instance dies ends with an
   `UNKNOWN` receipt. The application decides whether to send it again. The number is limited: per connection of the
   lost instance at most two windows (`window_size`), one with the next hop and one whose answers are not stored yet.
4. **A receipt can come twice, never not at all.** SMPP cannot ask a client whether it processed a `deliver_sm`. A client
   recognises a second receipt by the message id.

What no design can give: a client that sent a `submit_sm` and got no answer because the server died does not know
whether it was accepted. If it sends it again, that is a new message with a new id, and the handset can get both.
Applications for which that matters need their own protection, such as the counter in a SIM OTA command.

| When an instance dies, a message that is | ends as |
|---|---|
| not answered to the client yet | not accepted, or accepted without the client knowing it |
| accepted and not sent | sent by another instance |
| waiting for a retry or an alert | sent by another instance when it is due |
| sent, no answer yet | `UNKNOWN`, not sent again |
| answered by an SMSC, receipt still to come | normal: the SMSC sends the receipt to another session of the account |
| answered as delivered by a `response_after_delivery` pool, receipt not seen | `DELIVRD` made by go-smsc, as after a restart. Data the SIM added to it is lost |
| a receipt or MO not yet with its client | sent to the client by another instance |

## Options for the store

| | A. Each instance on its own | B. PostgreSQL shared by all | C. Pebble with replication |
|---|---|---|---|
| How | As before, twice. Clients bind to both. A lost instance comes back with its disk | All queues and settings in one database with a synchronous standby on another server | The instances agree on every write among themselves (Raft), each with a full copy |
| Server gone for good | Its waiting messages are lost, or wait until somebody attaches its disk to another server | Another instance continues within seconds | Another instance continues within seconds |
| Never sent twice | Yes, if nobody starts an old copy of the disk | Yes: one row, one owner | Yes, but we have to prove it ourselves |
| Accounts, limits, alerts, receipts at the other instance | Need a second mechanism between the instances | The same database | The same log |
| Operator needs | Nothing new | PostgreSQL with failover, two or three servers, or a managed one | Three instances at least; two cannot decide which one is alive |
| Capacity | Grows | Grows until the database is full | Does not grow: every instance writes everything, unless the data is split into several Raft groups |
| Our work | Small, but does not reach the goal | Medium: the store is rewritten, with known technology | Large: we would write and maintain a distributed database |

A message broker (Kafka, NATS JetStream) is not among them: a queue alone does not hold what an SMSC asks for, such as
"release everything for this number" or "how many binds has this account". It would come on top of a database.

**Recommendation: B, and Pebble goes.** It is the only one that covers the shared settings and the queues with one
mechanism, backup and failover are things operators already know how to run, and the queries of the admin pages become
simple. Keeping Pebble as a second kind of store for small installations would mean that every feature is written and
tested twice, and that the version most people run is the one that cannot survive a server. A single instance uses the
same code with a single PostgreSQL.

The price: go-smsc is no longer one binary with a directory. It needs a PostgreSQL, also for a trial (one more container).

## How it works

```
 clients ──┬── instance 1 ──┬── next hops
           │       │        │
           │   PostgreSQL ── synchronous standby
           │       │        │
           └── instance 2 ──┘
```

Instances do not talk to each other. Everything goes through the database, and `NOTIFY` says "look now", so that
nobody has to poll quickly. A lost notification costs a second, because each instance also looks once a second.
That saves a second protocol with its own keys, addresses and failures.

### Tables

- `instances`: one row per running instance, with a **new id at every start**, the end of its claim, what it shows
  on the dashboard of the others, and how much it has waiting per account (load signal).
- `leases`: what only one instance can have at a time: a name, a slot, its owner and whether it works. The connections of a pool, the sessions
  of a client, a handset app, the groups of numbers and the cleanup are all rows here. A lease ends with the row of its instance.
- `messages`: one row per message that has no result yet. Added when it is accepted, changed when it is sent, removed at
  its end. It has an `owner`, the time it is due, and the id the next SMSC gave.
- `message_log` and `cdrs`: one row at the end of a message, in the transaction that removes it from `messages`, in partitions by time. The first plan
  had a table of events instead. One row with the result is a third of the writes and has everything that the pages and the REST API show.
- `to_clients`: receipts and MO that no session of this instance could take. `to_http`: callbacks that wait.
- `number_clients`: which client sent to a number last, for its MO.
- The settings, with one revision number that goes up with
  every change. Each instance reads it once a second and loads what is new. So a disabled account is out everywhere
  after a second, and existing sessions are closed then.

Writes go in batches of a few milliseconds, one statement per batch and table, as many small messages share one
disk write. The answer to the client waits for its batch.

### One owner for a message

The instance that accepts a message is its owner and sends it. No message takes a detour on the normal path.

- Before sending: `UPDATE messages SET state = sent WHERE id = ANY(...) AND owner = me AND state = waiting RETURNING id`.
  Only what comes back is sent.
- A place in the window is free again when the answer comes, not when it is stored, or small windows would wait for the
  database. So an instance also counts what it marked as sent and has no stored result for, and marks nothing more at two
  windows per connection. That is the limit for `UNKNOWN` after a crash, also when the database was slow or away before it.
- An instance extends its claim every 3 seconds for 15 seconds, by the clock of the database. When the claim has ended,
  another instance removes the row in `instances` and takes over the messages in the same transaction: those that were
  not sent become free, those that were sent get their `UNKNOWN` or `DELIVRD` receipt.
- **An instance that froze cannot send afterwards.** It wakes up with messages in memory, but its `UPDATE` finds another
  owner and returns nothing. This holds by the row lock and does not depend on clocks. What it had stored as sent before it froze, it may still
  write to the connection when it wakes up. That is the first copy: the others have reported the message as unknown and do
  not send it.
- An instance that finds its row gone exits. Its service manager starts it again, with a new id.
- All writes of an instance go over connections that check its row first (a lock that the takeover must wait for). So the condition is in one
  place and not in every statement.
- An instance that cannot reach the database for 15 seconds while others run closes its connections to next hops, because another one
  may have them by then.

Every change of a message has `owner = me` in its condition, and the new owner reads the messages after its takeover is
committed. So the last thing the old owner stored is what the new one sees.

### Messages that wait

What cannot go out now (absent handset, full queue, pool down) has no owner. It belongs to one of **256 groups**, by a
hash of the number without its plus sign. Every instance looks after an equal part of the groups, and takes one step at a time towards that part
when instances come and go; there is no leader. The groups of a dead instance are free with its claim.

Why groups, and not simply "take the next free row": messages for one handset must go out one after the other when it comes
back, and that needs one instance per number. HTTP callbacks do not use the groups: a worker takes a row, and the limit of requests at the same
time to one target is per instance.

**An alert can arrive at any instance.** It sets the messages for the number to due with one `UPDATE`; the instance that
has the group sends them.

### Limits that count for all instances

| Limit | How |
|---|---|
| `connections` of a pool | The total over all instances, as the operator agreed. Each connection is a row that one instance holds. With one connection and two instances only one instance is connected, and the messages of the other go to it through the database. If its server dies, another takes the row when the claim has ended |
| `max_tps` of a pool | Split by the connections an instance holds: 1 of 2 connections is half the rate. The parts never add up to more than the agreement |
| `window_size` | Per connection |
| `max_binds` of a client | Sessions are leases. A bind takes a free one. Those of a dead instance go with its claim |
| `max_tps` of a client | Split by the sessions the client has on each instance |
| Failed binds per address | Per instance. An attacker gets the number of tries times the number of instances |

A fixed split wastes nothing here, because work moves to where there is room: what finds its own part used up waits in the
database without an owner, and any instance with room in that pool takes it.

A client with two sessions and a `max_tps` that uses only one of them gets half of its rate. That has to be in the
documentation for clients.

### Clients

- A client binds to two instances, or to one address of a TCP load balancer in front of them. Both work. SMPP sessions live
  long, so a load balancer only spreads new binds; two addresses in the client are better and cost nothing.
- A session belongs to the instance it is connected to and ends with it. The client binds again elsewhere.
- **A receipt can arrive at any instance**, because an SMSC sends it to any session of the account. The instance finds the
  message by pool and SMSC id, in the database if it is not its own. If the client has a session here, the receipt goes out. Otherwise
  it is stored in `to_clients`, the SMSC gets its answer, and an instance with a session of that client sends it. A receipt that is faster than the stored
  answer to its `submit_sm` waits up to 5 seconds.
- Rows in `to_clients` are taken by one instance at a time, with `owner` as above. A client without any session gets them
  when it binds, wherever that is.
- **MO** goes to the client that last wrote to the number. That is a row in `number_clients` instead of a table in memory, and no longer
  ends with a restart. Writing it is at most a tenth of the work in the database.

### Message ids and long messages

Ids become UUIDv7, written as 26 letters and digits. They need no common counter, they sort by time, and the time in the
id says in which partitions to look. Clients that assumed a number after `GW-` have to change; SMPP allows 64 characters.

go-smsc passes on every part of a long message as its own message and does not put parts together. That stays. Parts sent over sessions
to different instances can leave in another order; handsets sort them by the number in the header, and with
several connections this could happen before. A client that needs the order sends all parts over one session.

### 5G

- Each instance registers its own two NF instances (`SMS_GMSC` and `SMS_IWMSC`) with its own address and the same
  service centre number. The SMSF finds all of them through the NRF and chooses. The NRF stops offering a dead one after its missed
  heartbeats. One common NF instance with several addresses would need a leader for the heartbeat, and a registration that names dead addresses.
- The NF instance ids are kept by the name of the instance (`GW_INSTANCE`), not by its start id, or every restart would leave
  an old registration behind.
- MO: any instance takes it and stores it before it answers.
- MT: the answer comes on the HTTP/2 stream of the request. If the instance dies, the outcome is unknown.
- Alerts: subscriptions become rows (token, number, end). `GW_5G_SBI_URI` for notifications must be a name that leads to
  a living instance. If the UDM keeps calling the dead one, the message waits for `alert_fallback_min`, the same safety net as for a lost alert.
- `GW_5G_WINDOW` is per instance.

### Devices

A handset app is connected to one instance by WebSocket. Its session is a lease that the newest connection takes over, and a message for it goes to that instance the
same way as to the one that holds a pool connection. After a server is lost the app connects again elsewhere.

### When the database is away

Nothing can be accepted or sent, because neither could be stored. Clients stay bound and get `ESME_RSYSERR`, new binds are
refused, 5G peers get a temporary error. Results and receipts of messages already sent are kept in memory, and receipts are not answered, so
that an SMSC keeps them. If the claim ends before the database is back, the instance keeps its results and stores them only for messages
that nobody took over meanwhile.

**The database must fail over without losing a commit.** If the standby is behind, "sent" is forgotten and the message goes out twice.
So: `synchronous_commit = on`, a synchronous standby on another server, and a third place that decides which of the two is alive.
go-smsc does not do the failover itself; Patroni, a managed service and others do. It takes several hosts in its connection string and connects to
the one that accepts writes.

## What an operator sets up

| | |
|---|---|
| PostgreSQL | two servers with synchronous replication and a third vote, or a managed one |
| go-smsc | two or more servers with the same settings, except `GW_INSTANCE` and the listen addresses |
| Secrets | `GW_JWT_SECRET` and `GW_SECRET_KEY_FILE` the same everywhere. The key can no longer be made in the data directory |
| Clients | two addresses, or a TCP load balancer |
| SMSCs | binds from all server addresses allowed. With one permitted bind there is a gap of about 15 seconds when its holder dies, plus the time until the SMSC gives up the old session |
| Capacity | enough that the other instances carry the load of a lost one |

## Performance

### Result of the finished version

2 January 2027, the version of pull request 71. EPYC cores on rented virtual servers, PostgreSQL 18 with a synchronous standby on another server. One client connection per
instance with 2,000 submits in progress, as fast as it goes. The next SMSC answers after 200 ms, window 5,000. At least three runs each, two for two instances and for Pebble on 2 cores. No message was lost or sent twice.

| | Accepted per second | Sent per second | Written per message |
|---|---|---|---|
| 4 cores, Pebble (the version before) | 17,400 to 17,800 | 6,500 to 6,600 | 12 kB |
| The same server with go-smsc and PostgreSQL | 21,500 to 24,400 | 10,800 to 11,600 | 4 kB |
| 2 cores, Pebble | 14,700 to 15,200 | 3,500 to 3,700 | 17 kB |
| 2 cores, PostgreSQL on a server of its own | 19,400 to 20,800 | 7,800 to 8,000 | 4 kB |
| Two such instances, each client bound at one | 38,100 to 39,300 | 18,900 to 19,000 | 4 kB |
| Two such instances, one client bound at both | 39,500 to 42,400 | 20,600 to 21,000 | 4 kB |

At 3,000 per second:

| | Pebble | Prototype | Finished version |
|---|---|---|---|
| Time to the answer of a submit, p50 and p99 | below 1 and 2 ms | | 5 and 24 ms |
| Time to the receipt, p50 (200 ms of it are the next SMSC) | 201 ms | 211 ms | 211 ms |
| CPU of go-smsc and PostgreSQL | 1.7 cores | 2.7 to 2.8 cores | 1.5 cores |

Less CPU than the prototype because a batch waits for more messages when few come. Two instances are more than twice one: a batch of each goes to the
database at the same time.


### First check

A first rough check with `pgbench`: the four transactions of a message (accepted, sent, answered, done) in batches of 100, with two
owners. PostgreSQL 17 had 4 threads of a Ryzen 5 3600 that was also doing other work. One disk sync took about 9 ms. There
was no standby.

| Batches at the same time | Messages per second, all four transactions | Per batch |
|---|---|---|
| 1 | 2,600 | 38 ms |
| 4 | 3,950 | 101 ms |
| 16 | 12,950 | 124 ms |

So the database is not the first limit, as long as several batches are on the way at once. Not in these figures: the way to a standby,
go-smsc itself, a queue of millions of rows, and what vacuum does over hours.

The mark for going on: one instance with PostgreSQL is at
least as fast as go-smsc was on the same server, and two instances on two servers reach 1.7 times one.

### Result of step 1

1 January 2027, a prototype on the branch `postgres-benchmark`. EPYC cores on rented virtual servers, PostgreSQL 18, one client connection with
2,000 submits in progress, as fast as it goes. The next SMSC answers after 200 ms, window 5,000. Each message is accepted, marked as sent, answered and ended in the database, and the
commit waits for a standby on another server. Three runs each, no message lost or sent twice.

| | Accepted per second | Sent per second | Time to receipt, p50 |
|---|---|---|---|
| 4 cores, Pebble | 21,700 to 22,900 | 7,400 to 7,700 | 13 to 14 s |
| The same server with go-smsc and PostgreSQL | 29,600 to 31,200 | 11,000 to 11,300 | 8 to 9 s |
| 2 cores, Pebble | 15,600 to 16,400 | 4,160 to 4,230 | 18 to 19 s |
| 2 cores, PostgreSQL on a server of its own | 23,700 to 25,700 | 9,700 to 10,100 | 7 s |
| Two such instances, the same PostgreSQL | 43,100 to 47,200 | 19,600 to 20,100 | 6 to 8 s |

The times to the receipt are long because messages were accepted faster than they were sent. At 3,000 per second the receipt came after 201 ms with Pebble and 211 ms
with PostgreSQL. There go-smsc and PostgreSQL together used 2.7 to 2.8 cores, and Pebble 1.4, because the batches are small.

So the mark is met: 1.5 times Pebble on the same server, and two instances reach 2.0 times one. PostgreSQL wrote 3.9 kB per message on the primary,
Pebble 13 kB. In a run of 1.5 million messages PostgreSQL sent 10,200 per second and Pebble 4,600.

The prototype had no takeover, claims, recovery after a restart, callbacks or REST statuses in the database, and its history held less.

## Steps

| Pull request | What |
|---|---|
| 65 | `UNKNOWN` instead of a second copy, for every pool and after a crash |
| 66 | PostgreSQL for everything, Pebble removed. Start of an instance and takeover are the same code |
| 67 | Messages that wait for a connected handset app survive a stop and a crash |
| 68 | Waiting messages and pool connections shared, takeover while running |
| 70 | Client sessions and settings for all instances |
| 71 | Handset apps, dashboard and cleanup for all instances. From here on a second instance can start |
| 72 | The client of a number only in the database, written with the message |

Moving an installation ([upgrade-postgresql.md](../upgrade-postgresql.md)): stop accepting, let the queue run empty, export the settings from the old version and import them
into the new one. Waiting messages are not converted.

## Tests

With real processes, real PostgreSQL servers and a next hop that counts copies per message. Every test ends with
the same checks: no message was sent twice, and every accepted message has a final result.

One gateway at 2,000 messages per second for 60 seconds (3,000 per second for 20 seconds for the kill), on PostgreSQL 17:

| Fault | Accepted | Refused while it lasted | `UNKNOWN` | What the client saw |
|---|---|---|---|---|
| Primary database killed, standby promoted after 3 s | 112,300 | 7,700 | 0 | 3.9 s without accepts |
| Each commit 100 ms slower for 20 s | 120,000 | 0 | 0 | answers to submits after 207 ms (p99) |
| Disk of the database full for 10 s | 98,739 | 21,261 | 0 | 10.7 s without accepts |
| Database frozen for 15 s | 120,000 | 0 | 0 | answers up to 15 s late |
| Gateway killed and started again | 59,968 | | 643 | 22 of these were accepted without an answer. 20 receipts came a second time |

Two gateways at 1,500 per second each, on a pool with two connections, with a synchronous standby:

| Fault | Accepted | `UNKNOWN` | The other gateway |
|---|---|---|---|
| One gateway killed | 77,463 | 305 | no change in its times |
| One gateway and the primary database killed together | 71,929 | 310 | answers up to 1 s late, 3.9 s the longest receipt |
| One gateway frozen for 30 s | 77,489 | 308 | no change; the frozen one exits when it wakes up |
| One gateway stopped | 77,506 | 0 | no change |
| Primary database killed | 108,596 | 0 | answers up to 1 s late, 4 s the longest receipt |

A long run: two gateways at 1,500 per second each on one server with 8 Arm cores, together with PostgreSQL 17 and the load, for 3.5 hours. The log was kept for 1 hour, and 5 % of
the messages were not delivered. It ran the version of pull request 71, without 72.

- 37.2 million messages accepted, none refused. None was lost or sent twice, and none ended as `UNKNOWN`.
- The answer to a submit took 4.8 ms (p50) and 9 to 17 ms (p99), the receipt 210 and 219 to 229 ms, of which 200 ms are the next SMSC. The last round was like the first.
- The log is in partitions of 6 hours. The old one, 2.2 GB, was removed while the run went on, and the times of that round did not change.
- `messages` stayed below 100 MB. A gateway took 0.8 cores and PostgreSQL 0.65.
- The memory of a gateway grew with each new number, to 525 MB. Pull request 72 removes the table behind that; the client of 5.3 million numbers takes 510 MB in the database.

In the test suite, with real processes too: kill, freeze, a gateway cut off from the database but not from the next hop, and a stop
(`TestSeveralInstances`). With two instances in one process: the shared rate, one connection for two instances, receipts, MO and alerts at the
other instance, settings, handset apps (`TestInstances_...`).

Not tested: 5G with two instances and a real NRF.

## Not covered

- **Two sites.** The synchronous standby must be near, or every message waits for the distance. A second site far away can be an
  asynchronous copy that somebody switches to by hand, knowing that the last seconds can be lost or sent twice.
- **Failover of PostgreSQL itself.** We document and test one setup, and do not write it.
- **Upgrades with a change of the schema** stop all instances for a moment. Different versions at the same time are not supported.
- **Order of messages** between instances, also for one handset, except for messages that waited for it.
- **More than one database.** The groups are stored on the rows, so that they could be split later.
- **The library use of `gateway/`**: a program that embeds it needs PostgreSQL too.
- A client that sends again because it got no answer (see [Guarantees](#guarantees)).

## Decisions

| | Question | Answer |
|---|---|---|
| D1 | Is PostgreSQL required for everybody, with Pebble gone? | Yes (approved). Two stores would be the kind of double path we do not want |
| D2 | An SMSC that accepts first and did not answer, because of a crash, a lost connection or a timeout: before, the message was sent again and the SMSC could have it twice. Keep that? | No: `UNKNOWN` for all pools (approved). One rule, never twice. The cost: such messages, at most two windows per crash and connection (20 by default), need a decision by the application |
| D3 | Does a refused connection for up to 15 seconds after a crash matter, for a pool with a single permitted bind? | Built with 15 seconds. Shorter claims take over from instances that only paused |
| D4 | Convert waiting messages from Pebble? | Built without: let the queue run empty before the move |
