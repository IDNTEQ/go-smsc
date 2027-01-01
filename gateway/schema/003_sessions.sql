-- The client that last sent to a number: it gets the MO from there.
CREATE TABLE number_clients (
	msisdn  text COLLATE "C" PRIMARY KEY,
	account text NOT NULL
);

-- Tells a row of leases from an earlier one with the same name and slot.
ALTER TABLE leases ADD n bigint GENERATED ALWAYS AS IDENTITY;
