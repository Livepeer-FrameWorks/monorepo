-- Every change of status writes updated_at, so a terminal node left at that time
-- or earlier. updated_at has no zone and older releases wrote it in the
-- server's own: twelve hours more keep the result from being too early.
UPDATE quartermaster.infrastructure_nodes
SET terminal_at = LEAST(updated_at AT TIME ZONE 'UTC' + INTERVAL '12 hours', NOW())
WHERE status IN ('retired', 'evicted')
  AND terminal_at IS NULL
  AND updated_at IS NOT NULL;
