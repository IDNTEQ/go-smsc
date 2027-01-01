# Upgrade to PostgreSQL

Up to version 0.5, and in development versions of 0.6 before January 2027, go-smsc kept its messages and settings in a
directory (`GW_DATA_DIR`). Now they are in a PostgreSQL database (`GW_DATABASE_URL`), and only there.

**Nothing is converted.** The new version does not read the directory. It does not start while `GW_DATA_DIR` is set, so that
messages that still wait there cannot be forgotten.

| | After the upgrade |
|---|---|
| Messages that wait, receipts and MO for clients that are away, HTTP callbacks | have to be gone before (step 2) |
| Pools, routes, client accounts, filters, settings | export and import |
| Admin users, API keys, devices | create them again |
| Message log, CDRs, audit log | stay in the old directory. Download the CDRs as CSV before |

## Steps

1. **With the old version still running**, save:
   - the configuration: `GET /admin/api/config/export`, or Export on the Configuration page;
   - the CDRs you still need: Download on the CDRs page;
   - the secret key that the pool passwords are sealed with: the file of `GW_SECRET_KEY_FILE`, or `secret.key` in the data directory.
2. **Drain it.** Stop your applications from sending, and leave their sessions bound so that they get their receipts. Wait until
   the Queues page is empty and `smscgw_callbacks_waiting` is 0. Messages that wait for a handset can take as long as the
   retry schedule of their pool; Purge ends them, and the client gets a failure receipt for each. An SMSC can send a receipt
   hours after it accepted the message. One that comes after the upgrade is dropped, because the new version does not know its message.
3. **Stop it.**
4. **Make a database** with PostgreSQL 15 or newer:

   ```sql
   CREATE ROLE smsc LOGIN PASSWORD '...';
   CREATE DATABASE smsc OWNER smsc ENCODING 'UTF8' TEMPLATE template0;
   ```

   The gateway makes its tables at the first start. See [the database](postgresql.md) for its settings.
5. **Change the configuration:** set `GW_DATABASE_URL`, set `GW_SECRET_KEY_FILE` to the key of step 1, and remove `GW_DATA_DIR`.
   With [deploy/smsc-gateway.service](../deploy/smsc-gateway.service) or [deploy/compose.yaml](../deploy/compose.yaml), take the new file.
6. **Start the new version.** The log has the password of the new `admin` user.
7. **Import** the file of step 1 on the Configuration page. Then create the users, API keys and devices.
8. Let your applications send again. Keep the old directory until you are sure that you do not need it.

To go back, start the old version with its old directory. What the new version did since then is not in it.

## What else changed

- Message ids are 26 letters and digits instead of `GW-...`. They still sort by time. An application that stores them needs no
  change unless it checks the format.
- `GET /api/v1/sms/{id}`: `status` is `failed` when the receipt says that the message was not delivered. It was `delivered`, with the
  result only in `dlr_status`.
- A message is acknowledged once PostgreSQL has committed it. Before, a crash could lose the last 10 ms.
