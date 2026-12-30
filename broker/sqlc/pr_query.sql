-- name: GetPatronRequestById :one
SELECT sqlc.embed(patron_request)
FROM patron_request
WHERE id = $1
  AND id <> '00000000-0000-0000-0000-000000000002'
LIMIT 1;

-- name: GetPatronRequestSearchView :one
SELECT sqlc.embed(patron_request_search_view)
FROM patron_request_search_view
WHERE id = $1
  AND id <> '00000000-0000-0000-0000-000000000002'
LIMIT 1;

-- name: GetPatronRequestByIdForUpdate :one
SELECT sqlc.embed(patron_request)
FROM patron_request
WHERE id = $1
  AND id <> '00000000-0000-0000-0000-000000000002'
    FOR UPDATE
    LIMIT 1;

-- name: ListPatronRequests :many
SELECT sqlc.embed(patron_request_search_view), COUNT(*) OVER () as full_count
FROM patron_request_search_view
WHERE ill_request IS NOT NULL
ORDER BY created_at
LIMIT $1 OFFSET $2;

-- name: ListPatronRequestArchiveCandidates :many
-- Two base arguments keep CQL placeholders starting at $3. Cursor contains a
-- zone-free created_at timestamp and ID. CQL sorting is intentionally ignored
-- so concurrent deletions and skipped records cannot move the scan backwards.
SELECT id, created_at, state, updated_at
FROM patron_request_search_view
WHERE ill_request IS NOT NULL
  AND (sqlc.arg(cursor)::text[] IS NULL OR (created_at, id) >
       ((sqlc.arg(cursor)::text[])[1]::timestamp, (sqlc.arg(cursor)::text[])[2]))
ORDER BY created_at, id
LIMIT $1;

-- name: ListOverdueBatchCandidates :many
SELECT id, side, state, ill_request
FROM patron_request_search_view
WHERE ill_request IS NOT NULL AND id > sqlc.arg(after_id)
ORDER BY id
LIMIT $1;

-- name: GetPatronRequestsFacets :many
-- TEMPLATE: 'requester_symbol' (value) and 'requester_name' (label) are placeholder
-- column names. This query is not meant to be called directly; use
-- GetPatronRequestsFacetsCql in prcql.go, which substitutes both columns with the
-- validated facet field's symbol/name columns at runtime.
SELECT requester_symbol AS value, requester_name AS label, COUNT(*) AS count
FROM patron_request_search_view
WHERE ill_request IS NOT NULL
GROUP BY 1, 2
ORDER BY count DESC, value ASC
LIMIT $1 OFFSET $2;

-- name: UpdatePatronRequest :one
-- internal_note ($20) is a pass-through to keep PatronRequest <-> UpdatePatronRequestParams
-- convertible; edits go through UpdatePatronRequestInternalNote.
-- items ($15) is likewise a pass-through: it is intentionally ignored (COALESCE always keeps
-- the stored value, since items is NOT NULL) so this generic update can never clobber the
-- item cache maintained by trigger_update_patron_request_items. Do not set PatronRequest.Items
-- before calling this query; items are only ever written by that trigger.
UPDATE patron_request
SET ill_request         = $3,
    state               = $4,
    side                = $5,
    patron              = $6,
    requester_symbol    = $7,
    supplier_symbol     = $8,
    tenant              = $9,
    requester_req_id    = $10,
    needs_attention     = $11,
    last_action         = $12,
    last_action_outcome = $13,
    last_action_result  = $14,
    items               = COALESCE(items, $15),
    language            = $16,
    terminal_state      = $17,
    updated_at          = now(),
    ill_response        = $19,
    internal_note       = $20,
    next_req_id         = $21,
    prev_req_id         = $22,
    retry_bib_info       = $23,
    state_model          = $24,
    requester_pickup_location_id = $25,
    cancellation_reason = $26,
    due_at = $27
WHERE id = $1 AND created_at = $2 AND (updated_at is null OR updated_at = $18)
RETURNING sqlc.embed(patron_request);

-- name: LockConditionalActionLease :one
WITH locked AS MATERIALIZED (
    SELECT expires_at FROM conditional_action_lease WHERE event_id = $1 FOR UPDATE
)
SELECT (expires_at > clock_timestamp())::boolean AS current FROM locked;

-- name: SetConditionalAttentionRecoveryState :execrows
-- The caller holds the worker row lock through the request write and commit.
UPDATE event
SET event_data = CASE WHEN sqlc.narg(recovery_state)::varchar IS NULL
    THEN event.event_data - 'conditionalAttentionState' - 'conditionalAttentionTypes'
    ELSE jsonb_set(event.event_data, '{conditionalAttentionState}', to_jsonb(sqlc.narg(recovery_state)::varchar))
END
WHERE event.id = sqlc.arg(task_id)
  AND (sqlc.narg(worker_id)::varchar IS NULL OR EXISTS (
      SELECT 1 FROM batch_action_run_event AS task
      WHERE task.event_id = event.id AND task.worker_event_id = sqlc.narg(worker_id)
        AND NOT task.finished
  ))
  AND event.patron_request_id = sqlc.arg(request_id)
  AND event.event_name = 'invoke-action'
  AND event.event_status = 'PROCESSING';

