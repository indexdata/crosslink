-- Retire any outstanding tasks before removing their recovery ownership.
UPDATE patron_request AS request
SET needs_attention = TRUE,
    last_action = event.event_data->>'action',
    last_action_outcome = 'failure',
    last_action_result = 'ERROR',
    updated_at = now()
FROM conditional_action_lease AS lease
JOIN event ON event.id = lease.event_id
WHERE request.id = event.patron_request_id
  AND request.state = event.event_data->>'conditionalAttentionState'
  AND NOT request.terminal_state
  AND NOT request.needs_attention
  AND event.event_status = 'PROCESSING';

UPDATE event
SET event_status = 'ERROR', last_signal = '',
    result_data = '{"eventError":{"Message":"conditional action interrupted","Cause":"The broker did not complete this task."}}',
    event_data = event_data - 'conditionalAttentionState'
FROM conditional_action_lease AS lease
WHERE event.id = lease.event_id AND event.event_status IN ('NEW', 'PROCESSING');

DROP TABLE conditional_action_lease;

DELETE FROM event WHERE event_name = 'patron-request-state-entry';
DELETE FROM event_config WHERE event_name = 'patron-request-state-entry';
