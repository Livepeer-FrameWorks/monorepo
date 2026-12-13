-- The latest holder of each elected job's lease: who it is, when it last
-- recorded that it holds the lease and when it last finished work. Every
-- replica reads the table to export the job's leader and progress, so the job
-- stays observable when its leader cannot be scraped (pkg/electedjob). Times
-- are the database clock's. One row per job of this service, no tenant data.
CREATE TABLE IF NOT EXISTS quartermaster.elected_jobs (
    job_name VARCHAR(128) PRIMARY KEY,
    holder VARCHAR(255) NOT NULL,
    heartbeat_at TIMESTAMPTZ NOT NULL,
    progress_at TIMESTAMPTZ
);