-- name: RestoreConditionalAttention :exec
-- The caller owns the worker lease or holds the expired worker lock. Restore
-- attention before marking the task finished, in the same transaction.
WITH owned AS (
    SELECT event_id
    FROM batch_action_run_event
    WHERE worker_event_id = sqlc.narg(worker_id)::varchar AND NOT finished
      AND (sqlc.narg(task_id)::varchar IS NULL OR event_id = sqlc.narg(task_id))
    UNION ALL
    SELECT sqlc.narg(task_id)::varchar WHERE sqlc.narg(worker_id) IS NULL
), marked AS (
    SELECT event.id, event.patron_request_id, event.timestamp,
           event.event_data->>'conditionalAttentionState' AS source_state,
           event.event_data->>'action' AS action,
           event.event_data->'conditionalAttentionTypes' AS request_types
    FROM owned
    JOIN event ON event.id = owned.event_id
    WHERE event.event_name = 'invoke-action'
      AND event.event_status IN ('NEW', 'PROCESSING')
      AND event.event_data ? 'conditionalAttentionState'
    FOR UPDATE OF event
), cleared AS (
    UPDATE event SET event_data = event.event_data - 'conditionalAttentionState' - 'conditionalAttentionTypes'
    FROM marked WHERE event.id = marked.id
    RETURNING marked.*
), recovery AS (
    SELECT DISTINCT ON (patron_request_id, source_state, request_types) patron_request_id, source_state, action, request_types
    FROM cleared
    ORDER BY patron_request_id, source_state, request_types, timestamp DESC, id DESC
)
UPDATE patron_request AS request
SET needs_attention = TRUE,
    last_action = recovery.action,
    last_action_outcome = 'failure',
    last_action_result = 'ERROR',
    updated_at = now()
