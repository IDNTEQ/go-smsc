# The database

go-smsc keeps everything in one PostgreSQL database: accepted messages, receipts and MO that wait for their client, HTTP
callbacks, the message log, CDRs, the audit log and the settings. PostgreSQL 15 or newer is needed.

```
GW_DATABASE_URL=postgres://smsc:password@db.example.com:5432/smsc?sslmode=verify-full
```

The role must own the database or its schema, because go-smsc makes and changes its tables itself. To keep the password out of the
environment, leave it out of the URL and name a [password file](https://www.postgresql.org/docs/current/libpq-pgpass.html)
in `PGPASSFILE`.

## What is safe when

A `submit_sm` or REST request is answered as accepted only after PostgreSQL has committed the message. Before a message goes to
the next hop, go-smsc commits that it is about to be sent. After a crash it therefore knows which messages may have been sent: these end
as [`UNKNOWN`](delivery-retry.md#unknown-outcomes), and all others are sent.

| What fails | What happens |
|---|---|
| go-smsc | After the restart it goes on, or another instance does ([several gateways](#several-gateways)). Messages in the window of a next hop end as `UNKNOWN`, or `DELIVRD` if their answer was stored |
| PostgreSQL stops or cannot be reached | New messages are refused (`ESME_RSYSERR`, REST 503) and no message is sent. Results that come meanwhile are kept in memory and stored when it is back. The gateway does not stop |
| Its disk is full | The same |
| PostgreSQL crashes | Nothing is lost that was accepted, as long as its disk is there |
| The server with PostgreSQL is lost | A standby takes over. With `synchronous_standby_names` set nothing is lost; without it, the last moments can be |

`smscgw_database_up` is 0 while PostgreSQL takes no writes.

go-smsc does not start when `synchronous_commit` is off: a crash of PostgreSQL would then lose accepted messages, and send messages twice.

## A standby

With several hosts in the URL go-smsc uses the one that takes writes, and finds the new one after a failover:

```
GW_DATABASE_URL=postgres://smsc:password@db1:5432,db2:5432/smsc
```

go-smsc does not promote a standby; that is the job of a tool such as Patroni or of a managed database. Set
`synchronous_standby_names` so that a commit waits for the standby. Otherwise a failover can lose the last commits, and a message whose
"about to be sent" was among them can be sent twice.

## Several gateways

Several go-smsc can use one database, for more throughput and so that one can fail. Start each with the same settings and the same
`GW_SECRET_KEY_FILE`, a `GW_INSTANCE` of its own, and the same `GW_JWT_SECRET` so that a sign-in to the admin UI counts at all of them. Clients can bind to
any of them, for example through a TCP load balancer, and a client can have sessions at several.

| What | How it is shared |
|---|---|
| Waiting messages, receipts, MO and callbacks | Any instance takes them, each one is taken once |
| The connections and `max_tps` of a next-hop pool | Divided, so that the operator sees no more than was agreed. An instance without a connection passes its messages on to one that has it |
| `max_binds` of a client | Counts at all instances together |
| `max_tps` of a client, `GW_RATE_LIMIT_TPS` | Divided by where its sessions are. The limit of an API key is divided by the number of instances |
| Receipts and MO | Go to a session of the client, wherever it is |
| A handset app (`device` pool) | Its newest connection counts, at any instance |
| Settings and admin actions | Changed at one, in use at the others within about a second |
| The dashboard, sessions and pools in the admin UI | For all instances. Prometheus metrics are per instance |

**One fails.** Its claim ends after 15 seconds without the database. Then another instance takes over its messages and its part of the pools:
what was not sent is sent, what was with a next hop ends as `UNKNOWN`, or `DELIVRD` if the answer was stored. A frozen instance that wakes up later sends nothing of it
again and exits. A restart under the same name takes over at once. Until the takeover:

- a pool with one connection, if it was there, sends nothing (with two or more the others go on);
- a client with `max_binds` 1 that was bound there is refused elsewhere.

**One stops** (SIGTERM). It hands over at once, and no result gets lost. So restart them one after the other, for example for an upgrade.

An instance that cannot reach the database for 15 seconds while others run closes its next-hop connections, because another one may have them by then.

What to know:

- Instances do not connect to each other, only to the database. Notes between them go through `LISTEN` and `NOTIFY`; if one gets lost, it costs a second.
- With a database on one server that server is the part that must not fail: use [a standby](#a-standby).
- The SMSC can send a receipt over any connection. An instance that did not send the message finds it in the database. A receipt for a submit that the
  SMSC refused is the exception: it counts only at the instance that got the refusal.
- To find the client of an MO, the database keeps which client sent to a number last: about 100 bytes per number, one row each.
- `GW_5G_GMSC_INSTANCE_ID` and `GW_5G_IWMSC_INSTANCE_ID`, if set, must differ between the instances, and so must the address the 5G core reaches them at.

## Size and upkeep

- A message takes about 1 KB while it waits, and the same in the log with its CDRs. At 100 messages per second that
  is about 9 GB for each day that is kept: `GW_MESSAGE_TTL_HOURS` (24) for the log, `cdr_retention_days` (90) for the CDRs.
- The log and the CDRs are in partitions. Old ones are dropped, which costs nothing and leaves no holes.
- Leave autovacuum on. go-smsc sets it up for its `messages` table, which changes all the time.
- A connection pooler in transaction mode does not work. Each go-smsc needs 14 connections.
- Useful settings for more than 1,000 messages per second: `shared_buffers` of a quarter of the memory, `max_wal_size` 8 GB or
  more, `checkpoint_timeout` 15 minutes, `wal_compression` on.

## Backup

Everything is in the database, except the key of `GW_SECRET_KEY_FILE`: keep a copy of it. After a restore from a backup, messages that
were sent since the backup would be sent again. Use `TRUNCATE messages, to_clients, to_http` before the start if that must not happen.
