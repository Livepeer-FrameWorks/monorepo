-- Serves the expired-attempt cleanup: it reads unfinished attempts oldest expiry first and stops at its batch, with the
-- recovery backoff checked from the index.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_thumb_expired_range
    ON foghorn.thumbnail_task_assignment(expiry ASC)
    INCLUDE (recovery_next_attempt_at)
    WHERE status IN ('assigned', 'uploading', 'verifying', 'publishing');
