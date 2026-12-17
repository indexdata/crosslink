-- Export open mod-rs patron requests as CrossLink import NDJSON.
--
-- Run this against one mod-rs tenant schema. The database role/search_path must
-- resolve the tables below to that tenant's schema. The owner must be the local
-- institution's canonical symbol and must already exist in CrossLink's directory.
--
-- Example:
--   psql "$DATABASE_URL" \
--     --set=ON_ERROR_STOP=1 \
--     --set=owner='ISIL:US-RS1' \
--     --set=broker='ISIL:BROKER' \
--     [--set=tenant=TENANT_ID] \
--     --file=migration/export-crosslink-open-patron-requests.sql \
--     --quiet --tuples-only --no-align \
--     > crosslink-open-patron-requests.ndjson
--
-- Import into CrossLink with conflictPolicy=fail for the initial migration.
-- The CrossLink importer limits each NDJSON record to 1 MiB.
--
-- Migration policy:
--   * "Open" means the request's state_model_status row is non-terminal.
--   * Both borrowing (requester) and lending (supplier) requests are exported.
--   * Standard mod-rs, nonreturnable, and SLNP states are mapped to the closest
--     state in CrossLink's "default" model. Review the mapping below before use.
--   * The ISO18626 request is reconstructed from normalized mod-rs columns.
--     Unsourced borrowing requests use the configured CrossLink broker symbol
--     as the required supplying agency without acquiring a supplier assignment.
--   * Borrowing items come from request_volume: barcode is the temporary item
--     barcode in the requester LMS and itemId is the supplier's barcode. A
--     borrowing request without volumes falls back to pr_selected_item_barcode
--     as itemId with the request ID as barcode. Lending volumes use rv_item_id
--     as the barcode, then fall back to pr_selected_item_barcode. Symphony loans
--     awaiting pull slips or picking can use the item ID from the matching NCIP hold.
--   * Borrowing requests include a synthesized ILL transaction and their rota as
--     located suppliers. A rota entry without a peer symbol uses its directory
--     reference directly when it is a symbol; otherwise it uses the first symbol
--     of that directory entry in directory export order. The selected entry
--     prefers the current supplier's symbol when that directory entry owns it,
--     including when the directory reference is another symbol of that entry.
--     Entries without a usable symbol stop the export. Lending requests must
--     not include an ILL transaction.
--   * A borrowing request's supplierSymbol is the current lender:
--     pr_sup_inst_symbol, else the resolved supplier
--     (pr_resolved_sup_inst_symbol_fk), else the selected rota entry. Requests
--     not yet sent to a lender have no supplierSymbol.
--   * Notifications without enough information to identify both parties are
--     omitted. Loan conditions are exported as condition notifications.
--   * Audit history, protocol audit payloads, batches, and queued jobs are not
--     represented by CrossLink's patron-request import contract and are omitted.
--   * The ILL due date (pr_parsed_due_date_rs) becomes
--     illResponse.statusInfo.dueDate, from which CrossLink sets the request's
--     due date. It is emitted only for loan states (shipped through returned),
--     with status Overdue for OVERDUE and Loaned otherwise; due dates left on
--     requests in earlier states are omitted.
--   * A borrowing request's pr_patron_email becomes patronInfo Email addresses,
--     one per comma- or semicolon-separated part that looks like an address
--     (x@y.z). Other parts, such as "none" or "N/A", are omitted and listed in
--     a NOTICE. CrossLink shows the first address and sends patron
--     notifications to all of them.
--   * copyrightType values become their ISO18626 CopyrightCompliance codes
--     (us-ccl becomes US-CCL), matched case-insensitively. Values that match no
--     ISO code are exported unchanged.
--   * mod-rs timestamps are treated as UTC.
--   * Requester request IDs drop the "~<rota position>" or "~norota" suffix
--     that mod-rs appends to non-SLNP protocol IDs. Borrowing requests use the
--     HRID; lending requests strip the suffix from the peer's request ID.
--   * Borrowing requests carry the FOLIO tenant ID: the psql `tenant` variable
--     when set, otherwise the current schema name without its _mod_rs suffix.
--     Lending requests carry no tenant, matching requests CrossLink receives.
--   * A borrowing request's requesterPickupLocationId is its
--     pr_resolved_pickup_location_fk, the directory entry ID that the directory
--     export keeps as the CrossLink entry key. It is emitted only when that
--     entry is the requesting institution or one of its direct branches and is
--     not tagged deleted; other values are omitted and listed in a NOTICE.
--   * Lending requests put pr_pref_service_point in the first physical address
--     line of requestedDeliveryInfo, where CrossLink displays the pickup location.
--
-- The preflight block runs before any NDJSON is emitted and stops the export if
-- an open request or rota entry has an unmapped state or is missing required
-- import data, or if a borrowing request's HRID is neither alphanumeric nor
-- PREFIX-N (as when the mod-rs prefix ends in "-"), where PREFIX is up to 16
-- ISIL characters (ASCII letters, digits, "/", ":" and "-"). Broker generated IDs have
-- the form PREFIX-N, so an alphanumeric HRID cannot collide with one. For a
-- PREFIX-N HRID whose PREFIX is the requester's request ID prefix, the broker
-- import raises PREFIX's HRID sequence past N so new IDs cannot collide either.
-- A PREFIX containing "/" is never a CrossLink prefix, because the directory
-- export removes "/", so such HRIDs get no reservation and cannot collide. Borrowing requests without an HRID keep their UUID.

\set ON_ERROR_STOP on

\if :{?broker}
\else
\set broker ''
\endif

SELECT :'broker' = btrim(:'broker')
   AND position(':' IN :'broker') > 1
   AND regexp_replace(:'broker', '^[^:]+:', '') <> ''
    AS crosslink_broker_symbol_valid
\gset

\if :crosslink_broker_symbol_valid
\else
\warn Invalid or missing broker symbol. Re-run with --set=broker=AUTHORITY:VALUE.
SELECT 1 / 0;
\endif

\if :{?tenant}
\else
\set tenant ''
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

-- Keep the staged volumes and exported request rows on the same snapshot.
BEGIN ISOLATION LEVEL REPEATABLE READ;

CREATE TEMP TABLE crosslink_state_map (
    legacy_state TEXT NOT NULL,
    side TEXT NOT NULL,
    service_type TEXT NOT NULL DEFAULT '*',
    crosslink_state TEXT NOT NULL,
    PRIMARY KEY (legacy_state, side, service_type)
) ON COMMIT DROP;

