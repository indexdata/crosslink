-- Export a mod-rs tenant's directory as CrossLink directory-import NDJSON.
--
-- Run this against one mod-rs tenant schema. The database role/search_path must
-- resolve the tables below to that tenant's schema.
--
-- Example:
--   psql "$DATABASE_URL" \
--     --set=ON_ERROR_STOP=1 \
--     --set=owner=ISIL:OWNER \
--     --set=include_consortium=true \
--     --set=include_tiers_network=true \
--     --set=tenant=TENANT_ID \
--     --file=other-scripts/export-crosslink-directory.sql \
--     --quiet --tuples-only --no-align \
--     > crosslink-directory.ndjson
--
-- The output order is significant: parent entries precede their children,
-- followed by default tiers and then the default network when
-- include_tiers_network is true.
--
-- Mapping notes:
--   * The mod-rs directory_entry.de_id is preserved as the CrossLink import
--     key. Symbols are exported as entry metadata only. Deleted entry
--     tombstones and residual DELETED-* symbols created by mod-rs
--     anonymization are omitted.
--   * service/service_account rows become entry endpoints.
--   * address/address_line rows become entry addresses. Each legacy line type
--     becomes the component type of the same name, and seq is kept as the
--     component order. addr_country_code is appended as a CountryCode
--     component when it is an ISO 3166-1 alpha-2 code (GB-* subdivisions
--     become GB; plugin names such as generic are omitted) and no
--     valid country-code line is already present. A country-code line whose
--     value is neither blank nor a two-letter code becomes a Country component.
--   * The consortium, the owner identified by the psql `owner` variable, and
--     the owner's direct children are exported. Tenant-local NCIP, Z39.50
--     target, ILL, and holdings settings are attached to the selected owner.
--     The owner's direct children with an LMS location code get an lmsConfig
--     that carries only that code as requesterPickupLocation, plus the NCIP
--     address and from agency the import contract requires. CrossLink reads a
--     selected pickup location's code from that entry's own lmsConfig.
--     The legacy HTTP Z39.50 proxy is deployment-level CrossLink configuration
--     and is omitted.
--   * The last_resort_lenders setting, a comma-separated AUTHORITY:SYMBOL list,
--     becomes the owner's lendersOfLastResort as the matching entry IDs, in
--     setting order without duplicates. Other entries get an empty list. A
--     value that does not resolve to exactly one entry stops export before
--     NDJSON is emitted. join-crosslink-exports.sh orders entries so that each
--     lender is imported before the entries that list it.
--   * The owner's tenant is the FOLIO tenant ID: the psql `tenant` variable
--     when set, otherwise the current schema name without its _mod_rs suffix.
--     The owner's direct branches get the same tenant so that CrossLink treats
--     them as owned entries. Other entries have a null tenant.
--   * Each entry's policy.ill.InstitutionalLoanToBorrowRatio custom text
--     property becomes lendToBorrowRatio unchanged. Missing properties become
--     null; invalid or multiple values stop export before NDJSON is emitted.
--   * The directory pickup tag marks an entry as a pickup location,
--     independently of its LMS location code or NCIP/ISO endpoints.
--   * Reference-data cancellationReasons, cannotSupplyReasons, and loanConditions
--     become owner-only ILL cancellationReasons, unfilledReasons, and loanConditions.
--     Values become codes; labels become descriptions. Unfilled reasons and loan
--     conditions fall back to values for absent labels. Empty lists are omitted.
--   * default_copyright_type selects one copyrightType refdata value for the
--     owner's defaultCopyrightType object. Missing settings are omitted;
--     unresolved or ambiguous settings stop export before NDJSON is emitted.
--     The code is the value's ISO18626 CopyrightCompliance code (us-ccg
--     becomes US-CCG), matched case-insensitively; other values are unchanged.
--   * default_service_level and minimum_cost seed loan and copy default tiers.
--     Missing settings become standard and 0. The automatic-fee
--     request_service_type setting does not describe routing capabilities.
--   * Every non-consortium entry belongs to each generated tier and to one
--     reciprocal network named Default.
--   * Set include_consortium=false to omit the consortium entry. In that mode,
--     pass consortium=<UUID> to reuse the consortium UUID from the first
--     shard. Parent references and generated tier/network keys continue to use
--     that canonical UUID. Set include_tiers_network independently when
--     exporting generated tiers and the network for later consolidation.
--   * Fields with no mod-rs equivalent are emitted as explicit nulls or empty
--     arrays because the CrossLink import contract requires every field.
--   * mode=mpals exports the institutions that have no tenant of their own
--     instead of an owner: every Institution with an ISIL symbol, none of whose
--     symbols appear in tenant_symbols (the whitespace-separated owner symbols
--     of all tenants), plus their direct branches. owner is not used. Each gets
--     a tenant made from its first ISIL symbol without the country prefix,
--     lowercased (ISIL:US-MNALETI becomes mnaleti), vendor ReShare, and an
--     illConfig carrying its ISO18626 endpoint. Tenant-local LMS, catalog,
--     holdings, ILL policy, and ILL list settings are not attached. Run it with
--     include_consortium=false and include_tiers_network=false and let
--     join-crosslink-exports.sh place the entries under the consortium.
--
-- The output can contain tenant credentials such as NCIP authentication data.
-- Store and transfer it as sensitive migration material.

\set ON_ERROR_STOP on

\if :{?include_consortium}
\else
\set include_consortium 'true'
\endif

\if :{?include_tiers_network}
\else
\set include_tiers_network 'true'
\endif

\if :{?consortium}
\else
\set consortium ''
\endif

\if :{?owner}
\else
\set owner ''
\endif

\if :{?mode}
\else
\set mode 'tenant'
\endif

\if :{?tenant_symbols}
\else
\set tenant_symbols ''
\endif

SELECT
    :'mode' IN ('tenant', 'mpals') AS crosslink_mode_valid,
    :'mode' <> 'mpals' OR btrim(:'tenant_symbols') <> '' AS crosslink_tenant_symbols_valid
\gset

\if :crosslink_mode_valid
\else
\warn Invalid mode value. Use tenant or mpals.
SELECT 1 / 0;
\endif

\if :crosslink_tenant_symbols_valid
\else
\warn mode=mpals requires tenant_symbols, the whitespace-separated owner symbols of all tenants.
SELECT 1 / 0;
\endif

\if :{?tenant}
\else
\set tenant ''
\endif

SELECT
    lower(btrim(:'include_consortium')) IN ('true', 'false')
        AS crosslink_include_consortium_valid,
    lower(btrim(:'include_tiers_network')) IN ('true', 'false')
        AS crosslink_include_tiers_network_valid
\gset

\if :crosslink_include_consortium_valid
\else
\warn Invalid include_consortium value. Use true or false.
SELECT 1 / 0;
\endif

\if :crosslink_include_tiers_network_valid
\else
\warn Invalid include_tiers_network value. Use true or false.
SELECT 1 / 0;
\endif

SELECT coalesce(
    nullif(btrim(:'tenant'), ''),
    substring(current_schema() FROM '^(.+)_mod_rs$'),
    ''
) AS tenant
\gset

SELECT :'tenant' ~ '^[a-z][a-z0-9_]*$' AS crosslink_tenant_valid
\gset

\if :crosslink_tenant_valid
\else
\warn Invalid or missing tenant. Run against a <tenant>_mod_rs schema or pass --set=tenant=TENANT_ID.
SELECT 1 / 0;
\endif

BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ;

CREATE TEMP TABLE crosslink_export_options ON COMMIT DROP AS
SELECT
    :'include_consortium'::boolean AS include_consortium,
    :'include_tiers_network'::boolean AS include_tiers_network,
    :'tenant'::text AS tenant,
    :'mode'::text AS mode;

