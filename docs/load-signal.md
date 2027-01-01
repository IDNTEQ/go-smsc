# How full go-smsc is

go-smsc answers a submit as soon as the message is stored. A client can therefore send much faster than the network
takes, and its messages then wait here. Two SMPP 5.0 features tell it how long, so that it can send at the speed of the
network without knowing that speed.

## congestion_state

A client that binds with `interface_version` 5.0 gets `congestion_state` (TLV 0x0428) in every successful
`submit_sm_resp` and in every `enquire_link_resp`.

    expected wait    = messages that were never given to a next hop / messages given to a next hop per second
    congestion_state = 30 × expected wait in seconds, at most 99 (SMPP allows 0 to 100)

SMPP calls 90 "nearly congested". Here it is a wait of 3 seconds. What a second of waiting is worth is our choice, the
standard does not say.

- The value is per client account, over all its sessions. With several gateways it covers all of them; what the others
  have in memory is known from a second ago.
- A message that the next hop refused as one too many (`ESME_RTHROTTLED`), and one that no connected pool can take, still
  counts as never given.
- Messages that were tried and wait for their next attempt or for their handset do not count. Many switched-off phones
  do not make go-smsc look full.
- The rate is an average over 3 seconds, and only over time in which messages waited. At least 10 per second are
  assumed, for a start from nothing. If nothing can be sent at all, 30 waiting messages give 90.
- A paused account always gets 99.
- An account that sends to several networks gets one value for all. If one of them is much slower, give it its own
  account.

A client should stop at 90 and ask with `enquire_link` until the value is lower, for example every 100 ms.

## query_sm

Where is one message? Only the account that sent it gets an answer, others `ESME_RQUERYFAIL`.

| `message_state` | `waiting` (TLV 0x1404) | The message |
|---|---|---|
| 0 SCHEDULED | | was not given to a next hop yet |
| 1 ENROUTE | 1 | was tried and waits here for its next attempt or for its handset |
| 1 ENROUTE | absent | is with the next hop |
| 2 DELIVERED, 3 EXPIRED, 4 DELETED, 5 UNDELIVERABLE, 7 UNKNOWN, 8 REJECTED | | has ended, its receipt is on the way or was delivered |

A client that did not bind with SMPP 5.0 gets ENROUTE instead of SCHEDULED, which older versions do not have.

`final_date` has the time of the end. At most 32 queries of a session are answered at a time, one more gets
`ESME_RTHROTTLED`. Ask about messages whose receipt is late, not about every message: each query reads the database.

## Metrics

| Metric | Meaning |
|---|---|
| `smscgw_account_unsent{account}` | messages accepted and never given to a next hop |
| `smscgw_account_congestion_state{account}` | the value that the client gets |

With several gateways each reports both for all of them: take the maximum, not the sum.