INSERT INTO crosslink_state_map (legacy_state, side, crosslink_state) VALUES
    -- States whose CrossLink targets apply to every service type
    ('REQ_IDLE',                         'borrowing', 'NEW'),
    ('REQ_VALIDATED',                    'borrowing', 'VALIDATED'),
    ('REQ_INVALID_PATRON',               'borrowing', 'INVALID_PATRON'),
    ('REQ_SOURCING_ITEM',                'borrowing', 'READY_TO_SEND'),
    ('REQ_SUPPLIER_IDENTIFIED',           'borrowing', 'SUPPLIER_LOCATED'),
    ('REQ_REQUEST_SENT_TO_SUPPLIER',     'borrowing', 'SENT'),
    ('REQ_CONDITIONAL_ANSWER_RECEIVED',  'borrowing', 'CONDITION_PENDING'),
    ('REQ_CANCEL_PENDING',               'borrowing', 'CANCEL_PENDING'),
    ('REQ_CANCELLED_WITH_SUPPLIER',      'borrowing', 'RETRY_PENDING'),
    ('REQ_UNABLE_TO_CONTACT_SUPPLIER',   'borrowing', 'RETRY_PENDING'),
    ('REQ_PENDING',                      'borrowing', 'SENT'),
    ('REQ_WILL_SUPPLY',                  'borrowing', 'WILL_SUPPLY'),
    ('REQ_EXPECTS_TO_SUPPLY',            'borrowing', 'WILL_SUPPLY'),
    ('REQ_LOCAL_REVIEW',                 'borrowing', 'NEEDS_REVIEW'),
    ('REQ_BLANK_FORM_REVIEW',            'borrowing', 'NEEDS_REVIEW'),
    ('REQ_DUPLICATE_REVIEW',             'borrowing', 'DUPLICATE'),
    ('REQ_ERROR',                        'borrowing', 'NEEDS_REVIEW'),
    ('REQ_OVER_LIMIT',                   'borrowing', 'OVER_LIMIT'),
    ('REQ_UNFILLED',                     'borrowing', 'UNFILLED'),
    ('REQ_END_OF_ROTA_REVIEWED',         'borrowing', 'UNFILLED'),
    ('SLNP_REQ_IDLE',                    'borrowing', 'NEW'),
    ('SLNP_REQ_ABORTED',                 'borrowing', 'NEEDS_REVIEW'),
    ('SLNP_REQ_ITEM_LOST',               'borrowing', 'NEEDS_REVIEW'),
    ('SLNP_REQ_PATRON_INVALID',          'borrowing', 'INVALID_PATRON'),
    ('RES_IDLE',                         'lending', 'NEW'),
    ('RES_PENDING_CONDITIONAL_ANSWER',   'lending', 'CONDITION_PENDING'),
    ('RES_NEW_AWAIT_PULL_SLIP',          'lending', 'WILL_SUPPLY'),
    ('RES_COPY_AWAIT_PICKING',           'lending', 'WILL_SUPPLY'),
    ('RES_CANCEL_REQUEST_RECEIVED',      'lending', 'CANCEL_REQUESTED'),
    ('RES_UNFILLED',                     'lending', 'UNFILLED'),
    ('SLNP_RES_IDLE',                    'lending', 'NEW'),
    ('SLNP_RES_NEW_AWAIT_PULL_SLIP',     'lending', 'WILL_SUPPLY');

-- Loan lifecycle targets apply to Loan and CopyOrLoan, but not Copy.
INSERT INTO crosslink_state_map
    (legacy_state, side, service_type, crosslink_state)
SELECT
    mapping.legacy_state,
    mapping.side,
    service_types.service_type,
    mapping.crosslink_state
FROM (VALUES
    ('REQ_SHIPPED',                       'borrowing', 'SHIPPED'),
    ('REQ_BORROWING_LIBRARY_RECEIVED',    'borrowing', 'RECEIVED'),
    ('REQ_OVERDUE',                       'borrowing', 'OVERDUE'),
    ('REQ_RECALLED',                      'borrowing', 'RECEIVED'),
    ('REQ_AWAITING_RETURN_SHIPPING',      'borrowing', 'RECEIVED'),
    ('REQ_CHECKED_IN',                    'borrowing', 'RECEIVED'),
    ('REQ_SHIPPED_TO_SUPPLIER',           'borrowing', 'SHIPPED_RETURNED'),
    ('REQ_BORROWER_RETURNED',             'borrowing', 'SHIPPED_RETURNED'),
    ('SLNP_REQ_SHIPPED',                  'borrowing', 'SHIPPED'),
    ('SLNP_REQ_CHECKED_IN',               'borrowing', 'RECEIVED'),
    ('SLNP_REQ_AWAITING_RETURN_SHIPPING', 'borrowing', 'RECEIVED'),
    ('RES_ITEM_SHIPPED',                  'lending',   'SHIPPED'),
    ('RES_ITEM_RETURNED',                 'lending',   'RECEIVED'),
    ('RES_CHECKED_IN_TO_RESHARE',         'lending',   'RECEIVED'),
    ('RES_AWAITING_RETURN_SHIPPING',      'lending',   'SHIPPED_RETURN'),
    ('RES_AWAIT_DESEQUESTRATION',         'lending',   'SHIPPED_RETURN'),
    ('RES_OVERDUE',                       'lending',   'OVERDUE'),
    ('SLNP_RES_ITEM_SHIPPED',             'lending',   'SHIPPED')
) AS mapping(legacy_state, side, crosslink_state)
CROSS JOIN (VALUES ('Loan'), ('CopyOrLoan')) AS service_types(service_type);

-- These supplier work states apply only to Loan in the default model.
INSERT INTO crosslink_state_map
    (legacy_state, side, service_type, crosslink_state)
VALUES
    ('RES_AWAIT_PICKING',       'lending', 'Loan', 'SEARCHING'),
    ('RES_SEQUESTERED',         'lending', 'Loan', 'ITEM_PENDING'),
    ('RES_AWAIT_PROXY_BORROWER','lending', 'Loan', 'ITEM_PENDING'),
    ('RES_HOLD_PLACED',         'lending', 'Loan', 'ITEM_PENDING'),
    ('RES_AWAIT_SHIP',          'lending', 'Loan', 'WILL_SUPPLY_PENDING'),
    ('RES_ERROR',               'lending', 'Loan', 'ITEM_PENDING'),
    ('SLNP_RES_ABORTED',        'lending', 'Loan', 'ITEM_PENDING'),
    ('SLNP_RES_AWAIT_PICKING',  'lending', 'Loan', 'ITEM_PENDING'),
    ('SLNP_RES_AWAIT_SHIP',     'lending', 'Loan', 'WILL_SUPPLY_PENDING');

INSERT INTO crosslink_state_map
    (legacy_state, side, service_type, crosslink_state)
VALUES
    ('REQ_LOANED_DIGITALLY',         'borrowing', 'Copy',       'COMPLETED'),
    ('REQ_LOANED_DIGITALLY',         'borrowing', 'Loan',       'RECEIVED'),
    ('REQ_LOANED_DIGITALLY',         'borrowing', 'CopyOrLoan', 'RECEIVED'),
    ('SLNP_REQ_DOCUMENT_AVAILABLE',  'borrowing', 'Copy',       'COMPLETED'),
    ('SLNP_REQ_DOCUMENT_AVAILABLE',  'borrowing', 'Loan',       'RECEIVED'),
    ('SLNP_REQ_DOCUMENT_AVAILABLE',  'borrowing', 'CopyOrLoan', 'RECEIVED'),
    ('RES_LOANED_DIGITALLY',           'lending',   'Copy',       'COMPLETED'),
    ('RES_LOANED_DIGITALLY',           'lending',   'Loan',       'SHIPPED'),
    ('RES_LOANED_DIGITALLY',           'lending',   'CopyOrLoan', 'SHIPPED'),
    ('RES_AWAIT_PICKING',              'lending',   'Copy',       'WILL_SUPPLY'),
    ('RES_AWAIT_PICKING',              'lending',   'CopyOrLoan', 'SEARCHING');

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

-- A rota entry's lastStatus is consumed as an ISO 18626 supplier status.
-- Keep its mapping separate from the patron-request state mapping above.
CREATE TEMP TABLE crosslink_rota_status_map (
    source_status TEXT NOT NULL,
    service_type TEXT NOT NULL DEFAULT '*',
    iso_status TEXT,
    PRIMARY KEY (source_status, service_type)
) ON COMMIT DROP;

