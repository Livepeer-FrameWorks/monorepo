-- The shared-fact and preview reads span tenants by design: they answer a
-- platform operator which other tenants hold the same fact.

-- name: ListTenantSignInAddresses :many
-- The addresses the tenant's retained sessions were created from, newest first.
SELECT created_ip::text AS address
FROM commodore.auth_sessions
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND created_ip <> ''
GROUP BY created_ip
ORDER BY MAX(created_at) DESC, created_ip
LIMIT sqlc.arg(row_limit)::integer;

-- name: ListTenantMailboxes :many
SELECT DISTINCT commodore.canonical_email(email::text)::text AS mailbox,
       lower(split_part(email::text, '@', 2))::text AS domain
FROM commodore.users
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND email IS NOT NULL
  AND commodore.canonical_email(email::text) IS NOT NULL
ORDER BY mailbox, domain
LIMIT sqlc.arg(row_limit)::integer;

-- name: ListTenantsSharingSignInAddresses :many
SELECT shared.value, COUNT(*)::bigint AS other_tenants,
       COALESCE((array_agg(shared.tenant_id::text ORDER BY shared.tenant_id)
           FILTER (WHERE shared.tenant_id > sqlc.arg(after_tenant_id)::uuid))[1:sqlc.arg(row_limit)::integer], '{}')::text[] AS tenant_ids
FROM (
    SELECT DISTINCT created_ip::text AS value, tenant_id
    FROM commodore.auth_sessions
    WHERE created_ip = ANY(sqlc.arg(fact_values)::text[]) AND created_ip <> ''
      AND tenant_id <> sqlc.arg(tenant_id)::uuid
) shared
GROUP BY shared.value
ORDER BY shared.value;

-- name: ListTenantsSharingWallets :many
-- One address may be linked by a different tenant on each chain.
SELECT shared.value, COUNT(*)::bigint AS other_tenants,
       COALESCE((array_agg(shared.tenant_id::text ORDER BY shared.tenant_id)
           FILTER (WHERE shared.tenant_id > sqlc.arg(after_tenant_id)::uuid))[1:sqlc.arg(row_limit)::integer], '{}')::text[] AS tenant_ids
FROM (
    SELECT DISTINCT wallet_address::text AS value, tenant_id
    FROM commodore.wallet_identities
    WHERE chain_type = ANY(sqlc.arg(chain_types)::text[])
      AND wallet_address = ANY(sqlc.arg(fact_values)::text[])
      AND tenant_id <> sqlc.arg(tenant_id)::uuid
) shared
GROUP BY shared.value
ORDER BY shared.value;

-- name: ListTenantsSharingMailboxes :many
SELECT shared.value, COUNT(*)::bigint AS other_tenants,
       COALESCE((array_agg(shared.tenant_id::text ORDER BY shared.tenant_id)
           FILTER (WHERE shared.tenant_id > sqlc.arg(after_tenant_id)::uuid))[1:sqlc.arg(row_limit)::integer], '{}')::text[] AS tenant_ids
FROM (
    SELECT DISTINCT commodore.canonical_email(email::text)::text AS value, tenant_id
    FROM commodore.users
    WHERE email IS NOT NULL
      AND commodore.canonical_email(email::text) = ANY(sqlc.arg(fact_values)::text[])
      AND tenant_id <> sqlc.arg(tenant_id)::uuid
) shared
GROUP BY shared.value
ORDER BY shared.value;

-- name: ListTenantsSharingMailDomains :many
SELECT shared.value, COUNT(*)::bigint AS other_tenants,
       COALESCE((array_agg(shared.tenant_id::text ORDER BY shared.tenant_id)
           FILTER (WHERE shared.tenant_id > sqlc.arg(after_tenant_id)::uuid))[1:sqlc.arg(row_limit)::integer], '{}')::text[] AS tenant_ids
FROM (
    SELECT DISTINCT lower(split_part(email::text, '@', 2))::text AS value, tenant_id
    FROM commodore.users
    WHERE email IS NOT NULL
      AND reverse(lower(split_part(email::text, '@', 2))) COLLATE "C"
          = ANY(ARRAY(SELECT reverse(fact) COLLATE "C" FROM unnest(sqlc.arg(fact_values)::text[]) AS fact))
      AND tenant_id <> sqlc.arg(tenant_id)::uuid
) shared
GROUP BY shared.value
ORDER BY shared.value;

-- name: ListPushTargetHostPage :many
-- One page of every push target. The URI is encrypted, so the host can only be
-- compared after decryption. The qualified ORDER BY sorts by the UUID key; the
-- bare name is the text output column, which no index orders.
SELECT id::text AS id, tenant_id::text AS tenant_id, target_uri
FROM commodore.push_targets
WHERE id > sqlc.arg(after_id)::uuid
ORDER BY push_targets.id
LIMIT sqlc.arg(row_limit)::integer;

-- name: PreviewEmailBlock :one
SELECT COUNT(*)::bigint AS tenant_count,
       COALESCE((array_agg(matched.tenant_id::text ORDER BY matched.tenant_id)
           FILTER (WHERE matched.tenant_id > sqlc.arg(after_tenant_id)::uuid))[1:sqlc.arg(row_limit)::integer], '{}')::text[] AS tenant_ids
FROM (
    SELECT DISTINCT tenant_id
    FROM commodore.users
    WHERE email IS NOT NULL
      AND commodore.canonical_email(email::text) = commodore.canonical_email(sqlc.arg(address)::text)
) matched;

-- name: PreviewEmailDomainBlock :one
-- The domain and its subdomains: '.' and '/' are adjacent bytes, so the range
-- holds exactly the reversed names that continue with a dot.
SELECT COUNT(*)::bigint AS tenant_count,
       COALESCE((array_agg(matched.tenant_id::text ORDER BY matched.tenant_id)
           FILTER (WHERE matched.tenant_id > sqlc.arg(after_tenant_id)::uuid))[1:sqlc.arg(row_limit)::integer], '{}')::text[] AS tenant_ids
FROM (
    SELECT tenant_id
    FROM commodore.users
    WHERE email IS NOT NULL
      AND reverse(lower(split_part(email::text, '@', 2))) COLLATE "C" = reverse(sqlc.arg(domain)::text) COLLATE "C"
    UNION
    SELECT tenant_id
    FROM commodore.users
    WHERE email IS NOT NULL
      AND reverse(lower(split_part(email::text, '@', 2))) COLLATE "C" >= (reverse(sqlc.arg(domain)::text) || '.') COLLATE "C"
      AND reverse(lower(split_part(email::text, '@', 2))) COLLATE "C" < (reverse(sqlc.arg(domain)::text) || '/') COLLATE "C"
) matched;

-- name: PreviewWalletBlock :one
SELECT COUNT(*)::bigint AS tenant_count,
       COALESCE((array_agg(matched.tenant_id::text ORDER BY matched.tenant_id)
           FILTER (WHERE matched.tenant_id > sqlc.arg(after_tenant_id)::uuid))[1:sqlc.arg(row_limit)::integer], '{}')::text[] AS tenant_ids
FROM (
    SELECT DISTINCT tenant_id
    FROM commodore.wallet_identities
    WHERE chain_type = ANY(sqlc.arg(chain_types)::text[]) AND wallet_address = sqlc.arg(address)::text
) matched;
