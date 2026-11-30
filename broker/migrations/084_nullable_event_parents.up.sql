-- The synthetic rows should only have been used as event parents. Abort
-- instead of cascading through unexpected data when deleting them.
DO $$
DECLARE
    synthetic_ill_id CONSTANT TEXT := '00000000-0000-0000-0000-000000000001';
    synthetic_pr_id CONSTANT TEXT := '00000000-0000-0000-0000-000000000002';
BEGIN
    PERFORM 1 FROM ill_transaction WHERE id = synthetic_ill_id FOR UPDATE;
    PERFORM 1 FROM patron_request WHERE id = synthetic_pr_id FOR UPDATE;
    IF EXISTS (SELECT 1 FROM located_supplier WHERE ill_transaction_id = synthetic_ill_id)
       OR EXISTS (SELECT 1 FROM availability_attempt WHERE ill_transaction_id = synthetic_ill_id)
       OR EXISTS (SELECT 1 FROM item WHERE pr_id = synthetic_pr_id)
       OR EXISTS (SELECT 1 FROM notification WHERE pr_id = synthetic_pr_id)
       OR EXISTS (SELECT 1 FROM imported_patron_request WHERE id = synthetic_pr_id)
       OR EXISTS (SELECT 1 FROM patron_request WHERE prev_req_id = synthetic_pr_id OR next_req_id = synthetic_pr_id)
    THEN
        RAISE EXCEPTION 'unexpected non-event reference to a synthetic event parent';
    END IF;
END;
$$;

-- Rewrite parent IDs on archived event rows, preserving array order and
-- leaving omitted keys (including anonymized events) and payloads intact.
CREATE FUNCTION pg_temp.rewrite_archive_event_parents(events JSONB) RETURNS JSONB
LANGUAGE sql AS $$
    SELECT COALESCE(jsonb_agg(
        CASE WHEN jsonb_typeof(value) = 'object' THEN value
        || CASE WHEN value->'ill_transaction_id' = '"00000000-0000-0000-0000-000000000001"'::jsonb
                THEN '{"ill_transaction_id":null}'::jsonb ELSE '{}'::jsonb END
        || CASE WHEN value->'patron_request_id' = '"00000000-0000-0000-0000-000000000002"'::jsonb
                THEN '{"patron_request_id":null}'::jsonb ELSE '{}'::jsonb END
        ELSE value END ORDER BY ordinal), '[]'::jsonb)
    FROM jsonb_array_elements(events) WITH ORDINALITY AS e(value, ordinal);
$$;

UPDATE archived_ill_transactions
SET events = pg_temp.rewrite_archive_event_parents(events)
WHERE events @> '[{"ill_transaction_id":"00000000-0000-0000-0000-000000000001"}]'
   OR events @> '[{"patron_request_id":"00000000-0000-0000-0000-000000000002"}]';

UPDATE archived_resource
SET bundle = bundle || (
    SELECT jsonb_object_agg(key, pg_temp.rewrite_archive_event_parents(value))
    FROM jsonb_each(bundle) AS section(key, value)
    WHERE key IN ('illTransactionEvents', 'patronRequestEvents')
      AND jsonb_typeof(value) = 'array'
)
WHERE bundle->'illTransactionEvents' @> '[{"ill_transaction_id":"00000000-0000-0000-0000-000000000001"}]'
   OR bundle->'illTransactionEvents' @> '[{"patron_request_id":"00000000-0000-0000-0000-000000000002"}]'
   OR bundle->'patronRequestEvents' @> '[{"ill_transaction_id":"00000000-0000-0000-0000-000000000001"}]'
   OR bundle->'patronRequestEvents' @> '[{"patron_request_id":"00000000-0000-0000-0000-000000000002"}]';

DROP FUNCTION pg_temp.rewrite_archive_event_parents(JSONB);

-- Take the exclusive event lock after updating historical archive snapshots.
ALTER TABLE event
    ALTER COLUMN ill_transaction_id DROP NOT NULL,
    ALTER COLUMN ill_transaction_id DROP DEFAULT,
    ALTER COLUMN patron_request_id DROP NOT NULL,
    ALTER COLUMN patron_request_id DROP DEFAULT;

UPDATE event
SET ill_transaction_id = NULLIF(ill_transaction_id, '00000000-0000-0000-0000-000000000001'),
    patron_request_id = NULLIF(patron_request_id, '00000000-0000-0000-0000-000000000002')