INSERT INTO crosslink_rota_status_map (source_status, iso_status) VALUES
    -- These states do not identify an ISO supplier status; omit lastStatus.
    ('REQ_IDLE', NULL),
    ('REQ_VALIDATED', NULL),
    ('REQ_INVALID_PATRON', NULL),
    ('REQ_SOURCING_ITEM', NULL),
    ('REQ_SUPPLIER_IDENTIFIED', NULL),
    ('REQ_REQUEST_SENT_TO_SUPPLIER', NULL),
    ('REQ_CONDITIONAL_ANSWER_RECEIVED', NULL),
    ('REQ_CANCEL_PENDING', NULL),
    ('REQ_UNABLE_TO_CONTACT_SUPPLIER', NULL),
    ('REQ_PENDING', NULL),
    ('REQ_LOCAL_REVIEW', NULL),
    ('REQ_BLANK_FORM_REVIEW', NULL),
    ('REQ_DUPLICATE_REVIEW', NULL),
    ('REQ_ERROR', NULL),
    ('REQ_OVER_LIMIT', NULL),
    ('SLNP_REQ_IDLE', NULL),
    ('SLNP_REQ_ABORTED', NULL),
    ('SLNP_REQ_ITEM_LOST', NULL),
    ('SLNP_REQ_PATRON_INVALID', NULL),
    ('REQ_EXPEXTS_TO_SUPPLY', 'ExpectToSupply'),
    ('REQ_EXPECTS_TO_SUPPLY', 'ExpectToSupply'),
    ('REQ_WILL_SUPPLY', 'WillSupply'),
    ('REQ_SHIPPED', 'Loaned'),
    -- The supplier's loan remains active during requester-side receipt and return.
    ('REQ_BORROWING_LIBRARY_RECEIVED', 'Loaned'),
    ('REQ_AWAITING_RETURN_SHIPPING', 'Loaned'),
    ('REQ_CHECKED_IN', 'Loaned'),
    ('REQ_SHIPPED_TO_SUPPLIER', 'Loaned'),
    ('REQ_BORROWER_RETURNED', 'Loaned'),
    ('SLNP_REQ_SHIPPED', 'Loaned'),
    ('SLNP_REQ_CHECKED_IN', 'Loaned'),
    ('SLNP_REQ_AWAITING_RETURN_SHIPPING', 'Loaned'),
    ('REQ_UNFILLED', 'Unfilled'),
    ('REQ_END_OF_ROTA_REVIEWED', 'Unfilled'),
    ('REQ_CANCELLED_WITH_SUPPLIER', 'Cancelled'),
    ('REQ_OVERDUE', 'Overdue'),
    ('REQ_RECALLED', 'Recalled'),
    -- Preserve values already stored as ISO 18626 statuses.
    ('REQUESTRECEIVED', 'RequestReceived'),
    ('EXPECTTOSUPPLY', 'ExpectToSupply'),
    ('WILLSUPPLY', 'WillSupply'),
    ('LOANED', 'Loaned'),
    ('OVERDUE', 'Overdue'),
    ('RECALLED', 'Recalled'),
    ('RETRYPOSSIBLE', 'RetryPossible'),
    ('UNFILLED', 'Unfilled'),
    ('COPYCOMPLETED', 'CopyCompleted'),
    ('LOANCOMPLETED', 'LoanCompleted'),
    ('COMPLETEDWITHOUTRETURN', 'CompletedWithoutReturn'),
    ('CANCELLED', 'Cancelled');

INSERT INTO crosslink_rota_status_map
    (source_status, service_type, iso_status)
VALUES
    ('REQ_LOANED_DIGITALLY', 'Copy', 'CopyCompleted'),
    ('REQ_LOANED_DIGITALLY', 'Loan', 'Loaned'),
    ('REQ_LOANED_DIGITALLY', 'CopyOrLoan', 'Loaned'),
    ('SLNP_REQ_DOCUMENT_AVAILABLE', 'Copy', 'CopyCompleted'),
    ('SLNP_REQ_DOCUMENT_AVAILABLE', 'Loan', 'Loaned'),
    ('SLNP_REQ_DOCUMENT_AVAILABLE', 'CopyOrLoan', 'Loaned');

-- Keep every supported borrowing state exportable if the state map changes.
DO $rota_map_coverage$
DECLARE
    missing TEXT;
BEGIN
    SELECT string_agg(
        request_state.legacy_state || ' (' || request_state.service_type || ')',
        ', ' ORDER BY request_state.legacy_state, request_state.service_type
    )
    INTO missing
    FROM crosslink_state_map AS request_state
    WHERE request_state.side = 'borrowing'
      AND NOT EXISTS (
          SELECT 1
          FROM crosslink_rota_status_map AS rota_state
          WHERE rota_state.source_status = request_state.legacy_state
            AND rota_state.service_type IN ('*', request_state.service_type)
      );

    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'Borrowing states lack rota status mappings: %', missing;
    END IF;
END
$rota_map_coverage$;

CREATE TEMP VIEW crosslink_rota_suppliers AS
SELECT
    rota.*,
    coalesce(
        CASE
            WHEN nullif(btrim(peer_authority.na_symbol), '') IS NOT NULL
             AND nullif(btrim(peer_symbol.sym_symbol), '') IS NOT NULL
             AND upper(btrim(peer_symbol.sym_symbol)) NOT LIKE 'DELETED-%'
                THEN upper(btrim(peer_authority.na_symbol)) || ':'
                    || upper(btrim(peer_symbol.sym_symbol))
        END,
        CASE
            WHEN directory_symbol.is_current_supplier
                THEN directory_symbol.supplier_symbol
        END,
        CASE
            WHEN btrim(rota.prr_directory_id_fk) ~ '^[^[:space:]:]+:[^[:space:]]+$'
             AND upper(split_part(btrim(rota.prr_directory_id_fk), ':', 2))
                    NOT LIKE 'DELETED-%'
                THEN upper(btrim(rota.prr_directory_id_fk))
        END,
        directory_symbol.supplier_symbol
    ) AS supplier_symbol
FROM patron_request_rota AS rota
LEFT JOIN patron_request AS current_request
  ON current_request.pr_id = rota.prr_patron_request_fk
LEFT JOIN symbol AS peer_symbol
  ON peer_symbol.sym_id = rota.prr_peer_symbol_fk
LEFT JOIN naming_authority AS peer_authority
  ON peer_authority.na_id = peer_symbol.sym_authority_fk
LEFT JOIN LATERAL (
    SELECT upper(btrim(authority.na_symbol)) || ':'
        || upper(btrim(symbol.sym_symbol)) AS supplier_symbol,
        coalesce(
            rota.prr_rota_position = current_request.pr_rota_position
            AND current_request.pr_is_requester IS TRUE
            AND (
                upper(btrim(authority.na_symbol)) || ':'
                    || upper(btrim(symbol.sym_symbol))
                    = nullif(upper(btrim(current_request.pr_sup_inst_symbol)), '')
                OR (
                    nullif(btrim(current_request.pr_sup_inst_symbol), '') IS NULL
                    AND symbol.sym_id = current_request.pr_resolved_sup_inst_symbol_fk
                )
            ), false
        ) AS is_current_supplier
    FROM directory_entry AS entry
    JOIN symbol
      ON symbol.sym_owner_fk = entry.de_id
    JOIN naming_authority AS authority
      ON authority.na_id = symbol.sym_authority_fk
    WHERE (
          entry.de_id = rota.prr_directory_id_fk
          OR (
              rota.prr_rota_position = current_request.pr_rota_position
              AND current_request.pr_is_requester IS TRUE
              AND position(':' IN rota.prr_directory_id_fk) > 0
              AND EXISTS (
                  SELECT 1
                  FROM symbol AS reference_symbol
                  JOIN naming_authority AS reference_authority
                    ON reference_authority.na_id = reference_symbol.sym_authority_fk
                  WHERE reference_symbol.sym_owner_fk = entry.de_id
                    AND upper(btrim(reference_authority.na_symbol)) || ':'
                        || upper(btrim(reference_symbol.sym_symbol))
                        = upper(btrim(rota.prr_directory_id_fk))
              )
          )
      )
      AND nullif(btrim(authority.na_symbol), '') IS NOT NULL
      AND nullif(btrim(symbol.sym_symbol), '') IS NOT NULL
      AND upper(btrim(symbol.sym_symbol)) NOT LIKE 'DELETED-%'
      AND NOT EXISTS (
          SELECT 1
          FROM directory_entry_tag
          JOIN tag ON tag.id = directory_entry_tag.tag_id
          WHERE directory_entry_tag.directory_entry_tags_id = entry.de_id
            AND lower(btrim(tag.norm_value)) = 'deleted'
      )
    ORDER BY is_current_supplier DESC,
             symbol.sym_priority NULLS LAST,
             upper(btrim(authority.na_symbol)),
             upper(btrim(symbol.sym_symbol)),
             symbol.sym_id
    LIMIT 1
) AS directory_symbol ON true;

