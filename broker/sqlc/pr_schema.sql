-- when changing patron_request members, also update rows.Scan args in prcql.go
CREATE TABLE patron_request
(
    id                  VARCHAR PRIMARY KEY,
    created_at          TIMESTAMP NOT NULL DEFAULT now(),
    ill_request         jsonb,
    state               VARCHAR NOT NULL,
    side                VARCHAR NOT NULL,
    patron              VARCHAR,
    requester_symbol    VARCHAR,
    supplier_symbol     VARCHAR,
    tenant              VARCHAR,
    requester_req_id    VARCHAR,
    needs_attention     BOOLEAN NOT NULL DEFAULT false,
    last_action         VARCHAR,
    last_action_outcome VARCHAR,
    last_action_result  VARCHAR,
    items               JSONB NOT NULL DEFAULT '[]'::jsonb,
    language            regconfig NOT NULL DEFAULT 'english',
    terminal_state      BOOLEAN NOT NULL DEFAULT false,
    updated_at          TIMESTAMP NOT NULL DEFAULT now(),
    ill_response        jsonb NOT NULL DEFAULT '{}'::jsonb,
    internal_note       TEXT,
    next_req_id         VARCHAR,
    prev_req_id         VARCHAR,
    retry_bib_info       JSONB,
    state_model         VARCHAR NOT NULL DEFAULT 'default',
    requester_pickup_location_id UUID,
    cancellation_reason       VARCHAR,
    due_at TIMESTAMPTZ,
    supplier_pick_location_id UUID
);

CREATE INDEX idx_pr_borrowing_archive_cursor
    ON patron_request (requester_symbol, created_at, id)
    WHERE side = 'borrowing' AND ill_request IS NOT NULL;

CREATE INDEX idx_pr_lending_archive_cursor
    ON patron_request (supplier_symbol, created_at, id)
    WHERE side = 'lending' AND ill_request IS NOT NULL;

CREATE TABLE archived_resource (
    owner TEXT NOT NULL,
    resource_type TEXT NOT NULL,
    resource_id TEXT NOT NULL,
    archived_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    schema_version INTEGER NOT NULL,
    anonymized BOOLEAN NOT NULL,
    anonymization_method TEXT,
    bundle JSONB NOT NULL,
    PRIMARY KEY (resource_type, resource_id)
);

CREATE OR REPLACE FUNCTION get_next_hrid(prefix VARCHAR) RETURNS VARCHAR AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('broker:hrid-seq:' || LOWER(prefix) || '_hrid_seq', 0));
    EXECUTE format('CREATE SEQUENCE IF NOT EXISTS %I START 1', LOWER(prefix) || '_hrid_seq');
    RETURN UPPER(prefix) || '-' || nextval(LOWER(prefix) || '_hrid_seq')::TEXT;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION advance_hrid(prefix text, used bigint) RETURNS void AS $$
DECLARE
    seq text := LOWER(prefix) || '_hrid_seq';
    current_value bigint;
    called boolean;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('broker:hrid-seq:' || seq, 0));
    EXECUTE format('CREATE SEQUENCE IF NOT EXISTS %I START 1', seq);
    EXECUTE format('SELECT last_value, is_called FROM %I', seq) INTO current_value, called;
    IF NOT called OR current_value < used THEN
        PERFORM setval(quote_ident(seq)::regclass, GREATEST(current_value, used));
    END IF;
END;
$$ LANGUAGE plpgsql;

CREATE TABLE item
(
    id             VARCHAR PRIMARY KEY,
    pr_id          VARCHAR   NOT NULL REFERENCES patron_request (id) ON DELETE CASCADE,
    barcode        VARCHAR   NOT NULL,
    call_number    VARCHAR,
    location       VARCHAR,
    shelving_location VARCHAR,
    title          VARCHAR,
    item_id        VARCHAR,
    lms_request_id VARCHAR,
    lms_item_id    VARCHAR,
    created_at     TIMESTAMP NOT NULL DEFAULT now(),
    lms_status VARCHAR NOT NULL DEFAULT 'UNKNOWN' CHECK (lms_status IN ('UNKNOWN', 'REQUESTED', 'ACCEPTED', 'CHECKED_OUT', 'CHECKED_IN', 'DELETED')),
    lms_due_date TIMESTAMPTZ
);

CREATE INDEX idx_item_barcode_pr_id
    ON item (lower(barcode) text_pattern_ops, pr_id);

CREATE INDEX idx_item_item_id_pr_id
    ON item (lower(item_id) text_pattern_ops, pr_id)
    WHERE item_id IS NOT NULL;

CREATE INDEX idx_item_call_number_pr_id
    ON item (lower(call_number) text_pattern_ops, pr_id)
    WHERE call_number IS NOT NULL;

CREATE INDEX idx_item_location_pr_id
    ON item (lower(location) text_pattern_ops, pr_id)
    WHERE location IS NOT NULL;

CREATE INDEX idx_item_shelving_location_pr_id
    ON item (lower(shelving_location) text_pattern_ops, pr_id)
    WHERE shelving_location IS NOT NULL;

