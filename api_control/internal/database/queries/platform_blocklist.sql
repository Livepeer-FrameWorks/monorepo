-- name: InsertBlocklistEntry :one
-- An email entry is stored as the mailbox it delivers to, so a +tag or
-- Gmail-dot variant matches the same entry. Returns no row when the
-- (entry_type, value) entry already exists.
INSERT INTO commodore.platform_blocklist (entry_type, value, reason, created_by, expires_at, source_tenant_id, cause)
VALUES (
    sqlc.arg(entry_type)::text,
    CASE WHEN sqlc.arg(entry_type)::text = 'email'
         THEN commodore.canonical_email(sqlc.arg(value)::text)
         ELSE sqlc.arg(value)::text END,
    sqlc.arg(reason)::text,
    sqlc.arg(created_by)::text,
    sqlc.narg(expires_at)::timestamptz,
    sqlc.narg(source_tenant_id)::uuid,
    sqlc.arg(cause)::text
)
ON CONFLICT (entry_type, value) DO NOTHING
RETURNING id::text, entry_type, value, reason, created_by, created_at, expires_at, source_tenant_id, commodore.blocklist_cause(cause, entry_type, reason)::text AS cause;

-- name: UpdateBlocklistEntry :one
-- Re-adding an existing entry replaces its reason, cause and expiry and keeps
-- its source tenant unless a new one is named.
UPDATE commodore.platform_blocklist
SET reason = sqlc.arg(reason)::text,
    created_by = sqlc.arg(created_by)::text,
    expires_at = sqlc.narg(expires_at)::timestamptz,
    cause = sqlc.arg(cause)::text,
    source_tenant_id = COALESCE(sqlc.narg(source_tenant_id)::uuid, source_tenant_id)
WHERE entry_type = sqlc.arg(entry_type)::text
  AND value = CASE WHEN sqlc.arg(entry_type)::text = 'email'
                   THEN commodore.canonical_email(sqlc.arg(value)::text)
                   ELSE sqlc.arg(value)::text END
RETURNING id::text, entry_type, value, reason, created_by, created_at, expires_at, source_tenant_id, commodore.blocklist_cause(cause, entry_type, reason)::text AS cause;

-- name: LinkBlockedWalletToClosedTenant :exec
-- Closing an account unbinds its wallets. An operator's block of one that names
-- no tenant then records the account, so it still counts as a decision about it.
UPDATE commodore.platform_blocklist
SET source_tenant_id = sqlc.arg(tenant_id)::uuid
WHERE id = sqlc.arg(id)::uuid AND source_tenant_id IS NULL AND commodore.blocklist_cause(cause, entry_type, reason) = 'abuse';

-- name: DeleteBlocklistEntry :one
DELETE FROM commodore.platform_blocklist
WHERE id = sqlc.arg(id)::uuid
RETURNING id::text, entry_type, value, reason, created_by, created_at, expires_at, source_tenant_id, commodore.blocklist_cause(cause, entry_type, reason)::text AS cause;

-- name: RecordBlocklistAudit :exec
INSERT INTO commodore.platform_blocklist_audit (entry_id, entry_type, value, action, actor, reason, expires_at, source_tenant_id, cause)
VALUES (sqlc.arg(entry_id)::uuid, sqlc.arg(entry_type)::text, sqlc.arg(value)::text, sqlc.arg(action)::text,
        sqlc.arg(actor)::text, sqlc.arg(reason)::text, sqlc.narg(expires_at)::timestamptz, sqlc.narg(source_tenant_id)::uuid,
        sqlc.arg(cause)::text);

-- name: ListBlocklistEntries :many
-- Newest first. entry_type '' lists every type; expired entries are listed
-- only when include_expired is set.
SELECT id::text, entry_type, value, reason, created_by, created_at, expires_at, source_tenant_id, commodore.blocklist_cause(cause, entry_type, reason)::text AS cause,
       COALESCE(hits.hit_count, 0)::bigint AS hit_count, hits.last_hit_at
FROM commodore.platform_blocklist
LEFT JOIN commodore.platform_blocklist_hits hits ON hits.entry_id = platform_blocklist.id
WHERE (sqlc.arg(entry_type)::text = '' OR entry_type = sqlc.arg(entry_type)::text)
  AND (sqlc.arg(include_expired)::boolean OR expires_at IS NULL OR expires_at > NOW())
  AND (sqlc.narg(before_at)::timestamptz IS NULL
       OR (created_at <= sqlc.narg(before_at)::timestamptz
           AND (created_at < sqlc.narg(before_at)::timestamptz OR id < sqlc.arg(before_id)::uuid)))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::integer;

-- name: AddBlocklistHits :exec
-- Adds one batch of refusals, one element per entry. Rows are written in entry
-- order, so two batches cannot deadlock; an entry removed meanwhile is skipped.
INSERT INTO commodore.platform_blocklist_hits AS hits (entry_id, hit_count, last_hit_at)
SELECT entry.id, batch.hit_count, to_timestamp(batch.last_hit_ms / 1000.0)
FROM (SELECT unnest(sqlc.arg(entry_ids)::uuid[]) AS entry_id,
             unnest(sqlc.arg(hit_counts)::bigint[]) AS hit_count,
             unnest(sqlc.arg(last_hits_ms)::bigint[]) AS last_hit_ms) AS batch