CREATE TEMP VIEW crosslink_request_ids AS
SELECT
    patron_request.pr_id AS legacy_id,
    CASE
        WHEN patron_request.pr_is_requester IS NOT TRUE
            THEN patron_request.pr_id
        ELSE coalesce(patron_request.pr_hrid, patron_request.pr_id)
    END AS import_id
FROM patron_request;

-- Gather volumes once for open lending requests. The request-level barcode
-- can be a duplicate of one of these volumes or refer to a cancelled volume.
CREATE TEMP TABLE crosslink_lending_volumes ON COMMIT DROP AS
SELECT
    patron_request.pr_id,
    jsonb_agg(jsonb_strip_nulls(jsonb_build_object(
        'id', volume.rv_id,
        'barcode', btrim(volume.rv_item_id),
        'callNumber', coalesce(volume.rv_call_number, patron_request.pr_local_call_number),
        'location', coalesce(nullif(btrim(pick_location.hll_name), ''), nullif(btrim(pick_location.hll_code), '')),
        'shelvingLocation', coalesce(nullif(btrim(pick_shelving_location.hlsl_name), ''), nullif(btrim(pick_shelving_location.hlsl_code), '')),
        -- ReShare can store the item barcode as the volume name after shipping.
        'title', coalesce(
            nullif(nullif(btrim(volume.rv_name), ''), btrim(volume.rv_item_id)),
            nullif(nullif(btrim(patron_request.pr_title), ''), btrim(volume.rv_item_id))
        ),
        'lmsRequestId', CASE
            WHEN btrim(volume.rv_item_id) = btrim(patron_request.pr_selected_item_barcode)
              OR (nullif(btrim(patron_request.pr_selected_item_barcode), '') IS NULL
                  AND volume_status.rdv_value = 'requested_from_the_ils')
            THEN patron_request.pr_external_hold_request_id
        END,
        'createdAt', to_char(
            coalesce(volume.rv_date_created, patron_request.pr_date_created),
            'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
        )
    )) ORDER BY volume.rv_date_created, volume.rv_id) FILTER (
        WHERE nullif(btrim(volume.rv_item_id), '') IS NOT NULL
          AND volume_status.rdv_value IS DISTINCT FROM 'ils_request_cancelled'
    ) AS items,
    array_agg(btrim(volume.rv_item_id)) FILTER (
        WHERE volume_status.rdv_value = 'ils_request_cancelled'
          AND volume.rv_item_id IS NOT NULL
    ) AS cancelled_barcodes
FROM request_volume AS volume
JOIN patron_request ON patron_request.pr_id = volume.rv_patron_request_fk
LEFT JOIN refdata_value AS volume_status ON volume_status.rdv_id = volume.rv_status_fk
LEFT JOIN host_lms_location AS pick_location ON pick_location.hll_id = patron_request.pr_pick_location_fk
LEFT JOIN host_lms_shelving_loc AS pick_shelving_location
  ON pick_shelving_location.hlsl_id = patron_request.pr_pick_shelving_location_fk
WHERE patron_request.pr_is_requester IS NOT TRUE
  AND EXISTS (
      SELECT 1
      FROM state_model_status
      WHERE sms_state_model = patron_request.pr_state_model_fk
        AND sms_state = patron_request.pr_state_fk
        AND sms_is_terminal IS FALSE
  )
GROUP BY patron_request.pr_id;

-- Symphony can return a copy ID when placing a hold even if mod-rs only saves
-- the hold ID. Parse audit responses once, restricted to loans missing a barcode.
CREATE TEMP TABLE crosslink_ncip_picking_items ON COMMIT DROP AS
WITH hold_responses AS MATERIALIZED (
    SELECT pr.pr_id, btrim(pr.pr_external_hold_request_id) AS hold_id,
           audit.pa_id, audit.pa_date_created, audit.pa_response_body
    FROM patron_request AS pr
    JOIN status ON status.st_id = pr.pr_state_fk
    JOIN state_model_status
      ON state_model_status.sms_state_model = pr.pr_state_model_fk
     AND state_model_status.sms_state = pr.pr_state_fk
    JOIN refdata_value AS service_type ON service_type.rdv_id = pr.pr_service_type_fk
    LEFT JOIN crosslink_lending_volumes AS volumes ON volumes.pr_id = pr.pr_id
    JOIN protocol_audit AS audit
      ON audit.pa_patron_request = pr.pr_id
     AND audit.pa_protocol_type = 'NCIP'
    WHERE pr.pr_is_requester IS NOT TRUE
      AND status.st_code IN ('RES_NEW_AWAIT_PULL_SLIP', 'RES_AWAIT_PICKING')
      AND state_model_status.sms_is_terminal IS FALSE
      AND lower(replace(service_type.rdv_value, ' ', '')) = 'loan'
      AND volumes.items IS NULL
      AND nullif(btrim(pr.pr_selected_item_barcode), '') IS NULL
      AND nullif(btrim(pr.pr_external_hold_request_id), '') IS NOT NULL
      AND audit.pa_response_body LIKE '%RequestItemResponse%'
      AND EXISTS (
          SELECT 1 FROM app_setting
          WHERE st_key = 'host_lms_integration'
            AND lower(coalesce(
                nullif(btrim(st_value), ''),
                nullif(btrim(st_default_value), '')
            )) = 'symphony'
      )
)
SELECT DISTINCT ON (hold_responses.pr_id)
    hold_responses.pr_id,
    btrim(response.item_id) AS barcode
FROM hold_responses
CROSS JOIN LATERAL XMLTABLE(
    '/*[local-name()="NCIPMessage"]/*[local-name()="RequestItemResponse"][not(*[local-name()="Problem"])]'
    PASSING CASE WHEN xml_is_well_formed_document(hold_responses.pa_response_body)
                 THEN XMLPARSE(DOCUMENT hold_responses.pa_response_body) END
    COLUMNS
        item_id text PATH '(*[local-name()="UniqueItemId"]/*[local-name()="ItemIdentifierValue"])[1]',
        hold_id text PATH '(*[local-name()="UniqueRequestId"]/*[local-name()="RequestIdentifierValue"])[1]'
) AS response
WHERE btrim(response.hold_id) = hold_responses.hold_id
  AND nullif(btrim(response.item_id), '') IS NOT NULL
ORDER BY hold_responses.pr_id, hold_responses.pa_date_created DESC NULLS LAST, hold_responses.pa_id DESC;

CREATE UNIQUE INDEX ON crosslink_ncip_picking_items (pr_id);