WHERE ill_transaction_id = '00000000-0000-0000-0000-000000000001'
   OR patron_request_id = '00000000-0000-0000-0000-000000000002';

DROP TRIGGER prevent_synthetic_ill_transaction_delete ON ill_transaction;
DROP TRIGGER prevent_synthetic_patron_request_delete ON patron_request;
DROP FUNCTION prevent_synthetic_parent_delete();

-- Reserve both IDs for downgrade. The deletes below remove the only rows
-- that could violate these constraints, so no validation scans are needed.
ALTER TABLE ill_transaction ADD CONSTRAINT ill_transaction_reserved_event_parent_id
    CHECK (id <> '00000000-0000-0000-0000-000000000001') NOT VALID;
ALTER TABLE patron_request ADD CONSTRAINT patron_request_reserved_event_parent_id
    CHECK (id <> '00000000-0000-0000-0000-000000000002') NOT VALID;

DELETE FROM ill_transaction WHERE id = '00000000-0000-0000-0000-000000000001';
DELETE FROM patron_request WHERE id = '00000000-0000-0000-0000-000000000002';

CREATE OR REPLACE FUNCTION archive_ill_transaction(
    p_id TEXT, p_owner TEXT, p_version TEXT, p_cutoff TIMESTAMP, p_anonymize BOOLEAN
) RETURNS BOOLEAN
LANGUAGE plpgsql AS $$
DECLARE
    v_transaction ill_transaction%ROWTYPE;
    v_bundle JSONB;
BEGIN
    SELECT * INTO v_transaction FROM ill_transaction
     WHERE id = p_id AND requester_symbol = p_owner AND xmin::text = p_version
       AND timestamp <= p_cutoff
     FOR UPDATE NOWAIT;
    IF NOT FOUND THEN
        RETURN FALSE;
    END IF;

    -- Request workflows lock requests before transactions; never wait on them.
    PERFORM 1 FROM patron_request
     WHERE requester_symbol = v_transaction.requester_symbol
       AND requester_req_id IN (v_transaction.requester_request_id, v_transaction.prev_requester_request_id)
     ORDER BY id FOR UPDATE NOWAIT;
    IF EXISTS (SELECT 1 FROM patron_request
        WHERE requester_symbol = v_transaction.requester_symbol
          AND requester_req_id IN (v_transaction.requester_request_id, v_transaction.prev_requester_request_id)
          AND (side = 'borrowing' OR NOT terminal_state))
       OR EXISTS (SELECT 1 FROM availability_attempt WHERE ill_transaction_id = p_id)
    THEN
        RETURN FALSE;
    END IF;

    -- Include related patron request events even when they have no transaction ID.
    PERFORM 1 FROM event
     WHERE ill_transaction_id = p_id OR patron_request_id IN (
         SELECT id FROM patron_request
          WHERE requester_symbol = v_transaction.requester_symbol
            AND requester_req_id IN (v_transaction.requester_request_id, v_transaction.prev_requester_request_id))
     ORDER BY id FOR UPDATE NOWAIT;
    PERFORM 1 FROM located_supplier WHERE ill_transaction_id = p_id ORDER BY id FOR UPDATE NOWAIT;
    IF EXISTS (SELECT 1 FROM event
        WHERE (ill_transaction_id = p_id OR patron_request_id IN (
            SELECT id FROM patron_request
             WHERE requester_symbol = v_transaction.requester_symbol
               AND requester_req_id IN (v_transaction.requester_request_id, v_transaction.prev_requester_request_id)))
          AND (event_status IN ('NEW', 'PROCESSING')
               OR (last_signal <> '' AND NOT (
                   event_type = 'NOTICE' AND last_signal = 'notice_created'
                   AND event_name IN ('supplier-added', 'supplier-moved')))))
    THEN
        RETURN FALSE;
    END IF;

    SELECT jsonb_build_object(
        'illTransaction', to_jsonb(v_transaction),
        'illTransactionEvents', COALESCE((SELECT jsonb_agg(to_jsonb(e) ORDER BY e.timestamp, e.id)
            FROM event e WHERE e.ill_transaction_id = p_id
              AND e.patron_request_id IS NULL), '[]'::jsonb),
        'locatedSuppliers', COALESCE((SELECT jsonb_agg(to_jsonb(ls) ORDER BY ls.ordinal, ls.id)
            FROM located_supplier ls WHERE ls.ill_transaction_id = p_id), '[]'::jsonb)
    ) INTO v_bundle;
    IF p_anonymize THEN
        v_bundle := archive_anonymize_jsonb(v_bundle, 'bundle')
            - ARRAY['patronRequest', 'patronRequestEvents', 'items', 'notifications'];
    END IF;
    INSERT INTO archived_resource
        (owner, resource_type, resource_id, schema_version, anonymized, anonymization_method, bundle)
    VALUES (p_owner, 'ill-transaction', p_id, 1, p_anonymize,
        CASE WHEN p_anonymize THEN 'operational-allowlist-v1' END, v_bundle);

    -- Lending requests retain ownership of their events.
    UPDATE event SET ill_transaction_id = NULL
     WHERE ill_transaction_id = p_id
       AND patron_request_id IS NOT NULL;
    DELETE FROM ill_transaction WHERE id = p_id;
    RETURN TRUE;
