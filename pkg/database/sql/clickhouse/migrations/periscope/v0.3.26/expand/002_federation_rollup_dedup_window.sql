-- An interrupted account erasure repeats a rewrite of these totals and relies on
-- this window to add them once.
ALTER TABLE periscope.federation_hourly_v2 MODIFY SETTING replicated_deduplication_window_seconds = 604800;
