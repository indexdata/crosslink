-- name: GetPeerById :one
SELECT sqlc.embed(peer)
FROM peer
WHERE id = $1
LIMIT 1;

-- name: GetRequesterByIllTransactionId :one
SELECT sqlc.embed(peer)
FROM peer
JOIN ill_transaction on peer.id = ill_transaction.requester_id
WHERE ill_transaction.id = $1
LIMIT 1;

-- name: GetPeerBySymbol :one
SELECT sqlc.embed(peer)
FROM peer
         JOIN symbol ON peer_id = id
WHERE symbol_value = $1
LIMIT 1;

-- name: ListPeers :many
SELECT sqlc.embed(peer), COUNT(*) OVER () as full_count
FROM peer
ORDER BY name
LIMIT $1 OFFSET $2;

-- name: SavePeer :one
INSERT INTO peer (id, name, refresh_policy, refresh_time, url, loans_count, borrows_count, vendor, broker_mode, custom_data, http_headers)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (id) DO UPDATE
    SET name           = EXCLUDED.name,
        url            = EXCLUDED.url,
        refresh_policy = EXCLUDED.refresh_policy,
        refresh_time   = EXCLUDED.refresh_time,
        loans_count    = EXCLUDED.loans_count,
        borrows_count  = EXCLUDED.borrows_count,
        vendor         = EXCLUDED.vendor,
        custom_data    = EXCLUDED.custom_data,
        http_headers   = EXCLUDED.http_headers,
        broker_mode    = EXCLUDED.broker_mode
RETURNING sqlc.embed(peer);

-- name: DeletePeer :exec
DELETE
FROM peer
WHERE id = $1;

-- name: GetIllTransactionById :one
SELECT sqlc.embed(ill_transaction)
FROM ill_transaction
WHERE id = $1
  AND id <> '00000000-0000-0000-0000-000000000001'
LIMIT 1;

-- name: GetIllTransactionByRequesterId :many
SELECT sqlc.embed(ill_transaction)
FROM ill_transaction
WHERE requester_id = $1;

-- name: SaveSymbol :one
INSERT INTO symbol (symbol_value, peer_id)
VALUES ($1, $2)
ON CONFLICT (symbol_value) DO UPDATE
    SET symbol_value = EXCLUDED.symbol_value,
        peer_id      = EXCLUDED.peer_id
RETURNING sqlc.embed(symbol);

-- name: GetSymbolsByPeerId :many
SELECT sqlc.embed(symbol)
FROM symbol
WHERE peer_id = $1;

-- name: DeleteSymbolByPeerId :exec
DELETE
FROM symbol
WHERE peer_id = $1;

-- name: GetIllTransactionByIdForUpdate :one
SELECT sqlc.embed(ill_transaction)
FROM ill_transaction
WHERE id = $1
  AND id <> '00000000-0000-0000-0000-000000000001'
    FOR UPDATE
LIMIT 1;

-- name: GetIllTransactionByRequesterRequestId :one
SELECT sqlc.embed(ill_transaction)
FROM ill_transaction
WHERE requester_request_id = $1
LIMIT 1;

-- name: GetIllTransactionByRequesterRequestIdForUpdate :one
SELECT sqlc.embed(ill_transaction)
FROM ill_transaction
WHERE requester_request_id = $1
    FOR UPDATE
LIMIT 1;

-- name: ListIllTransactions :many
SELECT sqlc.embed(ill_transaction), COUNT(*) OVER () as full_count
FROM ill_transaction
WHERE id <> '00000000-0000-0000-0000-000000000001'
ORDER BY timestamp
LIMIT $1 OFFSET $2;

-- name: SaveIllTransaction :one
INSERT INTO ill_transaction (id, timestamp, requester_symbol, requester_id, last_requester_action,
                             prev_requester_action, supplier_symbol, requester_request_id,
                             prev_requester_request_id, supplier_request_id,
                             last_supplier_status, prev_supplier_status, ill_transaction_data)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT (id) DO UPDATE
    SET timestamp                 = EXCLUDED.timestamp,
        requester_symbol          = EXCLUDED.requester_symbol,
        requester_id              = EXCLUDED.requester_id,
        last_requester_action     = EXCLUDED.last_requester_action,
        prev_requester_action     = EXCLUDED.prev_requester_action,
        supplier_symbol           = EXCLUDED.supplier_symbol,
        requester_request_id      = EXCLUDED.requester_request_id,
        prev_requester_request_id = EXCLUDED.prev_requester_request_id,
        supplier_request_id       = EXCLUDED.supplier_request_id,
        ill_transaction_data      = EXCLUDED.ill_transaction_data,
        last_supplier_status      = EXCLUDED.last_supplier_status,
        prev_supplier_status      = EXCLUDED.prev_supplier_status
