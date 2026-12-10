-- Move each entry's ISO18626 peer into illConfig, then drop the service
-- endpoints and the top-level vendor.
--
-- An entry that already stores an iso18626Url keeps it, because the broker
-- ignored its endpoints. Any other consortium or institution takes the address
-- the broker used: the last ISO18626 endpoint in the order the entry read
-- returned them (type, name, address). Its vendor becomes iso18626Vendor and
-- replaces any stored one, which the broker ignored without a URL.
--
-- A consortium or institution left without a URL keeps its vendor as
-- iso18626Vendor, which identifies a peer the broker hosts, such as a CrossLink
-- library. Without a vendor, any stored iso18626Vendor goes, because the broker
-- ignored it and now reads it.
--
-- Branches inherit their institution's peer, so a branch's own endpoint and
-- vendor are dropped.
WITH peer AS (
	SELECT DISTINCT ON (ep.entry) ep.entry, ep.address
	FROM service_endpoints ep
	WHERE ep.type = 'ISO18626' AND ep.address <> ''
	ORDER BY ep.entry, ep.type DESC, ep.name DESC, ep.address DESC
)
UPDATE entries e
SET configs = jsonb_set(
	e.configs,
	'{illConfig}',
	(COALESCE(e.configs -> 'illConfig', '{}'::jsonb) - 'iso18626Vendor')
		|| jsonb_strip_nulls(jsonb_build_object('iso18626Url', peer.address, 'iso18626Vendor', e.vendor))
)
FROM peer
WHERE peer.entry = e.id
	AND e.type <> 'Branch'
	AND COALESCE(e.configs #>> '{illConfig,iso18626Url}', '') = '';

UPDATE entries e
SET configs = jsonb_set(
	e.configs,
	'{illConfig}',
	(COALESCE(e.configs -> 'illConfig', '{}'::jsonb) - 'iso18626Vendor')
		|| jsonb_strip_nulls(jsonb_build_object('iso18626Vendor', e.vendor))
)
WHERE (e.vendor IS NOT NULL OR e.configs #> '{illConfig,iso18626Vendor}' IS NOT NULL)
	AND e.type <> 'Branch'
	AND COALESCE(e.configs #>> '{illConfig,iso18626Url}', '') = '';

DROP TABLE service_endpoints;

ALTER TABLE entries DROP COLUMN vendor;
