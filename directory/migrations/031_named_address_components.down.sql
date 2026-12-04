-- Restore the Other/seq convention for the types it can represent. Country
-- names return to CountryCode, where the earlier UI kept them.
--
-- This is best effort. Named components move to the UI's reserved seq
-- positions, which may now be shared with other components of the same
-- address, and repeated named types collapse onto one position. The earlier
-- UI reads Other by seq alone and may show or overwrite the wrong line.
-- Country codes normalized by the up migration stay normalized.
UPDATE address_components
SET type = 'Other',
    seq = CASE type
        WHEN 'Department' THEN 0
        WHEN 'Premise' THEN 1
        WHEN 'PostalCodeOrTown' THEN 3
        WHEN 'PostBox' THEN 7
        WHEN 'PostOffice' THEN 8
    END
WHERE type IN ('Department', 'Premise', 'PostalCodeOrTown', 'PostBox', 'PostOffice');

UPDATE address_components
SET type = 'CountryCode'
WHERE type = 'Country';
