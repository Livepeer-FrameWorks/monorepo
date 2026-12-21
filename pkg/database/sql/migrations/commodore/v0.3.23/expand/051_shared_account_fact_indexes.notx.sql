CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_auth_sessions_created_ip
ON commodore.auth_sessions(created_ip ASC, tenant_id ASC)
WHERE created_ip <> '';

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_commodore_users_email_domain
ON commodore.users((reverse(lower(split_part(email::text, '@', 2))) COLLATE "C") ASC, tenant_id ASC)
WHERE email IS NOT NULL;