SELECT coalesce(
    nullif(btrim(:'consortium'), '')::uuid,
    '00000000-0000-0000-0000-000000000000'::uuid
) IS NOT NULL
    AS crosslink_consortium_valid
\gset

\if :crosslink_consortium_valid
\else
\warn Invalid consortium value. Use a UUID from the first directory export.
SELECT 1 / 0;
\endif

CREATE TEMP TABLE crosslink_entry_base ON COMMIT DROP AS
SELECT
    directory_entry.de_id AS entry_id,
    directory_entry.de_parent AS parent_id,
    directory_entry.de_name AS name,
    CASE lower(btrim(entry_type.rdv_value))
        WHEN 'consortium' THEN 'Consortium'
        WHEN 'institution' THEN 'Institution'
        WHEN 'branch' THEN 'Branch'
        ELSE NULL
    END AS entry_type,
    directory_entry.de_desc AS description,
    directory_entry.de_contact_name AS contact_name,
    directory_entry.de_email_address AS email,
    directory_entry.de_phone_number AS phone_number,
    directory_entry.de_lms_location_code AS lms_location_code,
    directory_entry.custom_properties_id,
    folio_location.item_location
FROM directory_entry
LEFT JOIN refdata_value AS entry_type
  ON entry_type.rdv_id = directory_entry.de_type_rv_fk
LEFT JOIN LATERAL (
    SELECT nullif(btrim(custom_property_text.value), '') AS item_location
    FROM custom_property
    JOIN custom_property_definition
      ON custom_property_definition.pd_id = custom_property.definition_id
    JOIN custom_property_text ON custom_property_text.id = custom_property.id
    WHERE custom_property.parent_id = directory_entry.custom_properties_id
      AND custom_property_definition.pd_name = 'folio_location_filter'
    ORDER BY custom_property.id
    LIMIT 1
) AS folio_location ON true
WHERE NOT EXISTS (
    SELECT 1
    FROM directory_entry_tag
    JOIN tag ON tag.id = directory_entry_tag.tag_id
    WHERE directory_entry_tag.directory_entry_tags_id = directory_entry.de_id
      AND lower(btrim(tag.norm_value)) = 'deleted'
);

CREATE TEMP TABLE crosslink_consortium ON COMMIT DROP AS
SELECT coalesce(nullif(btrim(:'consortium'), ''), entry.entry_id) AS entry_id
FROM crosslink_entry_base AS entry
WHERE entry.entry_type = 'Consortium';

CREATE TEMP TABLE crosslink_symbols ON COMMIT DROP AS
WITH existing_symbols AS (
    SELECT
        symbol.sym_owner_fk AS entry_id,
        upper(btrim(naming_authority.na_symbol)) AS authority,
        upper(btrim(symbol.sym_symbol)) AS symbol,
        row_number() OVER (
            PARTITION BY symbol.sym_owner_fk
            ORDER BY symbol.sym_priority NULLS LAST,
                     upper(btrim(naming_authority.na_symbol)),
                     upper(btrim(symbol.sym_symbol)),
                     symbol.sym_id
        ) AS key_order
    FROM symbol
    JOIN naming_authority
      ON naming_authority.na_id = symbol.sym_authority_fk
    JOIN crosslink_entry_base
      ON crosslink_entry_base.entry_id = symbol.sym_owner_fk
    WHERE nullif(btrim(naming_authority.na_symbol), '') IS NOT NULL
      AND nullif(btrim(symbol.sym_symbol), '') IS NOT NULL
      AND upper(btrim(symbol.sym_symbol)) NOT LIKE 'DELETED-%'
)
SELECT
    entry_id,
    authority,
    symbol,
    key_order
FROM existing_symbols
;

CREATE TEMP TABLE crosslink_tier_settings ON COMMIT DROP AS
WITH settings AS (
    SELECT
        max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
            FILTER (WHERE st_key = 'default_service_level') AS service_level,
        max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
            FILTER (WHERE st_key = 'minimum_cost') AS minimum_cost
    FROM app_setting
)
SELECT
    coalesce(lower(service_level), 'standard') AS service_level,
    coalesce(minimum_cost, '0') AS minimum_cost
FROM settings;

CREATE TEMP TABLE crosslink_tenant_settings ON COMMIT DROP AS
SELECT
    settings.*,
    -- mod-rs appends the HRID number directly to the prefix, so prefixes often
    -- end in a separator such as "ALV-". CrossLink adds its own "-" separator,
    -- so trailing ASCII punctuation and whitespace are dropped: "ALV-" becomes
    -- "ALV" and "US-ABC-" becomes "US-ABC". CrossLink prefixes cannot contain
    -- "/", because request IDs are URL path segments, so every "/" is removed
    -- first: "US/ABC-" becomes "USABC". Other inner characters are kept and
    -- validated. The C collation keeps the character classes ASCII-only
    -- whatever the database locale, so non-ASCII characters such as "—" stay
    -- and fail validation.
    regexp_replace(replace(settings.request_id_prefix_source COLLATE "C", '/', ''),
        '[[:punct:][:space:]]+$', '') AS request_id_prefix
FROM (
SELECT
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'default_request_symbol') AS default_request_symbol,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'host_lms_integration') AS host_lms_integration,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'ncip_server_address') AS ncip_server_address,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'ncip_from_agency') AS ncip_from_agency,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'ncip_from_agency_authentication') AS ncip_from_agency_authentication,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'ncip_to_agency') AS ncip_to_agency,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'borrower_check') AS borrower_check,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'accept_item') AS accept_item,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'check_in_item') AS check_in_item,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'check_out_item') AS check_out_item,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'use_request_item') AS use_request_item,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'ncip_request_item_pickup_location') AS supplier_pickup_location,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'ncip_use_title_request_type') AS ncip_use_title_request_type,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'default_institutional_patron_id') AS default_institutional_patron_id,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'z3950_server_address') AS z3950_server_address,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'max_requests') AS max_requests_per_patron,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'check_duplicate_time') AS duplicate_check_window_hours,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'default_copyright_type') AS default_copyright_type,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'request_id_prefix') AS request_id_prefix_source,
    max(coalesce(nullif(btrim(st_value), ''), nullif(btrim(st_default_value), '')))
        FILTER (WHERE st_key = 'last_resort_lenders') AS last_resort_lenders
FROM app_setting
) AS settings;

-- ISO18626 CopyrightCompliance codes. mod-rs copyrightType values are these
-- codes lowercased, so they are matched case-insensitively.
CREATE TEMP TABLE crosslink_copyright_compliance ON COMMIT DROP AS
SELECT code
FROM (VALUES
    ('AU-CopyRCatS183ComW'), ('AU-CopyRCatS183State'), ('AU-CopyrightActS49'),
    ('AU-CopyrightActS50-1'), ('AU-CopyrightActS50-7A'), ('AU-CopyrightActS50-7B'),
    ('AU-CopyrightCleared'), ('AU-GenBus'), ('NZ-CopyrightActS54'),
    ('NZ-CopyrightActS55'), ('Other'), ('UK-CopyRFeePaid'), ('UK-FairDealing'),
    ('US-CCG'), ('US-CCL')
) AS codes(code);

