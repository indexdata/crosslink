-- Restores the structures without endpoints. Peers stay in illConfig, which
-- the broker reads first, but it reads iso18626Vendor only beside a URL. A
-- consortium or institution without a URL gets its iso18626Vendor back as its
-- vendor, and a branch gets its institution's, as it inherits that peer.
ALTER TABLE entries ADD COLUMN vendor varchar(64);

CREATE TABLE service_endpoints (
	id uuid DEFAULT gen_random_uuid() PRIMARY KEY,
	entry uuid NOT NULL REFERENCES entries (id) ON DELETE CASCADE,
	name varchar(255) NOT NULL,
	type varchar(255) NOT NULL,
	address text NOT NULL
);

UPDATE entries e
SET vendor = e.configs #>> '{illConfig,iso18626Vendor}'
WHERE e.type <> 'Branch'
	AND COALESCE(e.configs #>> '{illConfig,iso18626Url}', '') = '';

UPDATE entries b
SET vendor = p.vendor
FROM entries p
WHERE b.parent = p.id AND b.type = 'Branch';
