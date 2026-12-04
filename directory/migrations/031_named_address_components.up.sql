-- Address component meaning moves from the Other/seq convention used by the
-- Directory UI to named component types; seq now only orders components.
-- Rewrite the UI's reserved Other positions to their named types.
UPDATE address_components
SET type = CASE seq
    WHEN 0 THEN 'Department'
    WHEN 1 THEN 'Premise'
    WHEN 3 THEN 'PostalCodeOrTown'
    WHEN 7 THEN 'PostBox'
    WHEN 8 THEN 'PostOffice'
END
WHERE type = 'Other' AND seq IN (0, 1, 3, 7, 8);

-- CountryCode is an ISO 3166-1 alpha-2 code. Normalize two-letter values.
UPDATE address_components
SET value = upper(btrim(value))
WHERE type = 'CountryCode'
  AND btrim(value) ~ '^[A-Za-z]{2}$'
  AND value <> upper(btrim(value));

-- The UI stored the free-text country field as CountryCode. Other non-empty
-- values are country names.
UPDATE address_components
SET type = 'Country'
WHERE type = 'CountryCode'
  AND btrim(value) <> ''
  AND btrim(value) !~ '^[A-Za-z]{2}$';