EXCEPTION WHEN lock_not_available THEN
    RETURN FALSE;
END;
$$;

CREATE OR REPLACE FUNCTION archive_borrowing_request_result(
    p_id TEXT, p_owner TEXT, p_state TEXT, p_updated_at TIMESTAMP,
    p_cutoff TIMESTAMP, p_anonymize BOOLEAN
) RETURNS TEXT
LANGUAGE plpgsql AS $$
DECLARE
    v_pr patron_request%ROWTYPE;
    v_transaction_id TEXT;
    v_bundle JSONB;
BEGIN
    SELECT * INTO v_pr FROM patron_request
     WHERE id = p_id AND side = 'borrowing' AND requester_symbol = p_owner
       AND state = p_state AND updated_at = p_updated_at
       AND updated_at <= p_cutoff
     FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'changed-or-busy';
    END IF;

    IF v_pr.requester_req_id IS NOT NULL THEN
        SELECT id INTO v_transaction_id FROM ill_transaction
         WHERE requester_request_id = v_pr.requester_req_id
           AND requester_symbol = p_owner
         FOR UPDATE;
    END IF;

    -- Skip active workflows and pending signals before child locks.
    -- Recheck after locking events in case their activity changes meanwhile.
    -- Rota audit notices target only observers, which never clear their signal.
    IF EXISTS (
        SELECT 1 FROM event
         WHERE (patron_request_id = p_id OR ill_transaction_id = v_transaction_id
                OR (v_transaction_id IS NOT NULL AND patron_request_id IN (
                    SELECT id FROM patron_request
                     WHERE side = 'lending' AND requester_symbol = p_owner
                       AND requester_req_id = v_pr.requester_req_id)))
           AND (event_status IN ('NEW', 'PROCESSING')
                OR (last_signal <> '' AND NOT (
                    event_type = 'NOTICE' AND last_signal = 'notice_created'
                    AND event_name IN ('supplier-added', 'supplier-moved'))))
    ) THEN
        RETURN 'active-events-or-signals';
    END IF;

    IF v_transaction_id IS NOT NULL THEN
        -- Retry reuses this transaction until its requester ID is advanced to
        -- the successor. Lending messages also resolve it by requester ID.
        -- Lock related requests without waiting: their workflows may update
        -- the transaction or this request while holding their own request lock.
        BEGIN
            PERFORM 1 FROM patron_request
             WHERE requester_symbol = p_owner
               AND ((id = v_pr.next_req_id AND side = 'borrowing'
                     AND ill_request #>> '{serviceInfo,requestType}' = 'Retry')
                    OR (side = 'lending' AND requester_req_id = v_pr.requester_req_id))
             ORDER BY id FOR UPDATE NOWAIT;
        EXCEPTION WHEN lock_not_available THEN
            RETURN 'changed-or-busy';
        END;
        IF EXISTS (
            SELECT 1 FROM patron_request
             WHERE requester_symbol = p_owner AND NOT terminal_state
               AND ((id = v_pr.next_req_id AND side = 'borrowing'
                     AND ill_request #>> '{serviceInfo,requestType}' = 'Retry')
                    OR (side = 'lending' AND requester_req_id = v_pr.requester_req_id))
        ) THEN
            RETURN 'unfinished-related-requests';
        END IF;
    END IF;

    -- Parent row locks block new FK children; child locks block changes to
    -- existing rows while their snapshots are assembled.
    -- Lock related lending events by request ID even when they have no
    -- transaction ID and their request is terminal.
    PERFORM 1 FROM event
     WHERE patron_request_id = p_id
        OR (v_transaction_id IS NOT NULL AND patron_request_id IN (
            SELECT id FROM patron_request
             WHERE side = 'lending' AND requester_symbol = p_owner
               AND requester_req_id = v_pr.requester_req_id))
     ORDER BY id FOR UPDATE;
    -- Item updates lock the item before their trigger updates this request.
    -- Never wait for them while holding the request lock: skip the candidate.
    BEGIN
        PERFORM 1 FROM item WHERE pr_id = p_id ORDER BY id FOR UPDATE NOWAIT;
    EXCEPTION WHEN lock_not_available THEN
        RETURN 'changed-or-busy';
    END;
    PERFORM 1 FROM notification WHERE pr_id = p_id ORDER BY id FOR UPDATE;
    IF v_transaction_id IS NOT NULL THEN
        PERFORM 1 FROM event WHERE ill_transaction_id = v_transaction_id ORDER BY id FOR UPDATE;
        PERFORM 1 FROM located_supplier WHERE ill_transaction_id = v_transaction_id ORDER BY id FOR UPDATE;
    END IF;
    IF EXISTS (
        SELECT 1 FROM event
         WHERE (patron_request_id = p_id OR ill_transaction_id = v_transaction_id
                OR (v_transaction_id IS NOT NULL AND patron_request_id IN (
                    SELECT id FROM patron_request
                     WHERE side = 'lending' AND requester_symbol = p_owner
                       AND requester_req_id = v_pr.requester_req_id)))
           AND (event_status IN ('NEW', 'PROCESSING')
                OR (last_signal <> '' AND NOT (
                    event_type = 'NOTICE' AND last_signal = 'notice_created'
                    AND event_name IN ('supplier-added', 'supplier-moved'))))
    ) THEN
        RETURN 'active-events-or-signals';
    END IF;

    SELECT jsonb_build_object(
        'patronRequest', to_jsonb(v_pr),
        'patronRequestEvents', COALESCE((SELECT jsonb_agg(to_jsonb(e) ORDER BY e.timestamp, e.id)
            FROM event e WHERE e.patron_request_id = p_id), '[]'::jsonb),
        'items', COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.id)
            FROM item i WHERE i.pr_id = p_id), '[]'::jsonb),
        'notifications', COALESCE((SELECT jsonb_agg(to_jsonb(n) ORDER BY n.id)
            FROM notification n WHERE n.pr_id = p_id), '[]'::jsonb),
        'illTransaction', (SELECT to_jsonb(t) FROM ill_transaction t WHERE t.id = v_transaction_id),
        'illTransactionEvents', COALESCE((SELECT jsonb_agg(to_jsonb(e) ORDER BY e.timestamp, e.id)
            FROM event e WHERE e.ill_transaction_id = v_transaction_id
              AND e.patron_request_id IS NULL), '[]'::jsonb),
        'locatedSuppliers', COALESCE((SELECT jsonb_agg(to_jsonb(ls) ORDER BY ls.ordinal, ls.id)
            FROM located_supplier ls WHERE ls.ill_transaction_id = v_transaction_id), '[]'::jsonb)
    ) INTO v_bundle;

    IF p_anonymize THEN
        v_bundle := archive_anonymize_jsonb(v_bundle, 'bundle');
    END IF;

    INSERT INTO archived_resource
        (owner, resource_type, resource_id, schema_version, anonymized, anonymization_method, bundle)
    VALUES (p_owner, 'borrowing-patron-request', p_id, 1, p_anonymize,
        CASE WHEN p_anonymize THEN 'operational-allowlist-v1' END, v_bundle);

    -- Other patron-request events must survive deletion of the transaction.
    IF v_transaction_id IS NOT NULL THEN
        UPDATE event SET ill_transaction_id = NULL
         WHERE ill_transaction_id = v_transaction_id
           AND patron_request_id <> p_id;
    END IF;
    DELETE FROM patron_request WHERE id = p_id;
    IF v_transaction_id IS NOT NULL THEN
        DELETE FROM ill_transaction WHERE id = v_transaction_id;
    END IF;
    RETURN 'archived';
END;
$$;
