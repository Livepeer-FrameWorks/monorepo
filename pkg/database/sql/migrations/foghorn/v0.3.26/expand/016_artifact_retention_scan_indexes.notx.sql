-- The purge pages through the retention deletions it has no verdict for yet by their hash, and the retention scan
-- through what failed without a horizon by its age.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_artifacts_unconfirmed_purge_range
    ON foghorn.artifacts(artifact_hash ASC)
    WHERE status = 'deleted' AND deletion_cause = 'retention' AND purge_verdict IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_artifacts_failed_without_horizon_range
    ON foghorn.artifacts(created_at ASC, artifact_hash ASC)
    WHERE status = 'failed' AND retention_until IS NULL;
