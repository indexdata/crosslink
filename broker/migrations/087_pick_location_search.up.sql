CREATE INDEX idx_item_location_pr_id
    ON item (lower(location) text_pattern_ops, pr_id)
    WHERE location IS NOT NULL;

CREATE INDEX idx_item_shelving_location_pr_id
    ON item (lower(shelving_location) text_pattern_ops, pr_id)
    WHERE shelving_location IS NOT NULL;
