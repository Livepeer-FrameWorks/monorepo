CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_commodore_artifact_tombstones_hash
    ON commodore.artifact_catalog_tombstones(artifact_hash ASC);
