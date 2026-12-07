-- Address component meaning moves from the Other/seq convention used by the
-- Directory UI to named component types; seq now only orders components.
--
-- Only addresses whose every component sits where the earlier Directory UI
-- writes it are converted by position: Other at seq 0, 1, 3, 7 or 8,
-- Thoroughfare at 2, Locality at 4, AdministrativeArea at 5, PostalCode at 6
-- and CountryCode at 9. Other writers, such as the earlier migration export,
-- used different positions; their addresses are left unchanged and should be
-- re-imported with the current export.
--
-- The check is by position alone, so another writer's address can still match
-- by chance. The earlier export appended its CountryCode after the last line,
-- which rules out almost all of its addresses, but one with no country code
-- and only Other lines at UI positions is converted as if the UI wrote it: a
-- North America premise alone at seq 0, for example, becomes Department.
WITH ui_layout AS (
    SELECT address
    FROM address_components
    GROUP BY address
    HAVING bool_and(
        (type = 'Other' AND seq IN (0, 1, 3, 7, 8))
        OR (type = 'Thoroughfare' AND seq = 2)
        OR (type = 'Locality' AND seq = 4)
        OR (type = 'AdministrativeArea' AND seq = 5)
        OR (type = 'PostalCode' AND seq = 6)
        OR (type = 'CountryCode' AND seq = 9)
    )
)
UPDATE address_components AS component
SET type = CASE
    WHEN component.type = 'CountryCode' THEN 'Country'
    WHEN component.seq = 0 THEN 'Department'
    WHEN component.seq = 1 THEN 'Premise'
    WHEN component.seq = 3 THEN 'PostalCodeOrTown'
    WHEN component.seq = 7 THEN 'PostBox'
    WHEN component.seq = 8 THEN 'PostOffice'
END
FROM ui_layout
WHERE component.address = ui_layout.address
  AND (
      (component.type = 'Other' AND component.seq IN (0, 1, 3, 7, 8))
      -- The UI stored its free-text country field as CountryCode; non-empty
      -- values that are not two-letter codes are country names.
      OR (component.type = 'CountryCode'
          AND btrim(component.value) <> ''
          AND btrim(component.value) !~ '^[A-Za-z]{2}$')
  );

-- CountryCode is an ISO 3166-1 alpha-2 code. Normalize two-letter values
-- whoever wrote them.
UPDATE address_components
SET value = upper(btrim(value))
WHERE type = 'CountryCode'
  AND btrim(value) ~ '^[A-Za-z]{2}$'
  AND value <> upper(btrim(value));