CREATE TEMP VIEW crosslink_all_open_requests AS
SELECT
    patron_request.*,
    request_identity.import_id AS import_patron_request_id,
    next_request_identity.import_id AS import_next_request_id,
    previous_request_identity.import_id AS import_previous_request_id,
    status.st_code AS legacy_state,
    coalesce(patron_request.pr_needs_attention, status.st_needs_attention, false)
        AS import_needs_attention,
    state_model.sm_shortcode AS legacy_state_model,
    CASE
        WHEN patron_request.pr_is_requester IS TRUE THEN 'borrowing'
        ELSE 'lending'
    END AS import_side,
    CASE
        -- Shipping a Loan requires an attached item. Keep item lookup
        -- available when the export has no item to attach.
        WHEN crosslink_state_map.crosslink_state = 'SEARCHING'
         AND crosslink_state_map.side = 'lending'
         AND normalized_service_type.value = 'Loan'
         AND lending_items.items = '[]'::jsonb
            THEN 'ITEM_PENDING'
        ELSE crosslink_state_map.crosslink_state
    END AS import_state,
    lending_items.items AS import_lending_items,
    service_type.rdv_value AS legacy_service_type,
    normalized_service_type.value AS import_service_type,
    pickup_location.id AS import_pickup_location_id,
    service_level.rdv_value AS import_service_level,
    publication_type.rdv_value AS import_publication_type,
    coalesce(copyright_code.code, copyright_type.rdv_value) AS import_copyright_type,
    maximum_cost_currency.rdv_value AS import_maximum_cost_currency,
    cost_currency.rdv_value AS import_cost_currency,
    CASE
        WHEN patron_request.pr_is_requester IS NOT TRUE
            THEN regexp_replace(
                patron_request.pr_peer_request_identifier, '~([0-9]+|norota)$', ''
            )
        ELSE request_identity.import_id
    END AS import_requester_request_id,
    CASE
        WHEN patron_request.pr_is_requester IS NOT TRUE
            THEN patron_request.pr_id
        ELSE patron_request.pr_peer_request_identifier
    END AS import_supplier_request_id,
    CASE
        WHEN patron_request.pr_is_requester IS TRUE
            THEN coalesce(
                nullif(upper(btrim(patron_request.pr_sup_inst_symbol)), ''),
                :'broker'
            )
        ELSE patron_request.pr_sup_inst_symbol
    END AS import_supplying_agency_symbol,
    -- mod-rs rarely sets pr_sup_inst_symbol on standard borrowing requests; the
    -- current lender is the resolved supplier, or else the selected rota entry.
    CASE
        WHEN patron_request.pr_is_requester IS TRUE
            THEN coalesce(
                nullif(upper(btrim(patron_request.pr_sup_inst_symbol)), ''),
                upper(btrim(resolved_authority.na_symbol)) || ':'
                    || upper(btrim(resolved_symbol.sym_symbol)),
                (
                    SELECT rota.supplier_symbol
                    FROM crosslink_rota_suppliers AS rota
                    WHERE rota.prr_patron_request_fk = patron_request.pr_id
                      AND rota.prr_rota_position = patron_request.pr_rota_position
                    LIMIT 1
                )
            )
        ELSE patron_request.pr_sup_inst_symbol
    END AS import_supplier_symbol,
    patron_email.addresses AS import_patron_addresses,
    patron_email.rejected AS import_rejected_patron_emails
FROM patron_request
JOIN crosslink_request_ids AS request_identity
  ON request_identity.legacy_id = patron_request.pr_id
LEFT JOIN crosslink_request_ids AS next_request_identity
  ON next_request_identity.legacy_id = patron_request.pr_succeeded_by_fk
LEFT JOIN crosslink_request_ids AS previous_request_identity
  ON previous_request_identity.legacy_id = patron_request.pr_preceded_by_fk
JOIN status
  ON status.st_id = patron_request.pr_state_fk
JOIN state_model
  ON state_model.sm_id = patron_request.pr_state_model_fk
JOIN state_model_status
  ON state_model_status.sms_state_model = patron_request.pr_state_model_fk
 AND state_model_status.sms_state = patron_request.pr_state_fk
LEFT JOIN crosslink_lending_volumes AS lending_volumes
  ON lending_volumes.pr_id = patron_request.pr_id
LEFT JOIN crosslink_ncip_picking_items AS ncip_item ON ncip_item.pr_id = patron_request.pr_id
LEFT JOIN host_lms_location AS pick_location ON pick_location.hll_id = patron_request.pr_pick_location_fk
LEFT JOIN host_lms_shelving_loc AS pick_shelving_location
  ON pick_shelving_location.hlsl_id = patron_request.pr_pick_shelving_location_fk
