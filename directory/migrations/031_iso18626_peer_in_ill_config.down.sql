-- Restores the structures empty. Peers stay in illConfig, which the broker
-- reads first.
ALTER TABLE entries ADD COLUMN vendor varchar(64);

CREATE TABLE service_endpoints (
	id uuid DEFAULT gen_random_uuid() PRIMARY KEY,
	entry uuid NOT NULL REFERENCES entries (id) ON DELETE CASCADE,
	name varchar(255) NOT NULL,
	type varchar(255) NOT NULL,
	address text NOT NULL
);
