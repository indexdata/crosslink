CREATE TABLE peer
(
    id             VARCHAR PRIMARY KEY,
    name           VARCHAR   NOT NULL,
    refresh_policy VARCHAR   NOT NULL,
    refresh_time   TIMESTAMP NOT NULL DEFAULT now(),
    url            VARCHAR   NOT NULL,
    loans_count    INTEGER   NOT NULL DEFAULT 0,
    borrows_count  INTEGER   NOT NULL DEFAULT 0,
    vendor         VARCHAR   NOT NULL,
    broker_mode    VARCHAR   NOT NULL,
    custom_data    jsonb     NOT NULL DEFAULT '{}'::jsonb,
    http_headers   jsonb
);

CREATE TABLE symbol
(
    symbol_value VARCHAR PRIMARY KEY,
    peer_id      VARCHAR NOT NULL,
    FOREIGN KEY (peer_id) REFERENCES peer (id)
);

CREATE TABLE ill_transaction
(
    id                        VARCHAR PRIMARY KEY,
    timestamp                 TIMESTAMP NOT NULL,
    requester_symbol          VARCHAR,
    requester_id              VARCHAR,
    last_requester_action     VARCHAR,
    prev_requester_action     VARCHAR,
    supplier_symbol           VARCHAR,
    requester_request_id      VARCHAR,
    prev_requester_request_id VARCHAR,
    supplier_request_id       VARCHAR,
    last_supplier_status      VARCHAR,
    prev_supplier_status      VARCHAR,
    ill_transaction_data      jsonb     NOT NULL,
    FOREIGN KEY (requester_id) REFERENCES peer (id),
    UNIQUE (requester_request_id)
);

ALTER TABLE ill_transaction ADD CONSTRAINT ill_transaction_reserved_event_parent_id
    CHECK (id <> '00000000-0000-0000-0000-000000000001') NOT VALID;

CREATE TABLE located_supplier
(
    id                  VARCHAR PRIMARY KEY,
    ill_transaction_id  VARCHAR NOT NULL,
    supplier_id         VARCHAR NOT NULL,
    supplier_symbol     VARCHAR NOT NULL,
    ordinal             INT     NOT NULL DEFAULT 0,
    supplier_status     VARCHAR,
    prev_action         VARCHAR,
    prev_status         VARCHAR,
    last_action         VARCHAR,
    last_status         VARCHAR,
    local_id            VARCHAR,
    prev_reason         VARCHAR,
    last_reason         VARCHAR,
    supplier_request_id VARCHAR,
    local_supplier      BOOLEAN NOT NULL DEFAULT false,
    reason_unfilled     VARCHAR,
    note                VARCHAR,
    item_id             VARCHAR,
    holdings_policy_resolved BOOLEAN,
    call_number         VARCHAR,
    FOREIGN KEY (ill_transaction_id) REFERENCES ill_transaction (id) ON DELETE CASCADE,
    FOREIGN KEY (supplier_id) REFERENCES peer (id)
);

CREATE TABLE branch_symbol
(
    symbol_value VARCHAR PRIMARY KEY,
    peer_id VARCHAR   NOT NULL,
    FOREIGN KEY (peer_id) REFERENCES peer (id)
);

CREATE TABLE availability_attempt (
    ill_transaction_id VARCHAR PRIMARY KEY REFERENCES ill_transaction(id) ON DELETE CASCADE,
    token VARCHAR NOT NULL,
    located_supplier_id VARCHAR NOT NULL REFERENCES located_supplier(id) ON DELETE CASCADE
);

CREATE INDEX availability_attempt_supplier_idx ON availability_attempt(located_supplier_id);

CREATE INDEX idx_ill_archive_owner_cursor ON ill_transaction (requester_symbol, id);

CREATE INDEX idx_ill_archive_previous_request ON ill_transaction (requester_symbol, prev_requester_request_id)
    WHERE prev_requester_request_id IS NOT NULL;