CROSS JOIN LATERAL (
    VALUES (coalesce(ncip_item.barcode, patron_request.pr_selected_item_barcode))
) AS fallback(barcode)
LEFT JOIN LATERAL (
    SELECT coalesce(
        lending_volumes.items,
        CASE
            WHEN nullif(btrim(fallback.barcode), '') IS NOT NULL
             AND (btrim(fallback.barcode) = ANY(lending_volumes.cancelled_barcodes)) IS NOT TRUE
            THEN jsonb_build_array(jsonb_strip_nulls(jsonb_build_object(
                'id', patron_request.pr_id || ':selected-item',
                'barcode', fallback.barcode,
                'callNumber', patron_request.pr_local_call_number,
                'location', coalesce(nullif(btrim(pick_location.hll_name), ''), nullif(btrim(pick_location.hll_code), '')),
                'shelvingLocation', coalesce(nullif(btrim(pick_shelving_location.hlsl_name), ''), nullif(btrim(pick_shelving_location.hlsl_code), '')),
                'title', nullif(nullif(btrim(patron_request.pr_title), ''), btrim(fallback.barcode)),
                'lmsRequestId', patron_request.pr_external_hold_request_id,
                'createdAt', to_char(
                    patron_request.pr_date_created,
                    'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                )
            )))
        END,
        '[]'::jsonb
    ) AS items
    WHERE patron_request.pr_is_requester IS NOT TRUE
) AS lending_items ON true
LEFT JOIN refdata_value AS service_type
  ON service_type.rdv_id = patron_request.pr_service_type_fk
LEFT JOIN LATERAL (
    SELECT CASE lower(replace(service_type.rdv_value, ' ', ''))
        WHEN 'loan' THEN 'Loan'
        WHEN 'copy' THEN 'Copy'
        WHEN 'copyorloan' THEN 'CopyOrLoan'
    END AS value
) AS normalized_service_type ON true
LEFT JOIN crosslink_state_map
  ON crosslink_state_map.legacy_state = status.st_code
 AND crosslink_state_map.side = CASE
        WHEN patron_request.pr_is_requester IS TRUE THEN 'borrowing'
        ELSE 'lending'
     END
 AND crosslink_state_map.service_type IN ('*', normalized_service_type.value)
LEFT JOIN refdata_value AS service_level
  ON service_level.rdv_id = patron_request.pr_service_level_fk
LEFT JOIN refdata_value AS publication_type
  ON publication_type.rdv_id = patron_request.pr_pub_type_fk
LEFT JOIN refdata_value AS copyright_type
  ON copyright_type.rdv_id = patron_request.pr_copyright_type_fk
LEFT JOIN crosslink_copyright_compliance AS copyright_code
  ON lower(copyright_code.code) = lower(copyright_type.rdv_value)
LEFT JOIN refdata_value AS maximum_cost_currency
  ON maximum_cost_currency.rdv_id = patron_request.pr_maximum_costs_code_fk
LEFT JOIN refdata_value AS cost_currency
  ON cost_currency.rdv_id = patron_request.pr_cost_currency_fk
LEFT JOIN symbol AS resolved_symbol
  ON resolved_symbol.sym_id = patron_request.pr_resolved_sup_inst_symbol_fk
LEFT JOIN naming_authority AS resolved_authority
  ON resolved_authority.na_id = resolved_symbol.sym_authority_fk
-- The same entries the directory export emits for the requester: the
-- institution itself and its direct branches.
LEFT JOIN LATERAL (
    SELECT pickup.de_id AS id
    FROM directory_entry AS pickup
    WHERE patron_request.pr_is_requester IS TRUE
      AND pickup.de_id = patron_request.pr_resolved_pickup_location_fk
      AND NOT EXISTS (
          SELECT 1
          FROM directory_entry_tag
          JOIN tag ON tag.id = directory_entry_tag.tag_id
          WHERE directory_entry_tag.directory_entry_tags_id = pickup.de_id
            AND lower(btrim(tag.norm_value)) = 'deleted'
      )
      AND EXISTS (
          SELECT 1
          FROM symbol AS requester_symbol
          JOIN naming_authority AS requester_authority
            ON requester_authority.na_id = requester_symbol.sym_authority_fk
          WHERE requester_authority.na_symbol || ':' || requester_symbol.sym_symbol
                = patron_request.pr_req_inst_symbol
            AND requester_symbol.sym_owner_fk IN (pickup.de_id, pickup.de_parent)
      )
) AS pickup_location ON true
-- pr_patron_email can hold a comma- or semicolon-separated list and
-- placeholders such as "none"; each part that looks like an address becomes
-- an ISO18626 Email address.
LEFT JOIN LATERAL (
    SELECT
        jsonb_agg(jsonb_build_object('electronicAddress', jsonb_build_object(
            'electronicAddressType', jsonb_build_object('#text', 'Email'),
            'electronicAddressData', part.email
        )) ORDER BY part.ordinality) FILTER (WHERE part.valid) AS addresses,
        string_agg(part.email, ', ' ORDER BY part.ordinality)
            FILTER (WHERE NOT part.valid) AS rejected
    FROM (
        SELECT
            split.ordinality,
            btrim(split.value) AS email,
            btrim(split.value) ~ '^[^@[:space:]]+@[^@[:space:]]+\.[^@[:space:]]+$' AS valid
        FROM regexp_split_to_table(patron_request.pr_patron_email, '[,;]')
            WITH ORDINALITY AS split(value, ordinality)
        WHERE patron_request.pr_is_requester IS TRUE
          AND btrim(split.value) <> ''
    ) AS part
) AS patron_email ON true
WHERE state_model_status.sms_is_terminal IS FALSE;

-- Requests without a supported service type cannot be imported; skip them.
CREATE TEMP VIEW crosslink_open_requests AS
SELECT *
FROM crosslink_all_open_requests
WHERE import_service_type IS NOT NULL;

DO $skipped$
DECLARE
    skipped TEXT;
BEGIN
    SELECT string_agg(
        'request ' || pr_id || ': unsupported or missing service type ('
            || coalesce(legacy_service_type, 'missing') || ')',
        E'\n' ORDER BY pr_id
    )
    INTO skipped
    FROM crosslink_all_open_requests
    WHERE import_service_type IS NULL;

    IF skipped IS NOT NULL THEN
        RAISE NOTICE E'Skipping open patron requests:\n%', skipped;
    END IF;
END
$skipped$;

DO $pickup_omitted$
DECLARE
    omitted TEXT;
BEGIN
    SELECT string_agg(
        'request ' || pr_id || ': pickup location ' || pr_resolved_pickup_location_fk
            || ' is not the requester or one of its branches',
        E'\n' ORDER BY pr_id
    )
    INTO omitted
    FROM crosslink_open_requests
    WHERE import_side = 'borrowing'
      AND pr_resolved_pickup_location_fk IS NOT NULL
      AND import_pickup_location_id IS NULL;

    IF omitted IS NOT NULL THEN
        RAISE NOTICE E'Omitting pickup locations:\n%', omitted;
    END IF;
END
$pickup_omitted$;

DO $patron_email_omitted$
DECLARE
    omitted TEXT;
BEGIN
    SELECT string_agg(
        'request ' || pr_id || ': ' || import_rejected_patron_emails,
        E'\n' ORDER BY pr_id
    )
    INTO omitted
    FROM crosslink_open_requests
    WHERE import_rejected_patron_emails IS NOT NULL;

    IF omitted IS NOT NULL THEN
        RAISE NOTICE E'Omitting patron email values that are not addresses:\n%', omitted;
    END IF;
END
$patron_email_omitted$;

DO $preflight$
DECLARE
    problems TEXT;
BEGIN
    SELECT string_agg(problem, E'\n' ORDER BY problem)
    INTO problems
    FROM (
        SELECT DISTINCT
            'unmapped open state/service type: ' || legacy_state || ' ('
                || import_side || ', '
                || coalesce(import_service_type, 'missing') || ')' AS problem
        FROM crosslink_open_requests
        WHERE import_state IS NULL

        UNION ALL

        SELECT DISTINCT
            'request ' || request.pr_id || ', rota ' || rota.prr_id
                || ': unmapped rota status '
                || coalesce(rota_status.st_code, '<null>')
        FROM crosslink_open_requests AS request
        JOIN crosslink_rota_suppliers AS rota
          ON rota.prr_patron_request_fk = request.pr_id
        JOIN status AS rota_status
          ON rota_status.st_id = rota.prr_state_fk
        LEFT JOIN crosslink_rota_status_map AS mapped_status
          ON mapped_status.source_status = upper(rota_status.st_code)
         AND mapped_status.service_type IN ('*', request.import_service_type)
        WHERE request.import_side = 'borrowing'
          AND mapped_status.source_status IS NULL

        UNION ALL

        SELECT 'request ' || request.pr_id || ', rota ' || rota.prr_id
            || ': missing supplier symbol (peer symbol and directory reference '
            || coalesce(rota.prr_directory_id_fk, '<missing>') || ')'
        FROM crosslink_open_requests AS request
        JOIN crosslink_rota_suppliers AS rota
          ON rota.prr_patron_request_fk = request.pr_id
        WHERE request.import_side = 'borrowing'
          AND rota.supplier_symbol IS NULL

        UNION ALL

        SELECT 'request ' || pr_id || ': missing creation or update timestamp'
        FROM crosslink_open_requests
        WHERE pr_date_created IS NULL OR pr_last_updated IS NULL

        UNION ALL

        SELECT 'request ' || pr_id || ': missing canonical requester symbol'
        FROM crosslink_open_requests
        WHERE nullif(btrim(pr_req_inst_symbol), '') IS NULL
           OR pr_req_inst_symbol <> btrim(pr_req_inst_symbol)
           OR position(':' IN pr_req_inst_symbol) <= 1
           OR split_part(pr_req_inst_symbol, ':', 1)
                <> btrim(split_part(pr_req_inst_symbol, ':', 1))
           OR nullif(btrim(regexp_replace(
                pr_req_inst_symbol, '^[^:]+:', ''
           )), '') IS NULL
           OR regexp_replace(pr_req_inst_symbol, '^[^:]+:', '')
                <> btrim(regexp_replace(
                    pr_req_inst_symbol, '^[^:]+:', ''
                ))

        UNION ALL

        SELECT 'request ' || pr_id || ': missing canonical supplier symbol'
        FROM crosslink_open_requests
        WHERE import_side = 'lending'
          AND (nullif(btrim(pr_sup_inst_symbol), '') IS NULL
               OR pr_sup_inst_symbol <> btrim(pr_sup_inst_symbol)
               OR position(':' IN pr_sup_inst_symbol) <= 1
               OR split_part(pr_sup_inst_symbol, ':', 1)
                    <> btrim(split_part(pr_sup_inst_symbol, ':', 1))
               OR nullif(btrim(regexp_replace(
                    pr_sup_inst_symbol, '^[^:]+:', ''
               )), '') IS NULL
               OR regexp_replace(pr_sup_inst_symbol, '^[^:]+:', '')
                    <> btrim(regexp_replace(
                        pr_sup_inst_symbol, '^[^:]+:', ''
                    )))


        UNION ALL

        SELECT 'request ' || pr_id || ': missing requester request ID'
        FROM crosslink_open_requests
        WHERE nullif(btrim(import_requester_request_id), '') IS NULL

        UNION ALL

        SELECT 'request ' || pr_id || ': HRID ' || pr_hrid
            || ' must be ASCII letters and digits, or a prefix of up to 16 ASCII letters, digits, "/", ":" or "-" followed by a hyphen and digits'
        FROM crosslink_open_requests
        WHERE import_side = 'borrowing'
          AND pr_hrid !~ '^([A-Za-z0-9]+|[A-Za-z0-9/:-]{1,16}-[0-9]+)$'
    ) AS validation;

    IF problems IS NOT NULL THEN
        RAISE EXCEPTION E'CrossLink patron-request export preflight failed:\n%', problems;
    END IF;
END
$preflight$;

CREATE TEMP TABLE crosslink_request_records ON COMMIT DROP AS
WITH request_payloads AS (
    SELECT
        request.*,
        jsonb_strip_nulls(jsonb_build_object(
            'header', jsonb_strip_nulls(jsonb_build_object(
                'requestingAgencyId', jsonb_build_object(
                    'agencyIdType', jsonb_build_object(
                        '#text', split_part(request.pr_req_inst_symbol, ':', 1)
                    ),
                    'agencyIdValue', regexp_replace(
                        request.pr_req_inst_symbol, '^[^:]+:', ''
                    )
                ),
                'supplyingAgencyId', jsonb_build_object(
                    'agencyIdType', jsonb_build_object(
                        '#text', split_part(
                            request.import_supplying_agency_symbol, ':', 1
                        )
                    ),
                    'agencyIdValue', regexp_replace(
                        request.import_supplying_agency_symbol, '^[^:]+:', ''
                    )
                ),
                'multipleItemRequestId', request.pr_id,
                'timestamp', to_char(
                    request.pr_date_created,
                    'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                ),
                'requestingAgencyRequestId', request.import_requester_request_id,
                'supplyingAgencyRequestId', request.import_supplier_request_id
            )),
            'bibliographicInfo', jsonb_strip_nulls(jsonb_build_object(
                'supplierUniqueRecordId', request.pr_supplier_unique_record_id,
                'title', request.pr_title,
                'author', request.pr_author,
                'subtitle', request.pr_sub_title,
                'seriesTitle', request.pr_stitle,
                'edition', request.pr_edition,
                'titleOfComponent', request.pr_title_of_component,
                'authorOfComponent', request.pr_author_of_component,
                'volume', request.pr_volume,
                'issue', request.pr_issue,
                'pagesRequested', request.pr_pages_requested,
                'estimatedNoPages', request.pr_num_pages,
                'sponsor', request.pr_sponsor,
                'informationSource', request.pr_information_source,
                'bibliographicItemId',
                    CASE WHEN nullif(btrim(request.pr_isbn), '') IS NOT NULL
                        THEN jsonb_build_array(jsonb_build_object(
                            'bibliographicItemIdentifierCode',
                                jsonb_build_object('#text', 'ISBN'),
                            'bibliographicItemIdentifier', request.pr_isbn
                        )) ELSE '[]'::jsonb END
                    ||
                    CASE WHEN nullif(btrim(request.pr_issn), '') IS NOT NULL
                        THEN jsonb_build_array(jsonb_build_object(
                            'bibliographicItemIdentifierCode',
                                jsonb_build_object('#text', 'ISSN'),
                            'bibliographicItemIdentifier', request.pr_issn
                        )) ELSE '[]'::jsonb END
            )),
            'publicationInfo', jsonb_strip_nulls(jsonb_build_object(
                'publisher', request.pr_publisher,
                'publicationType', CASE
                    WHEN request.import_publication_type IS NULL THEN NULL
                    ELSE jsonb_build_object(
                        '#text', request.import_publication_type
                    )
                END,
                'publicationDate', request.pr_pub_date,
                'placeOfPublication', request.pr_place_of_pub
            )),
            'serviceInfo', jsonb_strip_nulls(jsonb_build_object(
                'serviceType', request.import_service_type,
                'serviceLevel', CASE
                    WHEN request.import_service_level IS NULL THEN NULL
                    ELSE jsonb_build_object('#text', request.import_service_level)
                END,
                'copyrightCompliance', CASE
                    WHEN request.import_copyright_type IS NULL THEN NULL
                    ELSE jsonb_build_object('#text', request.import_copyright_type)
                END,
                'anyEdition', 'Y',
                'note', request.pr_patron_note
            )),
            'requestedDeliveryInfo', CASE
                WHEN request.import_side = 'lending'
                 AND nullif(btrim(request.pr_pref_service_point), '') IS NOT NULL
                THEN jsonb_build_array(jsonb_build_object(
                    'address', jsonb_build_object(
                        'physicalAddress', jsonb_build_object('line1', btrim(request.pr_pref_service_point))
                    )
                ))
            END,
            'patronInfo', jsonb_strip_nulls(jsonb_build_object(
                'patronId', request.pr_patron_identifier,
                'surname', request.pr_patron_surname,
                'givenName', request.pr_patron_name,
                'patronType', CASE
                    WHEN request.pr_patron_type IS NULL THEN NULL
                    ELSE jsonb_build_object('#text', request.pr_patron_type)
                END,
                'sendToPatron', CASE
                    WHEN request.pr_send_to_patron IS TRUE THEN 'Y'
                    WHEN request.pr_send_to_patron IS FALSE THEN 'N'
                END,
                'address', request.import_patron_addresses
            )),
            'billingInfo', jsonb_strip_nulls(jsonb_build_object(
                'maximumCosts', CASE
                    WHEN request.pr_maximum_costs_value IS NULL
                      OR request.import_maximum_cost_currency IS NULL THEN NULL
                    ELSE jsonb_build_object(
                        'currencyCode', jsonb_build_object(
                            '#text', request.import_maximum_cost_currency
                        ),
                        'monetaryValue', request.pr_maximum_costs_value
                    )
                END
            ))
        )) AS ill_request
    FROM crosslink_open_requests AS request
),
request_bundles AS (
    SELECT
        request.import_patron_request_id AS pr_id,
        jsonb_strip_nulls(jsonb_build_object(
            'patronRequest', jsonb_strip_nulls(jsonb_build_object(
                'id', request.import_patron_request_id,
                'createdAt', to_char(
                    request.pr_date_created,
                    'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                ),
                'updatedAt', to_char(
                    request.pr_last_updated,
                    'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                ),
                'illRequest', request.ill_request,
                'illResponse', CASE
                    WHEN request.pr_parsed_due_date_rs IS NOT NULL
                     AND request.import_state IN (
                         'SHIPPED', 'RECEIVED', 'OVERDUE',
                         'SHIPPED_RETURNED', 'SHIPPED_RETURN'
                     )
                    THEN jsonb_build_object('statusInfo', jsonb_build_object(
                        'status', CASE request.import_state
                            WHEN 'OVERDUE' THEN 'Overdue'
                            ELSE 'Loaned'
                        END,
                        'lastChange', to_char(
                            request.pr_last_updated,
                            'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'
                        ),
                        'dueDate', to_char(
                            request.pr_parsed_due_date_rs,
                            'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'
                        )
                    ))
                END,
                'state', request.import_state,
                'stateModel', 'default',
                'side', request.import_side,
                'tenant', CASE WHEN request.import_side = 'borrowing' THEN :'tenant' END,
                'requesterPickupLocationId', request.import_pickup_location_id,
                'patron', request.pr_patron_identifier,
                'requesterSymbol', request.pr_req_inst_symbol,
                'supplierSymbol', request.import_supplier_symbol,
                'requesterRequestId', request.import_requester_request_id,
                'needsAttention', request.import_needs_attention,
                'internalNote', request.pr_local_note,
                'nextReqId', request.import_next_request_id,
                'prevReqId', request.import_previous_request_id
            )),
            -- Borrowing items follow CrossLink's requester convention: barcode is
            -- the temporary item in the requester LMS (used for NCIP) and itemId
            -- is the supplier's barcode.
            'items', CASE
                WHEN request.import_side = 'borrowing' THEN coalesce(
                    (
                        SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object(
                            'id', volume.rv_id,
                            'barcode', coalesce(
                                nullif(btrim(volume.rv_temporary_item_barcode), ''),
                                request.import_patron_request_id
                            ),
                            'callNumber', coalesce(
                                volume.rv_call_number, request.pr_local_call_number
                            ),
                            'title', coalesce(volume.rv_name, request.pr_title),
                            'itemId', nullif(btrim(volume.rv_item_id), ''),
                            'lmsRequestId', request.pr_external_hold_request_id,
                            'createdAt', to_char(
                                coalesce(volume.rv_date_created, request.pr_date_created),
                                'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                            )
                        )) ORDER BY volume.rv_date_created, volume.rv_id)
                        FROM request_volume AS volume
                        WHERE volume.rv_patron_request_fk = request.pr_id
                    ),
                    CASE
                        WHEN nullif(btrim(request.pr_selected_item_barcode), '') IS NULL
                            THEN '[]'::jsonb
                        ELSE jsonb_build_array(jsonb_strip_nulls(jsonb_build_object(
                            'id', request.pr_id || ':selected-item',
                            'barcode', request.import_patron_request_id,
                            'callNumber', request.pr_local_call_number,
                            'title', request.pr_title,
                            'itemId', request.pr_selected_item_barcode,
                            'lmsRequestId', request.pr_external_hold_request_id,
                            'createdAt', to_char(
                                request.pr_date_created,
                                'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                            )
                        )))
                    END
                )
                ELSE request.import_lending_items
            END,
            'notifications', coalesce((
                SELECT jsonb_agg(notification.record ORDER BY notification.created_at)
                FROM (
                    SELECT
                        coalesce(note.prn_timestamp, note.prn_date_created)
                            AS created_at,
                        jsonb_strip_nulls(jsonb_build_object(
                            'id', note.prn_id,
                            'fromSymbol', CASE
                                WHEN note.prn_is_sender IS TRUE
                                    THEN counterpart.local_symbol
                                ELSE coalesce(note.prn_sender_symbol, counterpart.symbol)
                            END,
                            'toSymbol', CASE
                                WHEN note.prn_is_sender IS TRUE THEN counterpart.symbol
                                ELSE counterpart.local_symbol
                            END,
                            'direction', CASE
                                WHEN note.prn_is_sender IS TRUE THEN 'sent'
                                ELSE 'received'
                            END,
                            'kind', 'note',
                            'note', coalesce(
                                note.prn_message_content,
                                note.prn_action_data,
                                note.prn_action_status,
                                note.prn_attached_action
                            ),
                            'receipt', CASE upper(note.prn_message_status)
                                WHEN 'ACCEPTED' THEN 'ACCEPTED'
                                WHEN 'REJECTED' THEN 'REJECTED'
                                WHEN 'SEEN' THEN 'SEEN'
                                WHEN 'SENT' THEN 'SENT'
                                WHEN 'FAILED_TO_SEND' THEN 'FAILED_TO_SEND'
                            END,
                            'createdAt', to_char(
                                coalesce(note.prn_timestamp, note.prn_date_created),
                                'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                            ),
                            'acknowledgedAt', CASE
                                WHEN note.prn_seen IS TRUE THEN to_char(
                                    note.prn_last_updated,
                                    'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                                )
                            END
                        )) AS record
                    FROM patron_request_notification AS note
                    CROSS JOIN LATERAL (
                        SELECT CASE
                            WHEN request.import_side = 'borrowing'
                                THEN request.import_supplier_symbol
                            ELSE request.pr_req_inst_symbol
                        END AS symbol,
                        CASE
                            WHEN request.import_side = 'borrowing'
                                THEN request.pr_req_inst_symbol
                            ELSE request.import_supplier_symbol
                        END AS local_symbol
                    ) AS counterpart
                    WHERE note.prn_patron_request_fk = request.pr_id
                      AND coalesce(note.prn_timestamp, note.prn_date_created)
                          IS NOT NULL
                      AND (
                          (note.prn_is_sender IS TRUE
                           AND nullif(btrim(counterpart.symbol), '') IS NOT NULL)
                          OR
                          (note.prn_is_sender IS NOT TRUE
                           AND nullif(btrim(coalesce(
                               note.prn_sender_symbol,
                               counterpart.symbol
                           )), '') IS NOT NULL)
                      )

                    UNION ALL

                    SELECT
                        condition.prlc_date_created AS created_at,
                        jsonb_strip_nulls(jsonb_build_object(
                            'id', condition.prlc_id,
                            'fromSymbol', CASE
                                WHEN request.import_side = 'borrowing'
                                    THEN coalesce(
                                        condition.prlc_sup_inst_symbol,
                                        request.import_supplier_symbol
                                    )
                                ELSE request.import_supplier_symbol
                            END,
                            'toSymbol', request.pr_req_inst_symbol,
                            'direction', CASE
                                WHEN request.import_side = 'borrowing'
                                    THEN 'received'
                                ELSE 'sent'
                            END,
                            'kind', 'condition',
                            'note', condition.prlc_note,
                            'cost', condition.prlc_cost,
                            'currency', condition_currency.rdv_value,
                            'code', condition.prlc_code,
                            'createdAt', to_char(
                                condition.prlc_date_created,
                                'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                            )
                        )) AS record
                    FROM patron_request_loan_condition AS condition
                    LEFT JOIN refdata_value AS condition_currency
                      ON condition_currency.rdv_id = condition.prlc_cost_currency_fk
                    WHERE condition.prlc_patron_request_fk = request.pr_id
                      AND condition.prlc_date_created IS NOT NULL
                      AND nullif(btrim(CASE
                          WHEN request.import_side = 'borrowing'
                              THEN coalesce(
                                  condition.prlc_sup_inst_symbol,
                                  request.import_supplier_symbol
                              )
                          ELSE request.import_supplier_symbol
                      END), '') IS NOT NULL
                ) AS notification
            ), '[]'::jsonb),
            'illTransaction', CASE
                WHEN request.import_side <> 'borrowing' THEN NULL
                ELSE jsonb_strip_nulls(jsonb_build_object(
                    'id', request.pr_id,
                    'timestamp', to_char(
                        request.pr_date_created,
                        'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'
                    ),
                    'requesterSymbol', request.pr_req_inst_symbol,
                    'supplierSymbol', request.import_supplier_symbol,
                    'requesterRequestID', request.import_requester_request_id,
                    'supplierRequestID', request.pr_peer_request_identifier,
                    'illTransactionData', jsonb_strip_nulls(jsonb_build_object(
                        'bibliographicInfo', request.ill_request -> 'bibliographicInfo',
                        'publicationInfo', request.ill_request -> 'publicationInfo',
                        'serviceInfo', request.ill_request -> 'serviceInfo',
                        'patronInfo', request.ill_request -> 'patronInfo',
                        'billingInfo', request.ill_request -> 'billingInfo'
                    ))
                ))
            END,
            'locatedSuppliers', CASE
                WHEN request.import_side <> 'borrowing' THEN '[]'::jsonb
                ELSE coalesce((
                    SELECT jsonb_agg(
                        jsonb_strip_nulls(jsonb_build_object(
                            'id', rota.prr_id,
                            'supplierSymbol', rota.supplier_symbol,
                            'ordinal', rota.prr_rota_position::integer,
                            'supplierStatus', CASE
                                WHEN request.pr_rota_position IS NULL
                                  OR rota.prr_rota_position > request.pr_rota_position
                                    THEN 'new'
                                WHEN rota.prr_rota_position = request.pr_rota_position
                                    THEN 'selected'
                                ELSE 'skipped'
                            END,
                            'lastStatus', mapped_status.iso_status,
                            'localID', rota.prr_system_identifier,
                            'lastReason', rota.prr_note,
                            'supplierRequestID', CASE
                                WHEN rota.prr_rota_position = request.pr_rota_position
                                    THEN request.pr_peer_request_identifier
                            END,
                            'localSupplier',
                                rota.supplier_symbol = :'owner'
                        )) ORDER BY rota.prr_rota_position
                    )
                    FROM crosslink_rota_suppliers AS rota
                    LEFT JOIN status AS rota_status
                      ON rota_status.st_id = rota.prr_state_fk
                    LEFT JOIN crosslink_rota_status_map AS mapped_status
                      ON mapped_status.source_status = upper(rota_status.st_code)
                     AND mapped_status.service_type IN ('*', request.import_service_type)
                    WHERE rota.prr_patron_request_fk = request.pr_id
                ), '[]'::jsonb)
            END
        )) AS bundle
    FROM request_payloads AS request
)
SELECT
    request_bundles.pr_id,
    jsonb_build_object(
        'type', 'patronRequest',
        'owner', :'owner',
        'data', request_bundles.bundle
    ) AS record
FROM request_bundles;

-- Keep this boundary in sync with broker/import/service.maxImportRecordBytes.
DO $record_size_preflight$
DECLARE
    problems TEXT;
BEGIN
    SELECT string_agg(
        pr_id || ' (' || octet_length(record::text) || ' bytes)',
        E'\n' ORDER BY pr_id
    )
    INTO problems
    FROM crosslink_request_records
    WHERE octet_length(record::text) > 1048576;

    IF problems IS NOT NULL THEN
        RAISE EXCEPTION
            E'CrossLink patron-request export records exceed the 1048576-byte import limit:\n%',
            problems;
    END IF;
END
$record_size_preflight$;

SELECT record::text
FROM crosslink_request_records
ORDER BY pr_id;

ROLLBACK;