-- Resolve the selected default through the tenant-local copyright vocabulary.
CREATE TEMP TABLE crosslink_default_copyright_type ON COMMIT DROP AS
SELECT settings.default_copyright_type AS code,
    count(value.rdv_id) AS matches,
    CASE WHEN settings.default_copyright_type IS NULL THEN '{}'::jsonb
    ELSE jsonb_build_object('defaultCopyrightType',
        (jsonb_agg(jsonb_build_object(
            'code', coalesce(iso.code, value.rdv_value),
            'defaultDesc', CASE
                WHEN value.rdv_label IS NULL OR value.rdv_label ~ '^[[:space:]]*$'
                THEN value.rdv_value
                ELSE value.rdv_label
            END
        )) FILTER (WHERE value.rdv_id IS NOT NULL))->0)
    END AS item
FROM crosslink_tenant_settings AS settings
LEFT JOIN refdata_category AS category ON category.rdc_description = 'copyrightType'
LEFT JOIN refdata_value AS value ON value.rdv_owner = category.rdc_id
    AND value.rdv_value = settings.default_copyright_type
LEFT JOIN crosslink_copyright_compliance AS iso
    ON lower(iso.code) = lower(value.rdv_value)
GROUP BY settings.default_copyright_type;

DO $$
DECLARE
    problem text;
BEGIN
    SELECT code INTO problem FROM crosslink_default_copyright_type
    WHERE code IS NOT NULL AND matches <> 1;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'default_copyright_type must resolve to exactly one copyrightType refdata value: %', problem;
    END IF;
END $$;

-- Directory accepts request ID prefixes of up to 16 ASCII letters, digits, ":"
-- and "-".
DO $$
DECLARE
    problem text;
BEGIN
    SELECT request_id_prefix_source INTO problem FROM crosslink_tenant_settings
    WHERE request_id_prefix !~ '^[A-Za-z0-9:-]{1,16}$';
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'request_id_prefix must be at most 16 ASCII letters, digits, ":" or "-" after removing "/", trailing punctuation and spaces: %', problem;
    END IF;
END $$;

-- Collect tenant-local reason and condition vocabularies once for all entries.
CREATE TEMP TABLE crosslink_ill_lists ON COMMIT DROP AS
SELECT coalesce(jsonb_object_agg(field, items), '{}'::jsonb) AS item
FROM (
    SELECT
        CASE category.rdc_description
            WHEN 'cannotSupplyReasons' THEN 'unfilledReasons'
            ELSE category.rdc_description
        END AS field,
        jsonb_agg(jsonb_build_object(
            'code', value.rdv_value,
            'defaultDesc', CASE
                WHEN category.rdc_description <> 'cancellationReasons'
                 AND (value.rdv_label IS NULL OR value.rdv_label ~ '^[[:space:]]*$')
                THEN value.rdv_value
                ELSE value.rdv_label
            END
        ) ORDER BY value.rdv_label, value.rdv_value, value.rdv_id) AS items
    FROM refdata_category AS category
    JOIN refdata_value AS value ON value.rdv_owner = category.rdc_id
    WHERE category.rdc_description IN ('cancellationReasons', 'cannotSupplyReasons', 'loanConditions')
    GROUP BY category.rdc_description
) AS lists;

CREATE TEMP TABLE crosslink_local_entry ON COMMIT DROP AS
SELECT DISTINCT symbol.entry_id
FROM crosslink_symbols AS symbol
CROSS JOIN crosslink_tenant_settings AS settings
WHERE :'mode' = 'tenant'
  AND symbol.authority || ':' || symbol.symbol = :'owner';

-- Resolve the comma-separated AUTHORITY:SYMBOL list in last_resort_lenders, as
-- mod-rs parses it, to directory entry IDs. Only the owner receives the list.
CREATE TEMP TABLE crosslink_last_resort_lender_symbols ON COMMIT DROP AS
SELECT
    part.ordinality,
    btrim(part.value) AS value,
    count(DISTINCT symbol.entry_id) AS matches,
    min(symbol.entry_id::text)::uuid AS entry_id
FROM crosslink_tenant_settings AS settings
CROSS JOIN LATERAL regexp_split_to_table(settings.last_resort_lenders, ',')
    WITH ORDINALITY AS part(value, ordinality)
LEFT JOIN crosslink_symbols AS symbol
  ON symbol.authority = upper(btrim(split_part(btrim(part.value), ':', 1)))
 AND symbol.symbol = upper(btrim(substr(btrim(part.value),
         strpos(btrim(part.value), ':') + 1)))
 AND strpos(btrim(part.value), ':') > 1
WHERE :'mode' = 'tenant'
  AND btrim(part.value) <> ''
GROUP BY part.ordinality, part.value;

DO $$
DECLARE
    problem text;
BEGIN
    SELECT value INTO problem FROM crosslink_last_resort_lender_symbols
    WHERE matches <> 1
    ORDER BY ordinality
    LIMIT 1;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'last_resort_lenders must list AUTHORITY:SYMBOL values that each resolve to exactly one directory entry: %', problem;
    END IF;
END $$;

CREATE TEMP TABLE crosslink_last_resort_lenders ON COMMIT DROP AS
SELECT coalesce(jsonb_agg(entry_id ORDER BY ordinality), '[]'::jsonb) AS item
FROM (
    SELECT DISTINCT ON (entry_id) entry_id, ordinality
    FROM crosslink_last_resort_lender_symbols
    ORDER BY entry_id, ordinality
) AS lenders;

CREATE TEMP TABLE crosslink_mpals_entry ON COMMIT DROP AS
SELECT DISTINCT ON (entry.entry_id)
    entry.entry_id,
    lower(regexp_replace(symbol.symbol, '^[A-Z]{2}-', '')) AS tenant
FROM crosslink_entry_base AS entry
JOIN crosslink_symbols AS symbol
  ON symbol.entry_id = entry.entry_id
 AND symbol.authority = 'ISIL'
WHERE :'mode' = 'mpals'
  AND entry.entry_type = 'Institution'
  AND NOT EXISTS (
      SELECT 1
      FROM crosslink_symbols AS tenant_symbol
      WHERE tenant_symbol.entry_id = entry.entry_id
        AND tenant_symbol.authority || ':' || tenant_symbol.symbol IN (
            SELECT regexp_split_to_table(upper(btrim(:'tenant_symbols')), '\s+')
        )
  )
ORDER BY entry.entry_id, symbol.key_order;

CREATE TEMP TABLE crosslink_export_entry_ids ON COMMIT DROP AS
WITH selected_entries AS (
    SELECT entry.entry_id
    FROM crosslink_entry_base AS entry
    WHERE entry.entry_type = 'Consortium'

    UNION

    SELECT local_entry.entry_id
    FROM crosslink_local_entry AS local_entry

    UNION

    SELECT child.entry_id
    FROM crosslink_entry_base AS child
    JOIN crosslink_local_entry AS local_entry
      ON local_entry.entry_id = child.parent_id

    UNION

    SELECT mpals_entry.entry_id
    FROM crosslink_mpals_entry AS mpals_entry

    UNION

    SELECT child.entry_id
    FROM crosslink_entry_base AS child
    JOIN crosslink_mpals_entry AS mpals_entry
      ON mpals_entry.entry_id = child.parent_id
)
SELECT entry_id
FROM selected_entries;

DELETE FROM crosslink_symbols AS symbol
WHERE NOT EXISTS (
    SELECT 1
    FROM crosslink_export_entry_ids AS exported
    WHERE exported.entry_id = symbol.entry_id
);

DELETE FROM crosslink_entry_base AS entry
WHERE NOT EXISTS (
    SELECT 1
    FROM crosslink_export_entry_ids AS exported
    WHERE exported.entry_id = entry.entry_id
);

CREATE TEMP TABLE crosslink_entry_ratios ON COMMIT DROP AS
SELECT
    entry.entry_id,
    entry.name,
    count(property.id) AS property_count,
    max(text_property.value) AS lend_to_borrow_ratio
