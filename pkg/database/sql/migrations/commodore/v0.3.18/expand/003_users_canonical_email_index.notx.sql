CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_commodore_users_canonical_email ON commodore.users((commodore.canonical_email(email::text))) WHERE email IS NOT NULL;
