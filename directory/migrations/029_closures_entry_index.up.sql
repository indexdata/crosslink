-- Entry reads load closures by entry, both an entry's own and, for merged
-- reads, its ancestors'.
CREATE INDEX closures_entry_start_date_idx ON closures (entry, start_date);
