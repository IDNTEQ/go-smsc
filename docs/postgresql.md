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
| go-smsc | After the restart it goes on. Messages in the window of a next hop end as `UNKNOWN`, or `DELIVRD` if their answer was stored |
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

## One gateway at a time

One gateway at a time uses a database. A second one that is started waits 15 seconds and then ends with an error. If the first one is gone by then,
the second takes over its messages. A gateway with the same name (`GW_INSTANCE`) takes over at once: the first one, should it still run, sends nothing more and ends.

## Size and upkeep

- A message takes about 1 KB while it waits, and the same in the log with its CDRs. At 100 messages per second that
  is about 9 GB for each day that is kept: `GW_MESSAGE_TTL_HOURS` (24) for the log, `cdr_retention_days` (90) for the CDRs.
- The log and the CDRs are in partitions. Old ones are dropped, which costs nothing and leaves no holes.
- Leave autovacuum on. go-smsc sets it up for its `messages` table, which changes all the time.
- A connection pooler in transaction mode does not work. go-smsc needs 13 connections.
- Useful settings for more than 1,000 messages per second: `shared_buffers` of a quarter of the memory, `max_wal_size` 8 GB or
  more, `checkpoint_timeout` 15 minutes, `wal_compression` on.

## Backup

Everything is in the database, except the key of `GW_SECRET_KEY_FILE`: keep a copy of it. After a restore from a backup, messages that
were sent since the backup would be sent again. Use `TRUNCATE messages, to_clients, to_http` before the start if that must not happen.