RETURNING sqlc.embed(ill_transaction);

-- name: DeleteIllTransaction :exec
DELETE
FROM ill_transaction
WHERE id = $1;

-- name: GetLocatedSupplier :one
SELECT sqlc.embed(located_supplier)
FROM located_supplier
WHERE id = $1
LIMIT 1;

-- name: GetLocatedSuppliersByIllTransaction :many
SELECT sqlc.embed(located_supplier), COUNT(*) OVER () as full_count
FROM located_supplier
WHERE ill_transaction_id = $1
ORDER BY ordinal;

-- name: GetLocatedSuppliersByIllTransactionForUpdate :many
SELECT *
FROM located_supplier
WHERE ill_transaction_id = $1
ORDER BY ordinal
FOR UPDATE;

-- name: GetLocatedSuppliersWithPeerByIllTransaction :many
SELECT sqlc.embed(located_supplier),
       peer.name AS supplier_name,
       COALESCE(peer.custom_data ->> 'id', '')::text AS directory_entry_id,
       COUNT(*) OVER () as full_count
FROM located_supplier
         JOIN peer ON peer.id = located_supplier.supplier_id
WHERE ill_transaction_id = $1
ORDER BY ordinal;

-- name: GetLocatedSuppliersByIllTransactionAndStatus :many
SELECT sqlc.embed(located_supplier)
FROM located_supplier
WHERE ill_transaction_id = $1
  AND supplier_status = $2
ORDER BY ordinal;

-- name: UpdateLocatedSuppliersStatusByIllTransaction :exec
UPDATE located_supplier
SET supplier_status = sqlc.arg(supplier_status)
WHERE ill_transaction_id = sqlc.arg(ill_transaction_id)
  AND supplier_status IS DISTINCT FROM sqlc.arg(supplier_status);

-- name: UpdateLocatedSuppliersStatusByIllTransactionAndCurrentStatus :exec
UPDATE located_supplier
SET supplier_status = sqlc.arg(new_status)
WHERE ill_transaction_id = sqlc.arg(ill_transaction_id)
  AND supplier_status = sqlc.arg(current_status);

-- name: GetLocatedSupplierByPeerId :many
SELECT sqlc.embed(located_supplier)
FROM located_supplier
WHERE supplier_id = $1;

-- name: GetLocatedSupplierByIllTransactionAndSupplierForUpdate :one
SELECT sqlc.embed(located_supplier)
FROM located_supplier
WHERE ill_transaction_id = $1
  and supplier_id = $2
    FOR UPDATE;

-- name: GetLocatedSupplierByIdForUpdate :one
SELECT sqlc.embed(located_supplier)
FROM located_supplier
WHERE id = $1
    FOR UPDATE;

-- name: GetLocatedSupplierByIllTransactionAndSymbol :one
SELECT sqlc.embed(located_supplier)
FROM located_supplier
WHERE ill_transaction_id = $1
  and supplier_symbol = $2;

-- name: GetLocatedSupplierByIllTransactionAndSymbolForUpdate :one
SELECT sqlc.embed(located_supplier)
FROM located_supplier
WHERE ill_transaction_id = $1
  and supplier_symbol = $2
    FOR UPDATE;

-- name: SaveLocatedSupplier :one
INSERT INTO located_supplier (id, ill_transaction_id, supplier_id, supplier_symbol, ordinal, supplier_status,
                              prev_action, prev_status,
                              last_action, last_status, local_id, prev_reason, last_reason, supplier_request_id, local_supplier,
                              reason_unfilled, note, item_id, holdings_policy_resolved, call_number,
                              location, shelving_location)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
ON CONFLICT (id) DO UPDATE
    SET supplier_id         = EXCLUDED.supplier_id,
        supplier_symbol     = EXCLUDED.supplier_symbol,
        ordinal             = EXCLUDED.ordinal,
        supplier_status     = EXCLUDED.supplier_status,
        prev_action         = EXCLUDED.prev_action,
        prev_status         = EXCLUDED.prev_status,
        last_action         = EXCLUDED.last_action,
        last_status         = EXCLUDED.last_status,
        local_id            = EXCLUDED.local_id,
        prev_reason         = EXCLUDED.prev_reason,
        last_reason         = EXCLUDED.last_reason,
        supplier_request_id = EXCLUDED.supplier_request_id,
        local_supplier      = EXCLUDED.local_supplier,
        reason_unfilled     = EXCLUDED.reason_unfilled,
        note                = EXCLUDED.note,
        item_id             = EXCLUDED.item_id,
        holdings_policy_resolved = EXCLUDED.holdings_policy_resolved,
        call_number = EXCLUDED.call_number,
        location = EXCLUDED.location,
        shelving_location = EXCLUDED.shelving_location
    WHERE located_supplier.ill_transaction_id = EXCLUDED.ill_transaction_id
