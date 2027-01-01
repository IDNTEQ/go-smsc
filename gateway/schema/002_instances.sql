-- Several instances: who has what.

-- What only one instance has at a time: a part of the numbers that wait for
-- their next attempt, a connection of a pool, a place under max_binds of a
-- client, the session of a device. It is free again when the instance is gone.
CREATE TABLE leases (
	name  text COLLATE "C" NOT NULL,
	slot  int NOT NULL,
	owner int NOT NULL REFERENCES instances ON DELETE CASCADE,
	up    boolean NOT NULL DEFAULT false, -- it works: a connection is bound, a session can receive
	PRIMARY KEY (name, slot)
);
CREATE INDEX leases_owner ON leases (owner);

-- Goes up with every change of the settings.
CREATE TABLE settings_revision (n bigint NOT NULL);
INSERT INTO settings_revision VALUES (0);

-- The instance that sends a receipt, an MO or a callback now; NULL: it waits.
ALTER TABLE to_clients ADD owner int;
DROP INDEX to_clients_account;
CREATE INDEX to_clients_account ON to_clients (account, key) WHERE owner IS NULL;
CREATE INDEX to_clients_mo ON to_clients (account) WHERE mo AND owner IS NULL;
ALTER TABLE to_http ADD owner int;
DROP INDEX to_http_target;
CREATE INDEX to_http_target ON to_http (target, due) WHERE owner IS NULL;