FROM crosslink_entry_base AS entry
LEFT JOIN custom_property AS property
  ON property.parent_id = entry.custom_properties_id
 AND property.definition_id IN (
     SELECT pd_id FROM custom_property_definition
     WHERE pd_name = 'policy.ill.InstitutionalLoanToBorrowRatio'
 )
LEFT JOIN custom_property_text AS text_property ON text_property.id = property.id
GROUP BY entry.entry_id, entry.name;

DO $$
DECLARE
    problem text;
BEGIN
    SELECT string_agg(entry_id || ' (' || name || ')', ', ' ORDER BY entry_id)
    INTO problem
    FROM crosslink_entry_ratios
    WHERE property_count > 1;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Directory entries have multiple policy.ill.InstitutionalLoanToBorrowRatio properties: %', problem;
    END IF;

    -- Keep these limits aligned with Directory's lendToBorrowRatio validator:
    -- positive decimals, at most four integer digits and two decimal places.
    SELECT string_agg(entry_id || ' (' || name || ')', ', ' ORDER BY entry_id)
    INTO problem
    FROM crosslink_entry_ratios
    WHERE property_count = 1
      AND (lend_to_borrow_ratio IS NULL
           OR length(lend_to_borrow_ratio) > 15
           OR lend_to_borrow_ratio !~ '^((0{0,3}[1-9]|0{0,2}[1-9][0-9]|0?[1-9][0-9]{2}|[1-9][0-9]{3})(\.[0-9]{1,2})?|0{1,4}\.([1-9][0-9]?|0[1-9])):((0{0,3}[1-9]|0{0,2}[1-9][0-9]|0?[1-9][0-9]{2}|[1-9][0-9]{3})(\.[0-9]{1,2})?|0{1,4}\.([1-9][0-9]?|0[1-9]))$');
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Directory entries have invalid policy.ill.InstitutionalLoanToBorrowRatio values: %', problem;
    END IF;
END
$$;

CREATE TEMP TABLE crosslink_hierarchy ON COMMIT DROP AS
WITH RECURSIVE hierarchy AS (
    SELECT
        entry.entry_id,
        entry.parent_id,
        0 AS depth,
        ARRAY[entry.entry_id]::text[] AS entry_path
    FROM crosslink_entry_base AS entry
    WHERE entry.parent_id IS NULL

    UNION ALL

    SELECT
        child.entry_id,
        child.parent_id,
        parent.depth + 1,
        parent.entry_path || child.entry_id
    FROM hierarchy AS parent
    JOIN crosslink_entry_base AS child
      ON child.parent_id = parent.entry_id
    WHERE NOT child.entry_id = ANY(parent.entry_path)
)
SELECT * FROM hierarchy;

DO $$
DECLARE
    problem text;
    consortium_count integer;
    entry_count integer;
    hierarchy_count integer;
    hierarchy_duplicates text;
    minimum_cost_text text;
    service_level_text text;
    local_entry_count integer;
    ncip_server_text text;
    ncip_from_agency_text text;
    ncip_dependent_config boolean;
    max_requests_text text;
    duplicate_check_window_text text;