JOIN commodore.platform_blocklist entry ON entry.id = batch.entry_id
ORDER BY entry.id
ON CONFLICT (entry_id) DO UPDATE
SET hit_count = hits.hit_count + EXCLUDED.hit_count,
    last_hit_at = GREATEST(hits.last_hit_at, EXCLUDED.last_hit_at);

-- name: ListActiveBlocklistValues :many
-- One page of the unexpired entries of one type after after_value, in value
-- order, for matching that the database cannot express by equality: networks
-- and host suffixes. The page walks uq_platform_blocklist_entry, so a read
-- costs its page and not the size of the blocklist.
SELECT id::text, entry_type, value
FROM commodore.platform_blocklist
WHERE entry_type = sqlc.arg(entry_type)::text
  AND value > sqlc.arg(after_value)::text
  AND (expires_at IS NULL OR expires_at > NOW())
ORDER BY value
LIMIT sqlc.arg(row_limit)::integer;

-- name: FindActiveBlocklistEntry :one
-- The unexpired entry of this exact type and canonical value. An email value
-- is compared as the mailbox it delivers to.
SELECT id::text, entry_type, value, reason, created_by, created_at, expires_at, source_tenant_id, commodore.blocklist_cause(cause, entry_type, reason)::text AS cause
FROM commodore.platform_blocklist
WHERE entry_type = sqlc.arg(entry_type)::text
  AND value = CASE WHEN sqlc.arg(entry_type)::text = 'email'
                   THEN commodore.canonical_email(sqlc.arg(value)::text)
                   ELSE sqlc.arg(value)::text END
  AND (expires_at IS NULL OR expires_at > NOW());

-- name: FindBlockedEmailEntries :many
-- The unexpired email entry for the address's mailbox, any email_domain entry
-- for its domain or a parent domain, and every entry that is not ASCII. Those
-- were stored before names were normalized, so the caller compares them.
SELECT id::text, entry_type, value,
       COALESCE(commodore.canonical_email(sqlc.arg(address)::text), '')::text AS mailbox
FROM commodore.platform_blocklist
WHERE (expires_at IS NULL OR expires_at > NOW())
  AND ((entry_type = 'email' AND value = commodore.canonical_email(sqlc.arg(address)::text))
    OR (entry_type = 'email_domain' AND value = ANY(sqlc.arg(domains)::text[]))
    OR (entry_type IN ('email', 'email_domain') AND value ~ '[^ -~]'))
ORDER BY entry_type;

-- name: ListTenantBlockableIdentifiers :many
-- A tenant's wallet addresses and mailboxes, for blocking with its suspension.
SELECT 'wallet_address'::text AS entry_type, w.wallet_address::text AS value
FROM commodore.wallet_identities w
WHERE w.tenant_id = sqlc.arg(tenant_id)::uuid
UNION
SELECT 'email'::text AS entry_type, commodore.canonical_email(u.email::text)::text AS value
FROM commodore.users u
WHERE u.tenant_id = sqlc.arg(tenant_id)::uuid
  AND u.email IS NOT NULL
  AND commodore.canonical_email(u.email::text) IS NOT NULL;

-- name: ListTenantWalletAddresses :many
SELECT wallet_address::text
FROM commodore.wallet_identities
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY wallet_address;

-- name: SetSignupNetworkList :one
INSERT INTO commodore.signup_network_lists AS list (name, networks, reason, updated_by, expires_at)
VALUES (sqlc.arg(name)::text, sqlc.arg(networks)::text[], sqlc.arg(reason)::text, sqlc.arg(updated_by)::text, sqlc.arg(expires_at)::timestamptz)
ON CONFLICT (name) DO UPDATE
SET networks = EXCLUDED.networks, reason = EXCLUDED.reason, updated_by = EXCLUDED.updated_by,
    updated_at = NOW(), expires_at = EXCLUDED.expires_at
RETURNING id::text, name, cardinality(networks)::integer AS network_count, reason, updated_by, updated_at, expires_at;

-- name: ListSignupNetworkLists :many
-- Expired lists are included, so an operator sees that one needs a refresh.
SELECT id::text, name, cardinality(networks)::integer AS network_count, reason, updated_by, updated_at, expires_at
FROM commodore.signup_network_lists
ORDER BY name;

-- name: DeleteSignupNetworkList :one
DELETE FROM commodore.signup_network_lists
WHERE name = sqlc.arg(name)::text
RETURNING id::text, name, cardinality(networks)::integer AS network_count, reason, updated_by, updated_at, expires_at;

-- name: FindSignupNetworkList :one
-- The unexpired list with a network that contains the address.
SELECT list.name
FROM commodore.signup_network_lists list
WHERE list.expires_at > NOW()
  AND EXISTS (SELECT 1 FROM unnest(list.networks) AS network WHERE network::cidr >>= sqlc.arg(address)::text::inet)
ORDER BY list.name
LIMIT 1;