RETURNING sqlc.embed(located_supplier);

-- name: DeleteLocatedSupplier :exec
DELETE
FROM located_supplier
WHERE id = $1;


-- name: SaveBranchSymbol :one
INSERT INTO branch_symbol (symbol_value, peer_id)
VALUES ($1, $2)
ON CONFLICT (symbol_value) DO UPDATE
    SET symbol_value = EXCLUDED.symbol_value,
        peer_id      = EXCLUDED.peer_id
RETURNING sqlc.embed(branch_symbol);

-- name: GetBranchSymbolsByPeerId :many
SELECT sqlc.embed(branch_symbol)
FROM branch_symbol
WHERE peer_id = $1;

-- name: DeleteBranchSymbolsByPeerId :exec
DELETE
FROM branch_symbol
WHERE peer_id = $1;


-- name: GetExclusiveBranchSymbolsByPeerId :many
SELECT sqlc.embed(branch_symbol)
FROM branch_symbol b
WHERE b.peer_id = $1 AND b.symbol_value not in (SELECT s.symbol_value FROM symbol s);

-- name: GetPeerByDirectoryEntryId :one
SELECT sqlc.embed(peer)
FROM peer
WHERE custom_data ->> 'id' = sqlc.arg(directory_entry_id)::text;

-- name: CreateDirectoryPeer :one
INSERT INTO peer (id, name, refresh_policy, refresh_time, url, vendor, broker_mode, custom_data)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT ((custom_data ->> 'id')) DO NOTHING
RETURNING sqlc.embed(peer);

-- name: SaveRotaAudit :exec
INSERT INTO event (id, timestamp, ill_transaction_id, event_type, event_name, event_status, event_data, result_data, last_signal)
VALUES (sqlc.arg(id), now(), sqlc.arg(ill_transaction_id)::varchar, 'NOTICE', sqlc.arg(event_name),
        'SUCCESS', sqlc.arg(event_data), '{}'::jsonb, 'notice_created');

-- name: NotifyRotaAudit :exec
SELECT pg_notify('crosslink_channel', $1::text);

-- name: RotaRequestCancelled :one
-- A broker-targeted cancellation retires this request's rota even if the
-- supplier refuses it. Retry changes requester_request_id and starts a new scope.
SELECT EXISTS (
    SELECT 1
    FROM event e
    JOIN ill_transaction t ON t.id = e.ill_transaction_id
    WHERE t.id = sqlc.arg(transaction_id)
      AND e.event_name = 'requester-msg-received'
      AND e.event_status = 'SUCCESS'
      AND e.event_data #>> '{incomingMessage,requestingAgencyMessage,action}' = 'Cancel'
      AND e.event_data #>> '{incomingMessage,requestingAgencyMessage,header,requestingAgencyRequestId}' = t.requester_request_id
      AND (e.event_data #>> '{incomingMessage,requestingAgencyMessage,header,supplyingAgencyId,agencyIdType,#text}') || ':' ||
          (e.event_data #>> '{incomingMessage,requestingAgencyMessage,header,supplyingAgencyId,agencyIdValue}') = sqlc.arg(broker_symbol)::text
) AS cancelled;

-- name: SaveAvailabilityAttempt :exec
INSERT INTO availability_attempt (ill_transaction_id, token, located_supplier_id)
VALUES ($1, $2, $3)
ON CONFLICT (ill_transaction_id) DO UPDATE
SET token = EXCLUDED.token, located_supplier_id = EXCLUDED.located_supplier_id;

-- name: GetAvailabilityAttempt :one
SELECT * FROM availability_attempt WHERE ill_transaction_id = $1;

-- name: DeleteAvailabilityAttempt :exec
DELETE FROM availability_attempt WHERE ill_transaction_id = $1;

-- name: ListIllTransactionArchiveCandidates :many
SELECT id, xmin::text AS version
FROM ill_transaction
WHERE id > $2::text
  AND id <> '00000000-0000-0000-0000-000000000001'
ORDER BY id
LIMIT $1;

-- name: ArchiveIllTransaction :one
SELECT archive_ill_transaction(sqlc.arg(id)::text, sqlc.arg(owner)::text, sqlc.arg(version)::text, sqlc.arg(cutoff)::timestamp, sqlc.arg(anonymize)::boolean)::boolean AS archived;