BEGIN
    SELECT count(*) INTO consortium_count
    FROM crosslink_entry_base
    WHERE entry_type = 'Consortium';
    IF consortium_count <> 1 THEN
        RAISE EXCEPTION 'CrossLink directory export requires exactly one Consortium entry; found %', consortium_count;
    END IF;

    SELECT string_agg(entry_id || ' (' || coalesce(name, 'NULL') || ')', ', ' ORDER BY entry_id)
    INTO problem
    FROM crosslink_entry_base
    WHERE nullif(btrim(name), '') IS NULL;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Directory entries need nonblank names: %', problem;
    END IF;

    SELECT string_agg(entry_id || ' (' || name || ')', ', ' ORDER BY entry_id)
    INTO problem
    FROM crosslink_entry_base
    WHERE entry_type IS NULL;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Directory entries have unsupported or missing types: %', problem;
    END IF;

    SELECT string_agg(authority || ':' || symbol, ', ' ORDER BY authority, symbol)
    INTO problem
    FROM (
        SELECT authority, symbol
        FROM crosslink_symbols
        GROUP BY authority, symbol
        HAVING count(*) > 1
    ) AS duplicate_symbol;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Symbols are not unique after trimming and uppercasing: %', problem;
    END IF;

    SELECT count(*) INTO entry_count FROM crosslink_entry_base;
    SELECT count(*) INTO hierarchy_count FROM crosslink_hierarchy;
    IF hierarchy_count <> entry_count THEN
        SELECT string_agg(entry.entry_id || ' (' || entry.name || ')', ', ' ORDER BY entry.entry_id)
        INTO problem
        FROM crosslink_entry_base AS entry
        LEFT JOIN crosslink_hierarchy AS hierarchy USING (entry_id)
        WHERE hierarchy.entry_id IS NULL;

        SELECT string_agg(entry_id || ' (' || row_count || ' rows)', ', ' ORDER BY entry_id)
        INTO hierarchy_duplicates
        FROM (
            SELECT entry_id, count(*) AS row_count
            FROM crosslink_hierarchy
            GROUP BY entry_id
            HAVING count(*) > 1
        ) AS duplicates;

        RAISE EXCEPTION
            'Directory hierarchy mismatch: % base entries, % hierarchy rows; missing entries: %; duplicate hierarchy entries: %',
            entry_count,
            hierarchy_count,
            coalesce(problem, '<none>'),
            coalesce(hierarchy_duplicates, '<none>');
    END IF;

    SELECT string_agg(child.entry_id || ' (' || child.name || ')', ', ' ORDER BY child.entry_id)
    INTO problem
    FROM crosslink_entry_base AS child
    LEFT JOIN crosslink_entry_base AS parent ON parent.entry_id = child.parent_id
    WHERE (child.entry_type = 'Consortium' AND child.parent_id IS NOT NULL)
       OR (child.entry_type = 'Institution' AND child.parent_id IS NOT NULL AND parent.entry_type <> 'Consortium')
       OR (child.entry_type = 'Branch' AND (child.parent_id IS NULL OR parent.entry_type <> 'Institution'));
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Directory entries have parent relationships rejected by CrossLink: %', problem;
    END IF;

    SELECT string_agg(service.se_id, ', ' ORDER BY service.se_id)
    INTO problem
    FROM service
    JOIN service_account ON service_account.sa_service = service.se_id
    JOIN crosslink_entry_base ON crosslink_entry_base.entry_id = service_account.sa_account_holder
    LEFT JOIN refdata_value AS service_type ON service_type.rdv_id = service.se_type_fk
    WHERE nullif(btrim(service.se_name), '') IS NULL
       OR nullif(btrim(service.se_address), '') IS NULL
       OR nullif(btrim(service_type.rdv_value), '') IS NULL;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Directory services cannot become CrossLink endpoints because required values are blank: %', problem;
    END IF;

    SELECT string_agg(st_key || ' (' || setting_count || ' rows)', ', ' ORDER BY st_key)
    INTO problem
    FROM (
        SELECT st_key, count(*) AS setting_count
        FROM app_setting
        WHERE st_key IN (
            'default_service_level', 'minimum_cost', 'default_request_symbol',
            'host_lms_integration', 'ncip_server_address', 'ncip_from_agency',
            'ncip_from_agency_authentication', 'ncip_to_agency', 'borrower_check',
            'accept_item', 'check_in_item', 'check_out_item', 'use_request_item',
            'ncip_request_item_pickup_location', 'ncip_use_title_request_type',
            'default_institutional_patron_id', 'z3950_server_address',
            'max_requests', 'check_duplicate_time', 'default_copyright_type',
            'request_id_prefix'
        )
        GROUP BY st_key
        HAVING count(*) > 1
    ) AS duplicate_setting;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Export settings must have at most one row per key: %', problem;
    END IF;

    SELECT service_level, minimum_cost
    INTO service_level_text, minimum_cost_text
    FROM crosslink_tier_settings;
    IF service_level_text NOT IN ('express', 'normal', 'rush', 'secondarymail', 'standard', 'urgent') THEN
        RAISE EXCEPTION 'Unsupported default_service_level for CrossLink tier: %', service_level_text;
    END IF;
    IF minimum_cost_text !~ '^(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+)$' THEN
        RAISE EXCEPTION 'minimum_cost must be a nonnegative number for CrossLink tier export: %', minimum_cost_text;
    END IF;

    SELECT max_requests_per_patron
    INTO max_requests_text
    FROM crosslink_tenant_settings;
    IF max_requests_text IS NOT NULL THEN
        IF max_requests_text !~ '^[0-9]+$' THEN
            RAISE EXCEPTION 'max_requests must be an integer from 0 through 2147483647: %', max_requests_text;
        END IF;
        IF max_requests_text::numeric > 2147483647 THEN
            RAISE EXCEPTION 'max_requests must be an integer from 0 through 2147483647: %', max_requests_text;
        END IF;
    END IF;

    SELECT duplicate_check_window_hours
    INTO duplicate_check_window_text
    FROM crosslink_tenant_settings;
    IF duplicate_check_window_text IS NOT NULL THEN
        IF duplicate_check_window_text !~ '^[0-9]+$'
           OR duplicate_check_window_text::numeric > 2147483647 THEN
            RAISE EXCEPTION 'check_duplicate_time must be an integer from 0 through 2147483647: %', duplicate_check_window_text;
        END IF;
    END IF;

    SELECT string_agg(source || ':' || record_id || '=' || supply_preference, ', ' ORDER BY source, record_id)
    INTO problem
    FROM (
        SELECT 'location' AS source, hll_id::text AS record_id,
               hll_supply_preference::text AS supply_preference
        FROM host_lms_location
        WHERE hll_supply_preference > 10000
          AND coalesce(hll_hidden, false) IS FALSE

        UNION ALL

        SELECT 'shelving-location', hlsl_id::text, hlsl_supply_preference::text
        FROM host_lms_shelving_loc
        WHERE hlsl_supply_preference > 10000
          AND coalesce(hlsl_hidden, false) IS FALSE

        UNION ALL

        SELECT 'location-policy', site.sls_id::text, site.sls_supply_preference::text
        FROM shelving_loc_site AS site
        JOIN host_lms_location AS location ON location.hll_id = site.sls_location_fk
        JOIN host_lms_shelving_loc AS shelving ON shelving.hlsl_id = site.sls_shelving_loc_fk
        WHERE site.sls_supply_preference > 10000
          AND coalesce(location.hll_hidden, false) IS FALSE
          AND coalesce(shelving.hlsl_hidden, false) IS FALSE
    ) AS invalid_preference;
    IF problem IS NOT NULL THEN
        RAISE EXCEPTION 'Holdings supply preferences must not exceed 10000: %', problem;
    END IF;

    SELECT
        ncip_server_address,
        ncip_from_agency,
        ncip_from_agency_authentication IS NOT NULL
            OR ncip_to_agency IS NOT NULL
            OR lower(borrower_check) = 'ncip'
            OR lower(accept_item) = 'ncip'
            OR lower(check_in_item) = 'ncip'
            OR lower(check_out_item) = 'ncip'
            OR lower(use_request_item) = 'ncip'
            OR supplier_pickup_location IS NOT NULL
    INTO ncip_server_text, ncip_from_agency_text, ncip_dependent_config
    FROM crosslink_tenant_settings;
    IF (ncip_server_text IS NULL) <> (ncip_from_agency_text IS NULL)
       OR (ncip_server_text IS NULL AND coalesce(ncip_dependent_config, false)) THEN
        RAISE EXCEPTION 'NCIP export requires both ncip_server_address and ncip_from_agency when NCIP configuration is present';
    END IF;

    IF (SELECT mode FROM crosslink_export_options) = 'tenant' THEN
        SELECT count(*) INTO local_entry_count FROM crosslink_local_entry;
        IF local_entry_count <> 1 THEN
            RAISE EXCEPTION 'owner must identify exactly one exported directory entry; found %', local_entry_count;
        END IF;
    ELSE
        IF NOT EXISTS (SELECT 1 FROM crosslink_mpals_entry) THEN
            RAISE EXCEPTION 'mode=mpals found no institutions outside tenant_symbols';
        END IF;

        SELECT string_agg(mpals_entry.entry_id || ' (' || entry.name || ': ' || mpals_entry.tenant || ')', ', ' ORDER BY mpals_entry.entry_id)
        INTO problem
        FROM crosslink_mpals_entry AS mpals_entry
        JOIN crosslink_entry_base AS entry ON entry.entry_id = mpals_entry.entry_id
        WHERE mpals_entry.tenant !~ '^[a-z][a-z0-9_]*$'
           OR mpals_entry.tenant IN (
               SELECT tenant FROM crosslink_mpals_entry GROUP BY tenant HAVING count(*) > 1
           );
        IF problem IS NOT NULL THEN
            RAISE EXCEPTION 'mpals entries have invalid or duplicate tenants derived from their ISIL symbols: %', problem;
        END IF;
    END IF;

END
$$;

