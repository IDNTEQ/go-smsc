-- The client that last sent to a number: it gets the MO from there.
CREATE TABLE number_clients (
	msisdn  text COLLATE "C" PRIMARY KEY,
	account text NOT NULL
);
