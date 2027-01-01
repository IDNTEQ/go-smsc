-- The store of the SMSC gateway. One file per version of the schema; a file
-- that was released is never changed.

-- The running gateways. The id is new at every start. A gateway whose claim
-- ended has lost its messages to the others.
CREATE TABLE instances (
	id      int GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	name    text NOT NULL,
	started timestamptz NOT NULL DEFAULT now(),
	expires timestamptz NOT NULL
);

-- Accounts, routes, pools, users, keys, filters, devices: JSON by name.
CREATE TABLE settings (
	key   text COLLATE "C" PRIMARY KEY,
	value json NOT NULL
);

-- Messages without a final result. The time a message was accepted is in its
-- id (UUIDv7).
CREATE TABLE messages (
	id          uuid PRIMARY KEY,
	owner       int,                            -- the instance that sends it; NULL: it waits
	state       smallint NOT NULL,              -- 0 to be sent, 1 may have been sent, 2 the next hop accepted it
	waits       boolean NOT NULL DEFAULT false, -- for its next attempt (lane '') or for room at the next hop lane
	held        boolean NOT NULL DEFAULT false, -- for its handset: an alert makes it due
	receipt_due boolean NOT NULL DEFAULT false, -- the pool sends the receipt once, right behind its answer
	queue       smallint NOT NULL DEFAULT 0,    -- what it waits for: 0 room, 1 a retry, 2 the handset
	due         timestamptz,
	answered_at timestamptz,
	account     text NOT NULL,
	msisdn      text NOT NULL,
	source      text NOT NULL,
	lane        text NOT NULL DEFAULT '',
	route       text NOT NULL DEFAULT '',
	pool        text NOT NULL DEFAULT '',
	smsc_id     text NOT NULL DEFAULT '',
	reason      text NOT NULL DEFAULT '',       -- why the last attempt failed
	callback_url text NOT NULL DEFAULT '',
	reference   text NOT NULL DEFAULT '',
	key_id      text NOT NULL DEFAULT '',       -- the REST API key that sent it
	body        bytea NOT NULL,                 -- submit_sm, empty once it is not needed
	progress    json,                           -- attempts, deadline and so on of one that waits
	final       json                            -- its result, while the receipt is not with the client yet
) WITH (fillfactor = 70, autovacuum_vacuum_scale_factor = 0.02, autovacuum_analyze_scale_factor = 0.05, autovacuum_vacuum_cost_delay = 0);
CREATE INDEX messages_smsc ON messages (smsc_id) WHERE smsc_id <> '';
CREATE INDEX messages_waits ON messages (lane, due) WHERE waits;
CREATE INDEX messages_held ON messages (msisdn) WHERE held;

-- Messages with a result, one row each, and refused ones. Partitions by the
-- time of the result; old ones are dropped.
CREATE TABLE message_log (
	id              uuid NOT NULL,
	ended_at        timestamptz NOT NULL,
	account         text NOT NULL,
	msisdn          text NOT NULL,
	source          text NOT NULL,
	route           text NOT NULL,
	pool            text NOT NULL,
	smsc_id         text NOT NULL,
	status          text NOT NULL, -- delivered, failed, rejected
	dlr_status      text NOT NULL,
	reason          text NOT NULL,
	callback        text NOT NULL,
	callback_reason text NOT NULL,
	reference       text NOT NULL,
	key_id          text NOT NULL
) PARTITION BY RANGE (ended_at);
CREATE INDEX message_log_id ON message_log (id);

CREATE TABLE cdrs (
	at       timestamptz NOT NULL,
	msg_id   uuid NOT NULL,
	event    text NOT NULL, -- submit, delivery
	smsc_id  text NOT NULL,
	account  text NOT NULL,
	source   text NOT NULL,
	msisdn   text NOT NULL,
	route    text NOT NULL,
	pool     text NOT NULL,
	outcome  text NOT NULL,
	status   text NOT NULL,
	reason   text NOT NULL,
	cost     float8 NOT NULL
) PARTITION BY RANGE (at);
CREATE INDEX cdrs_at ON cdrs (at, msg_id, event);

-- Receipts and MO that wait for their client.
CREATE TABLE to_clients (
	key     text COLLATE "C" PRIMARY KEY, -- sorts by time
	account text NOT NULL,
	mo      boolean NOT NULL,
	at      timestamptz NOT NULL,
	msisdn  text NOT NULL,
	source  text NOT NULL,
	dest    text NOT NULL,
	esm     smallint NOT NULL,
	body    bytea NOT NULL
);
CREATE INDEX to_clients_account ON to_clients (account, key);

-- HTTP callbacks that wait. target is the scheme, host and port of the URL.
CREATE TABLE to_http (
	id       uuid PRIMARY KEY,
	target   text NOT NULL,
	due      timestamptz NOT NULL,
	queued   timestamptz NOT NULL,
	attempts int NOT NULL,
	url      text NOT NULL,
	msg_id   uuid,           -- of a receipt; an MO has none
	payload  bytea NOT NULL
);
CREATE INDEX to_http_target ON to_http (target, due);

CREATE TABLE audit (
	id     text COLLATE "C" PRIMARY KEY, -- sorts by time
	at     timestamptz NOT NULL,
	entry  json NOT NULL
);
