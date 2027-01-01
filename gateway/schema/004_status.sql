-- What each instance says about itself, for the dashboard of the others.
ALTER TABLE instances ADD status json;
-- By account, what it has in memory for a first attempt, for the load signal.
ALTER TABLE instances ADD loads json;
