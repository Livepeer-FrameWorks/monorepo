-- finalize_node_id is cleared when a chapter leaves 'finalizing'. The node of
-- the attempt that ended last, and when it ended, stay here so that node's late
-- process reports about the chapter's processing+ stream remain attributable
-- to the tenant for a day.
ALTER TABLE foghorn.dvr_chapters
    ADD COLUMN IF NOT EXISTS last_finalize_node_id VARCHAR(100),
    ADD COLUMN IF NOT EXISTS last_finalize_ended_at TIMESTAMPTZ;
