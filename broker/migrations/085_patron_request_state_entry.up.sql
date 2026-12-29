INSERT INTO event_config (event_name, event_type, retry_count)
VALUES ('patron-request-state-entry', 'NOTICE', 0);

CREATE TABLE conditional_action_lease (
    event_id VARCHAR PRIMARY KEY REFERENCES event (id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX conditional_action_lease_due_idx
    ON conditional_action_lease (expires_at, event_id);
