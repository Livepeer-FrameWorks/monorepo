-- Serves reads of all index jobs, which are few among the processing jobs.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foghorn_processing_jobs_index_jobs_range
    ON foghorn.processing_jobs(created_at ASC)
    WHERE job_type = 'index';