CREATE TABLE notification
(
    id              VARCHAR PRIMARY KEY,
    pr_id           VARCHAR   NOT NULL REFERENCES patron_request (id) ON DELETE CASCADE,
    from_symbol     VARCHAR   NOT NULL,
    to_symbol       VARCHAR   NOT NULL,
    direction       VARCHAR   NOT NULL DEFAULT 'sent',
    kind            VARCHAR   NOT NULL DEFAULT 'note',
    note            VARCHAR,
    cost            NUMERIC(19, 4),
    currency        VARCHAR,
    code            VARCHAR,
    code_description VARCHAR,
    receipt         VARCHAR,
    created_at      TIMESTAMP NOT NULL DEFAULT now(),
    acknowledged_at TIMESTAMP
);

CREATE TABLE template
(
    id           VARCHAR PRIMARY KEY,
    owner        VARCHAR   NOT NULL,
    title        VARCHAR   NOT NULL,
    purpose      VARCHAR   NOT NULL,
    subject      TEXT,
    body         TEXT      NOT NULL,
    content_type VARCHAR   NOT NULL,
    labels       TEXT[]    NOT NULL DEFAULT '{}',
    audience     VARCHAR,
    created_at   TIMESTAMP NOT NULL DEFAULT now(),
    updated_at   TIMESTAMP NOT NULL DEFAULT now()
);

CREATE OR REPLACE FUNCTION immutable_to_timestamp(text)
RETURNS timestamp
LANGUAGE sql
IMMUTABLE STRICT
AS $$
SELECT $1::timestamp;
$$;

CREATE OR REPLACE FUNCTION norm_isxn(isxn text)
RETURNS text
LANGUAGE sql
IMMUTABLE STRICT
AS $$
SELECT upper(regexp_replace(isxn, '[^0-9Xx]', '', 'g'));
$$;

-- TODO: this should use norm_isxn, but the migration currently fails with
-- missing function when bibliographic_item_identifiers depends on it.
CREATE OR REPLACE FUNCTION bibliographic_item_identifiers(ill_request jsonb, item_code text)
RETURNS text[]
LANGUAGE sql
IMMUTABLE
AS $$
SELECT COALESCE(array_agg(identifier), ARRAY[]::text[])
FROM (
    SELECT upper(regexp_replace(item->>'bibliographicItemIdentifier', '[^0-9Xx]', '', 'g')) AS identifier
    FROM jsonb_array_elements(COALESCE(ill_request->'bibliographicInfo'->'bibliographicItemId', '[]'::jsonb)) AS item
    WHERE upper(item->'bibliographicItemIdentifierCode'->>'#text') = upper(item_code)
      AND item ? 'bibliographicItemIdentifier'
) identifiers
WHERE identifier <> '';
$$;

CREATE OR REPLACE VIEW patron_request_search_view AS
SELECT
    pr.*,
    EXISTS (
        SELECT 1
        FROM notification n
        WHERE n.pr_id = pr.id
    ) AS has_notification,
    EXISTS (
        SELECT 1
        FROM notification n
        WHERE n.pr_id = pr.id and cost is not null
    ) AS has_cost,
    (unread.unread_notifications_count > 0) AS has_unread_notification,
    (pr.internal_note IS NOT NULL AND btrim(pr.internal_note) <> '') AS has_internal_note,
    pr.ill_request -> 'serviceInfo' ->> 'serviceType' AS service_type,
    pr.ill_request -> 'serviceInfo' -> 'serviceLevel' ->> '#text' AS service_level,
    immutable_to_timestamp(pr.ill_request -> 'serviceInfo' ->> 'needBeforeDate') AS needed_at,
    unread.unread_notifications_count AS unread_notifications_count,
    req_peer.name AS requester_name,
    sup_peer.name AS supplier_name,
    pick_peer.name AS supplier_pick_location_name,
    pick_peer.custom_data -> 'addresses' AS supplier_pick_location_addresses,
    sup_peer.custom_data -> 'addresses' AS supplier_addresses
FROM patron_request pr
LEFT JOIN LATERAL (
    SELECT COUNT(*) AS unread_notifications_count
    FROM notification n
    WHERE n.pr_id = pr.id and n.acknowledged_at is null
) unread ON true
LEFT JOIN symbol req_sym ON req_sym.symbol_value = pr.requester_symbol
LEFT JOIN peer req_peer ON req_peer.id = req_sym.peer_id
LEFT JOIN symbol sup_sym ON sup_sym.symbol_value = pr.supplier_symbol
LEFT JOIN peer sup_peer ON sup_peer.id = sup_sym.peer_id
LEFT JOIN peer pick_peer ON pick_peer.custom_data ->> 'id' = pr.supplier_pick_location_id::text;

CREATE INDEX idx_pr_transaction_archive_link ON patron_request (requester_symbol, requester_req_id, side);

-- Patron requests created by POST /import; see migration 080.
CREATE TABLE imported_patron_request (
    id VARCHAR PRIMARY KEY REFERENCES patron_request (id) ON DELETE CASCADE ON UPDATE CASCADE
);