CREATE TEMP TABLE crosslink_export_records ON COMMIT DROP AS
WITH ordered_entries AS (
    SELECT
        entry.*,
        ratio.lend_to_borrow_ratio,
        hierarchy.depth,
        row_number() OVER (
            ORDER BY hierarchy.depth,
                     CASE WHEN entry.entry_type = 'Consortium' THEN 0 ELSE 1 END,
                     entry.name,
                     entry.entry_id
        ) AS entry_order
    FROM crosslink_entry_base AS entry
    JOIN crosslink_entry_ratios AS ratio USING (entry_id)
    JOIN crosslink_hierarchy AS hierarchy USING (entry_id)
),
entry_records AS (
    SELECT
        1 AS record_type_order,
        entry.entry_order AS record_order,
        jsonb_build_object(
            'type', 'entry',
            'key', CASE
                WHEN entry.entry_type = 'Consortium'
                    THEN (SELECT entry_id FROM crosslink_consortium)
                ELSE entry.entry_id
            END,
            'data', jsonb_build_object(
                'name', entry.name,
                'type', entry.entry_type,
                'parent', CASE
                    WHEN parent_key.entry_type = 'Consortium'
                        THEN (SELECT entry_id FROM crosslink_consortium)
                    ELSE parent_key.entry_id
                END,
                'description', entry.description,
                'organizationId', NULL,
                'contactName', entry.contact_name,
                'email', entry.email,
                'fromEmail', NULL,
                'tenant', CASE
                    WHEN local_entry.entry_id IS NOT NULL
                      OR entry.parent_id IN (SELECT entry_id FROM crosslink_local_entry)
                    THEN export_options.tenant
                    ELSE coalesce(mpals_entry.tenant, mpals_parent.tenant)
                END,
                'vendor', CASE
                    WHEN local_entry.entry_id IS NOT NULL OR mpals_entry.entry_id IS NOT NULL
                    THEN 'ReShare'
                    ELSE NULL
                END,
                'phoneNumber', entry.phone_number,
                'lmsLocationCode', entry.lms_location_code,
                'lendToBorrowRatio', entry.lend_to_borrow_ratio,
                'hrid', NULL,
                'timeZone', NULL,
                'symbols', coalesce(symbols.items, '[]'::jsonb),
                'endpoints', coalesce(endpoints.items, '[]'::jsonb),
                'addresses', coalesce(addresses.items, '[]'::jsonb),
                'closures', '[]'::jsonb,
                'lmsConfig', coalesce(lms_config.item, branch_lms_config.item),
                'catalogConfig', catalog_config.item,
                'illConfig', ill_config.item,
                'holdingsPolicy', holdings_policy.item
            )
        ) AS record
    FROM ordered_entries AS entry
    CROSS JOIN crosslink_export_options AS export_options
    LEFT JOIN crosslink_entry_base AS parent_key
      ON parent_key.entry_id = entry.parent_id
    LEFT JOIN LATERAL (
        SELECT jsonb_agg(
            jsonb_build_object('authority', authority, 'symbol', symbol)
            ORDER BY key_order
        ) AS items
        FROM crosslink_symbols
        WHERE entry_id = entry.entry_id
    ) AS symbols ON true
    LEFT JOIN LATERAL (
        SELECT jsonb_agg(endpoint ORDER BY endpoint ->> 'name', endpoint ->> 'type', endpoint ->> 'address') AS items
        FROM (
            SELECT DISTINCT jsonb_build_object(
                'name', service.se_name,
                'type', service_type.rdv_value,
                'address', service.se_address
            ) AS endpoint
            FROM service_account
            JOIN service ON service.se_id = service_account.sa_service
            JOIN refdata_value AS service_type ON service_type.rdv_id = service.se_type_fk
            WHERE service_account.sa_account_holder = entry.entry_id
        ) AS distinct_endpoints
    ) AS endpoints ON true
    LEFT JOIN LATERAL (
        SELECT jsonb_agg(address_record ORDER BY address_order) AS items
        FROM (
            SELECT
                address.addr_id AS address_order,
                jsonb_build_object(
                    'type', CASE lower(btrim(address.addr_label))
                        WHEN 'default' THEN 'Default'
                        WHEN 'shipping' THEN 'Shipping'
                        WHEN 'billing' THEN 'Billing'
                        WHEN 'other' THEN 'Other'
                        ELSE 'Other'
                    END,
                    'addressComponents', coalesce(components.items, '[]'::jsonb)
                ) AS address_record
            FROM address
            -- addr_country_code holds the legacy address-plugin selector: an
            -- ISO 3166-1 alpha-2 code, a GB-* subdivision, or the generic
            -- plugin's name, which is not a country.
            CROSS JOIN LATERAL (
                SELECT CASE
                    WHEN btrim(address.addr_country_code) ~ '^[A-Za-z]{2}$'
                        THEN upper(btrim(address.addr_country_code))
                    WHEN btrim(address.addr_country_code) ~* '^GB-[A-Z]{3}$' THEN 'GB'
                END AS code
            ) AS address_country
            LEFT JOIN LATERAL (
                SELECT jsonb_agg(
                    jsonb_build_object('seq', component.seq, 'type', component.type, 'value', component.value)
                    ORDER BY component.seq, component.component_order
                ) AS items
                FROM (
                    SELECT
                        address_line.al_seq::integer AS seq,
                        address_line.al_id AS component_order,
                        CASE lower(btrim(address_line_type.rdv_value))
                            WHEN 'department' THEN 'Department'
                            WHEN 'premise' THEN 'Premise'
                            WHEN 'thoroughfare' THEN 'Thoroughfare'
                            WHEN 'postalcodeortown' THEN 'PostalCodeOrTown'
                            WHEN 'locality' THEN 'Locality'
                            WHEN 'administrativearea' THEN 'AdministrativeArea'
                            WHEN 'postalcode' THEN 'PostalCode'
                            WHEN 'postbox' THEN 'PostBox'
                            WHEN 'postoffice' THEN 'PostOffice'
                            WHEN 'country' THEN 'Country'
                            -- CountryCode holds only ISO 3166-1 alpha-2
                            -- codes; other non-blank values are country
                            -- names. Blank values stay CountryCode, as
                            -- Directory migration 032 leaves them.
                            WHEN 'countrycode' THEN CASE
                                WHEN btrim(address_line.al_value) ~ '^[A-Za-z]{2}$'
                                  OR btrim(address_line.al_value) = '' THEN 'CountryCode'
                                ELSE 'Country'
                            END
                            ELSE 'Other'
                        END AS type,
                        CASE
                            WHEN lower(btrim(address_line_type.rdv_value)) = 'countrycode'
                             AND btrim(address_line.al_value) ~ '^[A-Za-z]{2}$'
                                THEN upper(btrim(address_line.al_value))
                            ELSE address_line.al_value
                        END AS value
                    FROM address_line
                    JOIN refdata_value AS address_line_type
                      ON address_line_type.rdv_id = address_line.al_type_rv_fk
                    WHERE address_line.owner_id = address.addr_id

                    UNION ALL

                    SELECT
                        coalesce(max(address_line.al_seq), 0)::integer + 1 AS seq,
                        '~country-code' AS component_order,
                        'CountryCode' AS type,
                        address_country.code AS value
                    FROM address_line
                    LEFT JOIN refdata_value AS address_line_type
                      ON address_line_type.rdv_id = address_line.al_type_rv_fk
                    WHERE address_line.owner_id = address.addr_id
                    HAVING address_country.code IS NOT NULL
                       AND count(*) FILTER (
                           WHERE lower(btrim(address_line_type.rdv_value)) = 'countrycode'
                             AND btrim(address_line.al_value) ~ '^[A-Za-z]{2}$'
                       ) = 0
                ) AS component
            ) AS components ON true
            WHERE address.owner_id = entry.entry_id
        ) AS entry_addresses
    ) AS addresses ON true
    LEFT JOIN crosslink_local_entry AS local_entry ON local_entry.entry_id = entry.entry_id
    LEFT JOIN crosslink_mpals_entry AS mpals_entry ON mpals_entry.entry_id = entry.entry_id
    LEFT JOIN crosslink_mpals_entry AS mpals_parent ON mpals_parent.entry_id = entry.parent_id
    CROSS JOIN crosslink_tenant_settings AS tenant_settings
    LEFT JOIN LATERAL (
        SELECT jsonb_build_object(
            'vendor', CASE lower(tenant_settings.host_lms_integration)
                WHEN 'alma' THEN 'Alma'
                WHEN 'sierra' THEN 'Sierra'
                WHEN 'koha' THEN 'Koha'
                WHEN 'folio' THEN 'FOLIO'
                WHEN 'evergreen' THEN 'Evergreen'
                WHEN 'horizon' THEN 'Horizon'
                WHEN 'polaris' THEN 'Polaris'
                WHEN 'symphony' THEN 'Symphony'
                WHEN 'wms' THEN 'WMS'
                WHEN 'wms2' THEN 'WMS'
                WHEN 'aleph' THEN 'Aleph'
                ELSE 'Generic'
            END,
            'ncipVersion', CASE lower(tenant_settings.host_lms_integration)
                WHEN 'horizon' THEN '1.0'
                WHEN 'polaris' THEN '1.0'
                WHEN 'symphony' THEN '1.0'
                ELSE '2.02'
            END,
            'ncipNamespaceEnabled', lower(tenant_settings.host_lms_integration) IS DISTINCT FROM 'koha',
            'bibIdNormalization', CASE lower(tenant_settings.host_lms_integration)
                WHEN 'sierra' THEN 'sierra'
                WHEN 'symphony' THEN 'stripLeadingNonDigits'
                ELSE 'none'
            END,
            'address', tenant_settings.ncip_server_address,
            'fromAgency', tenant_settings.ncip_from_agency,
            'fromAgencyAuthentication', tenant_settings.ncip_from_agency_authentication,
            'toAgency', tenant_settings.ncip_to_agency,
            'lookupUserEnabled', lower(tenant_settings.borrower_check) = 'ncip'IS TRUE,
            'acceptItemEnabled', lower(tenant_settings.accept_item) = 'ncip'IS TRUE,
            'checkInItemEnabled', lower(tenant_settings.check_in_item) = 'ncip'IS TRUE,
            'checkOutItemEnabled', lower(tenant_settings.check_out_item) = 'ncip'IS TRUE,
            'itemLocation', entry.item_location,
            'requestItemRequestType', CASE lower(tenant_settings.host_lms_integration)
                WHEN 'sierra' THEN 'Hold'
                WHEN 'folio' THEN 'Page'
                ELSE 'Loan'
            END,
            'requestItemRequestScopeType', CASE lower(tenant_settings.host_lms_integration)
                WHEN 'sierra' THEN 'Title'
                WHEN 'folio' THEN CASE
                    WHEN lower(tenant_settings.ncip_use_title_request_type) = 'yes' THEN 'Title'
                    ELSE 'Item'
                END
                ELSE 'Bibliographic Item'
            END,
            'requestItemBibIdCode', CASE lower(tenant_settings.host_lms_integration)
                WHEN 'evergreen' THEN 'BibID'
                ELSE 'SYSNUMBER'
            END,
            'requestItemEnabled', lower(tenant_settings.use_request_item) = 'ncip'IS TRUE,
            'requestItemPickupLocationEnabled', CASE
                WHEN lower(tenant_settings.host_lms_integration) IN ('evergreen', 'horizon', 'polaris', 'symphony')
                    THEN false
                ELSE entry.lms_location_code IS NOT NULL
            END,
            'requesterPickupLocation', entry.lms_location_code,
            'supplierPickupLocation', tenant_settings.supplier_pickup_location,
            'requesterPatronPattern', tenant_settings.default_institutional_patron_id,
            'patronProfiles', coalesce((
                SELECT jsonb_agg(jsonb_build_object(
                    'code', profile.hlpp_code,
                    'name', profile.hlpp_name,
                    'canCreateRequests', coalesce(profile.hlpp_can_create_requests, true)
                ) ORDER BY profile.hlpp_code, profile.hlpp_id)
                FROM host_lms_patron_profile AS profile
                WHERE coalesce(profile.hlpp_hidden, false) IS FALSE
            ), '[]'::jsonb)
        ) AS item
        WHERE local_entry.entry_id IS NOT NULL
           AND tenant_settings.ncip_server_address IS NOT NULL
          AND tenant_settings.ncip_from_agency IS NOT NULL
    ) AS lms_config ON true
    LEFT JOIN LATERAL (
        SELECT jsonb_build_object(
            -- Branches store only their pickup code and inherit every other
            -- circulation setting from their institution.
            'vendor', NULL,
            'ncipVersion', NULL,
            'ncipNamespaceEnabled', NULL,
            'bibIdNormalization', NULL,
            'address', NULL,
            'fromAgency', NULL,
            'fromAgencyAuthentication', NULL,
            'toAgency', NULL,
            'lookupUserEnabled', NULL,
            'acceptItemEnabled', NULL,
            'checkInItemEnabled', NULL,
            'checkOutItemEnabled', NULL,
            'itemLocation', NULL,
            'requestItemRequestType', NULL,
            'requestItemRequestScopeType', NULL,
            'requestItemBibIdCode', NULL,
            'requestItemEnabled', NULL,
            'requestItemPickupLocationEnabled', NULL,
            'requesterPickupLocation', entry.lms_location_code,
            'supplierPickupLocation', NULL,
            'requesterPatronPattern', NULL,
            'patronProfiles', NULL
        ) AS item
        WHERE entry.parent_id IN (SELECT entry_id FROM crosslink_local_entry)
          AND nullif(btrim(entry.lms_location_code), '') IS NOT NULL
          AND tenant_settings.ncip_server_address IS NOT NULL
          AND tenant_settings.ncip_from_agency IS NOT NULL
    ) AS branch_lms_config ON true
    LEFT JOIN LATERAL (
        SELECT jsonb_build_object(
            'profile', CASE lower(tenant_settings.host_lms_integration)
                WHEN 'alma' THEN 'Alma'
                WHEN 'sierra' THEN 'Sierra'
                WHEN 'koha' THEN 'Koha'
                WHEN 'folio' THEN 'FOLIO'
                WHEN 'evergreen' THEN 'Evergreen'
                WHEN 'horizon' THEN 'Horizon'
                WHEN 'polaris' THEN 'Polaris'
                WHEN 'symphony' THEN 'Symphony'
                WHEN 'wms' THEN 'WMS'
                WHEN 'wms2' THEN 'WMS'
                WHEN 'aleph' THEN 'Aleph'
                ELSE 'Generic'
            END,
            'metadataUpdateMode', NULL,
            'sru', NULL,
            'zoom', jsonb_build_object(
                'address', tenant_settings.z3950_server_address,
                'options', NULL
            ),
            'queryConfig', NULL,
            'holdingsFormat', NULL,
            'metadataFormat', NULL
        ) AS item
        WHERE local_entry.entry_id IS NOT NULL
          AND tenant_settings.z3950_server_address IS NOT NULL
    ) AS catalog_config ON true
    LEFT JOIN LATERAL (
        SELECT jsonb_build_object(
            'isPickupLocation', pickup.is_pickup_location,
            'iso18626Url', iso_endpoint.address,
            'iso18626Vendor', CASE WHEN iso_endpoint.address IS NULL THEN NULL ELSE 'ReShare' END,
            'lendersOfLastResort', CASE WHEN local_entry.entry_id IS NOT NULL
                THEN (SELECT item FROM crosslink_last_resort_lenders)
                ELSE '[]'::jsonb
            END,
            'includeRequestingAgencyInfo', false,
            'includeSupplierInfo', false,
            'includeReturnInfo', false,
            'includeVendorNote', false,
            'useOfferedCosts', NULL,
            'noteFieldSeparator', NULL,
            'supplierPatronPattern', NULL,
            'requestIdPrefix', CASE
                WHEN local_entry.entry_id IS NOT NULL
                  OR entry.parent_id IN (SELECT entry_id FROM crosslink_local_entry)
                THEN tenant_settings.request_id_prefix
                ELSE NULL
            END,
            'duplicateCheckWindowHours', CASE
                WHEN local_entry.entry_id IS NOT NULL
                  OR entry.parent_id IN (SELECT entry_id FROM crosslink_local_entry)
                THEN tenant_settings.duplicate_check_window_hours::integer
                ELSE NULL
            END,
            'maxRequestsPerPatron', CASE
                WHEN local_entry.entry_id IS NOT NULL
                  OR entry.parent_id IN (SELECT entry_id FROM crosslink_local_entry)
                THEN tenant_settings.max_requests_per_patron::integer
                ELSE NULL
            END
        ) || CASE WHEN local_entry.entry_id IS NOT NULL
            THEN (SELECT item FROM crosslink_ill_lists) || (SELECT item FROM crosslink_default_copyright_type)
            ELSE '{}'::jsonb
        END || CASE WHEN entry.entry_type = 'Branch'
            -- Branches store only isPickupLocation and inherit the rest from their institution.
            THEN jsonb_build_object(
                'iso18626Url', NULL,
                'iso18626Vendor', NULL,
                'lendersOfLastResort', NULL,
                'includeRequestingAgencyInfo', NULL,
                'includeSupplierInfo', NULL,
                'includeReturnInfo', NULL,
                'includeVendorNote', NULL,
                'useOfferedCosts', NULL,
                'noteFieldSeparator', NULL,
                'supplierPatronPattern', NULL,
                'requestIdPrefix', NULL,
                'duplicateCheckWindowHours', NULL,
                'maxRequestsPerPatron', NULL
            )
            ELSE '{}'::jsonb
        END AS item
        FROM (
            SELECT EXISTS (
                SELECT 1
                FROM directory_entry_tag
                JOIN tag ON tag.id = directory_entry_tag.tag_id
                WHERE directory_entry_tag.directory_entry_tags_id = entry.entry_id
                  AND lower(btrim(tag.norm_value)) = 'pickup'
            ) AS is_pickup_location
        ) AS pickup
        LEFT JOIN LATERAL (
            SELECT service.se_address AS address
            FROM service_account
            JOIN service ON service.se_id = service_account.sa_service
            JOIN refdata_value AS service_type ON service_type.rdv_id = service.se_type_fk
            WHERE service_account.sa_account_holder = entry.entry_id
              AND (local_entry.entry_id IS NOT NULL OR mpals_entry.entry_id IS NOT NULL)
              AND upper(btrim(service_type.rdv_value)) = 'ISO18626'
            ORDER BY service.se_id
            LIMIT 1
        ) AS iso_endpoint ON true
        WHERE local_entry.entry_id IS NOT NULL
           OR mpals_entry.entry_id IS NOT NULL
           OR pickup.is_pickup_location
    ) AS ill_config ON true
    LEFT JOIN LATERAL (
        SELECT jsonb_build_object(
            'locations', coalesce((
                SELECT jsonb_agg(jsonb_build_object(
                    'code', location.hll_code,
                    'name', coalesce(location.hll_name, location.hll_code),
                    'supplyPreference', CASE
                        WHEN location.hll_supply_preference < 0 THEN -1
                        ELSE coalesce(location.hll_supply_preference, 0)::integer
                    END
                ) ORDER BY location.hll_code)
                FROM host_lms_location AS location
                WHERE coalesce(location.hll_hidden, false) IS FALSE
            ), '[]'::jsonb),
            'shelvingLocations', coalesce((
                SELECT jsonb_agg(jsonb_build_object(
                    'code', shelving.hlsl_code,
                    'name', coalesce(shelving.hlsl_name, shelving.hlsl_code),
                    'supplyPreference', CASE
                        WHEN shelving.hlsl_supply_preference < 0 THEN -1
                        ELSE coalesce(shelving.hlsl_supply_preference, 0)::integer
                    END
                ) ORDER BY shelving.hlsl_code)
                FROM host_lms_shelving_loc AS shelving
                WHERE coalesce(shelving.hlsl_hidden, false) IS FALSE
            ), '[]'::jsonb),
            'locationPolicies', coalesce((
                SELECT jsonb_agg(jsonb_build_object(
                    'locationCode', location.hll_code,
                    'shelvingLocationCode', shelving.hlsl_code,
                    'supplyPreference', CASE
                        WHEN site.sls_supply_preference < 0 THEN -1
                        ELSE coalesce(site.sls_supply_preference, 0)::integer
                    END
                ) ORDER BY location.hll_code, shelving.hlsl_code)
                FROM shelving_loc_site AS site
                JOIN host_lms_location AS location ON location.hll_id = site.sls_location_fk
                JOIN host_lms_shelving_loc AS shelving ON shelving.hlsl_id = site.sls_shelving_loc_fk
                WHERE coalesce(location.hll_hidden, false) IS FALSE
                  AND coalesce(shelving.hlsl_hidden, false) IS FALSE
            ), '[]'::jsonb),
            'itemLoanPolicies', coalesce((
                SELECT jsonb_agg(jsonb_build_object(
                    'code', policy.hlilp_code,
                    'name', coalesce(policy.hlilp_name, policy.hlilp_code),
                    'lendable', policy.hlilp_lendable
                ) ORDER BY policy.hlilp_code)
                FROM host_lms_item_loan_policy AS policy
                WHERE policy.hlilp_hidden IS FALSE
            ), '[]'::jsonb)
        ) AS item
        WHERE local_entry.entry_id IS NOT NULL
    ) AS holdings_policy ON true
    WHERE export_options.include_consortium OR entry.entry_type <> 'Consortium'
),
consortium AS (
    SELECT entry_id
    FROM crosslink_consortium
),
members AS (
    SELECT
        entry.entry_order,
        entry.entry_id,
        row_number() OVER (ORDER BY entry.entry_order)::integer AS priority
    FROM ordered_entries AS entry
    WHERE entry.entry_type <> 'Consortium'
),
tier_types AS (
    SELECT 'loan'::text AS tier_type

    UNION ALL

    SELECT 'copy'::text AS tier_type
),
tier_records AS (
    SELECT
        2 AS record_type_order,
        row_number() OVER (ORDER BY tier_type.tier_type) AS record_order,
        jsonb_build_object(
            'type', 'tier',
            'key', jsonb_build_object(
                'consortium', consortium.entry_id,
                'name', 'Default ' || settings.service_level || ' ' || tier_type.tier_type
            ),
            'data', jsonb_build_object(
                'level', settings.service_level,
                'type', tier_type.tier_type,
                'cost', settings.minimum_cost::double precision,
                'entries', coalesce((
                    SELECT jsonb_agg(
                        member.entry_id
                        ORDER BY member.entry_order
                    )
                    FROM members AS member
                ), '[]'::jsonb)
            )
        ) AS record
    FROM crosslink_tier_settings AS settings
    CROSS JOIN tier_types AS tier_type
    CROSS JOIN consortium
    CROSS JOIN crosslink_export_options AS export_options
    WHERE export_options.include_tiers_network
),
network_record AS (
    SELECT
        3 AS record_type_order,
        1::bigint AS record_order,
        jsonb_build_object(
            'type', 'network',
            'key', jsonb_build_object(
                'consortium', consortium.entry_id,
                'name', 'Default'
            ),
            'data', jsonb_build_object(
                'reciprocal', true,
                'entries', coalesce((
                    SELECT jsonb_agg(
                        jsonb_build_object(
                            'entry', member.entry_id,
                            'priority', member.priority
                        )
                        ORDER BY member.entry_order
                    )
                    FROM members AS member
                ), '[]'::jsonb)
            )
        ) AS record
    FROM consortium
    CROSS JOIN crosslink_export_options AS export_options
    WHERE export_options.include_tiers_network
),
export_records AS (
    SELECT record_type_order, record_order, record FROM entry_records
    UNION ALL
    SELECT record_type_order, record_order, record FROM tier_records
    UNION ALL
    SELECT record_type_order, record_order, record FROM network_record
)
SELECT record_type_order, record_order, record
FROM export_records;

DO $$
DECLARE
    oversized_records text;
BEGIN
    SELECT string_agg(
        record_type_order || ':' || record_order || ' (' || octet_length(record::text) || ' bytes)',
        ', ' ORDER BY record_type_order, record_order
    )
    INTO oversized_records
    FROM crosslink_export_records
    WHERE octet_length(record::text) > 1048576;

    IF oversized_records IS NOT NULL THEN
        RAISE EXCEPTION 'CrossLink directory import records exceed the 1 MiB limit: %', oversized_records;
    END IF;
END
$$;

SELECT record::text
FROM crosslink_export_records
ORDER BY record_type_order, record_order;

COMMIT;