FROM recovery
WHERE request.id = recovery.patron_request_id
  AND request.state = recovery.source_state
  AND (recovery.request_types IS NULL OR (
      recovery.request_types->>'serviceType' = COALESCE(request.ill_request #>> '{serviceInfo,serviceType}', 'Loan')
      AND recovery.request_types->>'requestType' = COALESCE(request.ill_request #>> '{serviceInfo,requestType}', 'New')
  ))
  AND NOT request.terminal_state
  AND NOT request.needs_attention;

-- name: CreatePatronRequest :one
INSERT INTO patron_request (id, created_at, ill_request, state, side, patron, requester_symbol, supplier_symbol, tenant, requester_req_id, needs_attention, last_action, last_action_outcome, last_action_result, items, language, terminal_state, updated_at, ill_response, internal_note, next_req_id, prev_req_id, retry_bib_info, state_model, requester_pickup_location_id, cancellation_reason, due_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27)
RETURNING sqlc.embed(patron_request);

-- name: UpdatePatronRequestInternalNote :exec
UPDATE patron_request
SET internal_note = $2,
    updated_at    = now()
WHERE id = $1;

-- name: DeletePatronRequest :exec
DELETE
FROM patron_request
WHERE id = $1;

-- name: GetLendingRequestBySupplierSymbolAndRequesterReqId :one
-- params: supplier_symbol string, requester_req_id string
SELECT sqlc.embed(patron_request)
FROM patron_request
WHERE supplier_symbol = $1 AND requester_req_id = $2 AND side = 'lending'
LIMIT 1;

-- name: GetNextHrid :one
SELECT get_next_hrid($1)::TEXT AS hrid;

-- name: SaveItem :one
INSERT INTO item (id, pr_id, barcode, call_number, location, shelving_location, title, item_id, lms_request_id, lms_item_id, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (id) DO UPDATE
    SET barcode = EXCLUDED.barcode,
        call_number = EXCLUDED.call_number,
        location = COALESCE(EXCLUDED.location, item.location),
        shelving_location = COALESCE(EXCLUDED.shelving_location, item.shelving_location),
        title = EXCLUDED.title,
        item_id = EXCLUDED.item_id,
        lms_request_id = EXCLUDED.lms_request_id,
        lms_item_id = EXCLUDED.lms_item_id,
        created_at = EXCLUDED.created_at
    WHERE item.pr_id = EXCLUDED.pr_id
RETURNING sqlc.embed(item);

-- LMS progress is updated separately, so editing item metadata cannot erase it.
-- name: SetItemLmsStatus :execrows
UPDATE item SET lms_status = $2, lms_due_date = $3 WHERE id = $1;

-- name: GetItemById :one
SELECT sqlc.embed(item)
FROM item
WHERE id = $1
LIMIT 1;

-- name: GetItemsByPrId :many
SELECT sqlc.embed(item)
FROM item
WHERE pr_id = $1;

-- name: DeleteItemById :exec
DELETE
FROM item
WHERE id = $1;

-- For requester items, record the request ID and item ID sent to AcceptItem
-- after success and clear both after deletion. NULL/empty request ID means no
-- cleanup is needed.
-- name: SetItemLmsRequestID :execrows
UPDATE item
SET lms_request_id = $2,
    lms_item_id = $3
WHERE id = $1;

-- name: SaveNotification :one
INSERT INTO notification (id, pr_id, from_symbol, to_symbol, direction, kind, note, cost, currency, code, code_description, receipt, created_at, acknowledged_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
ON CONFLICT (id) DO UPDATE
    SET from_symbol     = EXCLUDED.from_symbol,
        to_symbol       = EXCLUDED.to_symbol,
        direction       = EXCLUDED.direction,
        kind            = EXCLUDED.kind,
        note            = EXCLUDED.note,
        cost            = EXCLUDED.cost,
        currency        = EXCLUDED.currency,
        code            = EXCLUDED.code,
        code_description = EXCLUDED.code_description,
        receipt         = EXCLUDED.receipt,
        created_at      = EXCLUDED.created_at,
        acknowledged_at = EXCLUDED.acknowledged_at
    WHERE notification.pr_id = EXCLUDED.pr_id
RETURNING sqlc.embed(notification);

-- name: GetNotificationById :one
SELECT sqlc.embed(notification)
FROM notification
WHERE id = $1
LIMIT 1;

-- name: GetNotificationsByPrId :many
SELECT sqlc.embed(notification), COUNT(*) OVER () as full_count
FROM notification
WHERE pr_id = $3
  AND (sqlc.arg(kind)::text = '' OR kind = sqlc.arg(kind)::text)
  AND (sqlc.arg(exclude_kind)::text = '' OR kind <> sqlc.arg(exclude_kind)::text)
  AND (NOT sqlc.arg(with_note)::boolean OR (note IS NOT NULL AND note <> ''))
ORDER BY created_at
LIMIT $1 OFFSET $2;

-- name: MarkConditionNotificationsReceipt :exec
UPDATE notification
SET receipt = sqlc.arg(receipt)::text,
    acknowledged_at = COALESCE(acknowledged_at, now())
WHERE pr_id = sqlc.arg(pr_id)::text
  AND direction = sqlc.arg(direction)::text
  AND kind = 'condition'
  AND (receipt IS NULL OR receipt NOT IN ('ACCEPTED', 'REJECTED', 'FAILED_TO_SEND'));

-- name: DeleteNotificationById :exec
DELETE
FROM notification
WHERE id = $1;

-- name: SaveTemplate :one
INSERT INTO template (id, owner, title, purpose, subject, body, content_type, labels, audience, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (id) DO UPDATE
    SET title        = EXCLUDED.title,
        purpose      = EXCLUDED.purpose,
        subject      = EXCLUDED.subject,
        body         = EXCLUDED.body,
        content_type = EXCLUDED.content_type,
        labels       = EXCLUDED.labels,
        audience     = EXCLUDED.audience,
        updated_at   = now()
RETURNING sqlc.embed(template);

-- name: GetTemplateByIdAndOwner :one
SELECT sqlc.embed(template)
FROM template
WHERE id = $1 AND owner = $2
LIMIT 1;

-- name: GetTemplatesByOwner :many
SELECT sqlc.embed(template), COUNT(*) OVER () as full_count
FROM template
WHERE owner = $3
ORDER BY created_at
    LIMIT $1 OFFSET $2;

-- name: DeleteTemplateByIdAndOwner :exec
DELETE
FROM template
WHERE id = $1 AND owner = $2;


-- name: GetTemplateByPurposeAudienceLabelAndOwner :one
-- Finds the best-matching template for a given owner, purpose, and label.
-- Audience is optional: a template with a NULL audience matches any requested audience.
-- When multiple templates match, prefer one with a specific audience over a NULL audience.
SELECT sqlc.embed(template)
FROM template
WHERE owner = $1
  AND purpose = $2
  AND labels @> ARRAY[sqlc.arg(label)::text]
  AND (audience IS NULL OR audience = sqlc.arg(audience)::text)
ORDER BY
    CASE WHEN audience IS NOT NULL THEN 0 ELSE 1 END,
    created_at
LIMIT 1;

-- name: RotaRequestClosed :one
-- Lock active rows as well as terminal ones. Aggregate outside the locking
-- subquery so every match is locked, even when an earlier row is terminal.
SELECT COALESCE(bool_or(terminal_state), false)::boolean AS closed
FROM (
    SELECT p.terminal_state FROM patron_request p JOIN ill_transaction i
      ON p.requester_req_id = i.requester_request_id AND p.requester_symbol = i.requester_symbol
    WHERE i.id = $1 AND p.side = 'borrowing'
    ORDER BY p.id
    FOR UPDATE OF p
) AS borrowing_requests;

-- name: GetLendingPredecessorForUpdate :one
SELECT sqlc.embed(patron_request)
FROM patron_request
WHERE supplier_symbol = $1 AND requester_symbol = $2 AND requester_req_id = $3
  AND tenant IS NOT DISTINCT FROM sqlc.narg(tenant)::varchar AND side = 'lending'
LIMIT 1 FOR UPDATE;
