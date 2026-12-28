-- name: GetAccountErasure :one
SELECT id::text AS id, state, reference, verification_method, requested_by, requested_at, media_cells, settled_blockers, started_at, progressed_at, completed_at
FROM commodore.account_erasures
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListAccountErasureServices :many
SELECT service, cell_id, stage, state, rows_deleted, rows_anonymised, rows_remaining, rows_kept, kept_until, failures,
    COALESCE(last_error, '')::text AS last_error, COALESCE(waiting_for, '')::text AS waiting_for,
    COALESCE(unconfirmed, '')::text AS unconfirmed, COALESCE(kept_outside, '')::text AS kept_outside, not_applicable, attempted_at, completed_at
FROM commodore.account_erasure_services
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY stage, service, cell_id;

-- name: CreateAccountErasure :execrows
INSERT INTO commodore.account_erasures (tenant_id, reference, verification_method, requested_by, media_cells, settled_blockers)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(reference), sqlc.arg(verification_method), sqlc.arg(requested_by), sqlc.arg(media_cells)::text[], sqlc.arg(settled_blockers)::jsonb)
ON CONFLICT (tenant_id) DO NOTHING;

-- name: SettleAccountErasureBlockers :exec
-- Adds what an operator settled after the request, for blockers that were not
-- settled before, and lets the waiting services ask again at once.
WITH settled AS (
    UPDATE commodore.account_erasures
    SET settled_blockers = settled_blockers || sqlc.arg(settled_blockers)::jsonb
    WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND state <> 'completed'
    RETURNING tenant_id
)
UPDATE commodore.account_erasure_services service
SET retry_after = NULL
FROM settled
WHERE service.tenant_id = settled.tenant_id AND service.state = 'waiting';

-- name: AddAccountErasureService :exec
INSERT INTO commodore.account_erasure_services (tenant_id, service, stage)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(service), sqlc.arg(stage)::smallint);

-- name: ClaimAccountErasureService :many
-- Platform-wide queue. Claims one call for five minutes, longer than the call
-- can take. A service waits for every service of an earlier stage.
WITH due AS (
    SELECT candidate.tenant_id, candidate.service, candidate.cell_id
    FROM commodore.account_erasure_services candidate
    WHERE candidate.state <> 'completed'
      AND (candidate.retry_after IS NULL OR candidate.retry_after <= NOW())
      AND NOT EXISTS (
          SELECT 1 FROM commodore.account_erasure_services earlier
          WHERE earlier.tenant_id = candidate.tenant_id AND earlier.stage < candidate.stage
            AND earlier.state <> 'completed'
      )
    ORDER BY candidate.attempted_at ASC NULLS FIRST, candidate.tenant_id, candidate.service, candidate.cell_id
    LIMIT 1 FOR UPDATE SKIP LOCKED
), started AS (
    UPDATE commodore.account_erasures request
    SET state = 'erasing', started_at = NOW()
    FROM due WHERE request.tenant_id = due.tenant_id AND request.state = 'requested'
)
UPDATE commodore.account_erasure_services claimed
SET attempted_at = clock_timestamp(), retry_after = NOW() + INTERVAL '5 minutes'
FROM due, commodore.account_erasures request
WHERE claimed.tenant_id = due.tenant_id AND claimed.service = due.service AND claimed.cell_id = due.cell_id
  AND request.tenant_id = claimed.tenant_id
RETURNING claimed.tenant_id::text AS tenant_id, request.id::text AS request_id, request.requested_by, claimed.service, claimed.cell_id,
    claimed.attempted_at, claimed.failures;

-- name: RecordAccountErasureResult :execrows
-- Changes nothing when another worker claimed the service meanwhile.
WITH recorded AS (
    UPDATE commodore.account_erasure_services
    SET state = CASE WHEN sqlc.arg(done)::boolean THEN 'completed'
                     WHEN sqlc.arg(waiting_for)::text <> '' THEN 'waiting' ELSE 'pending' END,
        completed_at = CASE WHEN sqlc.arg(done)::boolean THEN NOW() END,
        waiting_for = CASE WHEN sqlc.arg(done)::boolean THEN NULL ELSE NULLIF(sqlc.arg(waiting_for)::text, '') END,
        unconfirmed = COALESCE(NULLIF(sqlc.arg(unconfirmed)::text, ''), unconfirmed),
        kept_outside = COALESCE(NULLIF(sqlc.arg(kept_outside)::text, ''), kept_outside),
        not_applicable = sqlc.arg(not_applicable)::boolean,
        rows_deleted = rows_deleted + sqlc.arg(rows_deleted)::bigint,
        rows_anonymised = rows_anonymised + sqlc.arg(rows_anonymised)::bigint,
        rows_remaining = COALESCE(sqlc.narg(rows_remaining)::bigint, rows_remaining),
        rows_kept = CASE WHEN sqlc.narg(rows_remaining)::bigint IS NULL THEN rows_kept ELSE sqlc.arg(rows_kept)::bigint END,
        kept_until = CASE WHEN sqlc.narg(rows_remaining)::bigint IS NULL THEN kept_until ELSE sqlc.narg(kept_until)::timestamptz END,
        failures = 0, last_error = NULL,
        retry_after = CASE WHEN sqlc.arg(waiting_for)::text <> '' THEN NOW() + INTERVAL '5 minutes' END
    WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND service = sqlc.arg(service) AND cell_id = sqlc.arg(cell_id)
      AND attempted_at = sqlc.arg(attempted_at)
    RETURNING tenant_id
)
UPDATE commodore.account_erasures request
SET progressed_at = CASE WHEN sqlc.arg(done)::boolean OR sqlc.arg(rows_deleted)::bigint + sqlc.arg(rows_anonymised)::bigint > 0
                         THEN NOW() ELSE progressed_at END
FROM recorded WHERE request.tenant_id = recorded.tenant_id;

-- name: RecordAccountErasureFailure :exec
-- Retries after a minute, doubling up to an hour.
UPDATE commodore.account_erasure_services
SET state = 'pending', completed_at = NULL, waiting_for = NULL,
    rows_remaining = COALESCE(sqlc.narg(rows_remaining)::bigint, rows_remaining),
    last_error = sqlc.arg(failure)::text, failures = failures + 1,
    retry_after = NOW() + LEAST(INTERVAL '1 minute' * power(2, LEAST(failures, 6)), INTERVAL '1 hour')
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND service = sqlc.arg(service) AND cell_id = sqlc.arg(cell_id)
  AND attempted_at = sqlc.arg(attempted_at);

-- name: ReopenAccountErasureService :exec
-- The final recount found something of the account in a completed service. The
-- pause keeps a store that lists what it already deleted from being called
-- without end.
UPDATE commodore.account_erasure_services
SET state = 'pending', completed_at = NULL, retry_after = NOW() + INTERVAL '1 minute',
    rows_deleted = rows_deleted + sqlc.arg(rows_deleted)::bigint,
    rows_anonymised = rows_anonymised + sqlc.arg(rows_anonymised)::bigint
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND service = sqlc.arg(service) AND state = 'completed';

-- name: CompleteAccountErasure :execrows
UPDATE commodore.account_erasures request
SET state = 'completed', completed_at = NOW(), progressed_at = NOW()
WHERE request.tenant_id = sqlc.arg(tenant_id)::uuid AND request.state = 'erasing'
  AND NOT EXISTS (
      SELECT 1 FROM commodore.account_erasure_services open
      WHERE open.tenant_id = request.tenant_id AND open.state <> 'completed'
  );

-- name: CountOpenAccountErasures :one
-- Platform-wide queue metric. A request is stalled after a week in which no
-- service erased a row or finished.
SELECT COUNT(*) AS open, COUNT(*) FILTER (WHERE progressed_at < NOW() - INTERVAL '7 days') AS stalled
FROM commodore.account_erasures
WHERE state <> 'completed';

-- name: ListTenantAbuseHolds :many
-- Decisions about abuse that erasing the account would end, one row for each,
-- with the ID that tells it from others of its kind. A blocklist entry counts
-- when it came from the account or names one of its wallets, mailboxes or cards.
-- A block that closing the account placed is no such decision.
SELECT 'suspended'::text AS kind, ''::text AS id, 'an operator suspended the account'::text AS detail
FROM commodore.tenant_account_states account
WHERE account.tenant_id = sqlc.arg(tenant_id)::uuid AND account.suspended_at IS NOT NULL
UNION ALL
SELECT 'contained'::text, block.stream_id::text, 'an operator blocked this stream'::text
FROM commodore.stream_operator_blocks block
WHERE block.tenant_id = sqlc.arg(tenant_id)::uuid
UNION ALL
SELECT 'watched'::text, ''::text, ('an operator watches the account until ' || to_char(watch.expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD'))::text
FROM commodore.tenant_watches watch
WHERE watch.tenant_id = sqlc.arg(tenant_id)::uuid AND watch.expires_at > NOW()
UNION ALL
SELECT 'blocklisted'::text, entry.id::text, ('an operator blocked this ' || replace(entry.entry_type, '_', ' '))::text
FROM commodore.platform_blocklist entry
WHERE commodore.blocklist_cause(entry.cause, entry.entry_type, entry.reason) = 'abuse' AND (entry.expires_at IS NULL OR entry.expires_at > NOW())
  AND (entry.source_tenant_id = sqlc.arg(tenant_id)::uuid
    OR (entry.entry_type = 'card_fingerprint' AND entry.value = ANY(sqlc.arg(card_fingerprints)::text[]))
    OR (entry.entry_type = 'wallet_address' AND lower(entry.value) IN (
        SELECT lower(wallet.wallet_address::text) FROM commodore.wallet_identities wallet WHERE wallet.tenant_id = sqlc.arg(tenant_id)::uuid))
    OR (entry.entry_type = 'email' AND entry.value IN (
        SELECT commodore.canonical_email(u.email::text) FROM commodore.users u WHERE u.tenant_id = sqlc.arg(tenant_id)::uuid AND u.email IS NOT NULL)))
ORDER BY kind, id;

-- name: ListTenantUserAddresses :many
SELECT lower(email::text)::text AS address
FROM commodore.users
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND COALESCE(email::text, '') <> ''
ORDER BY address;

-- name: ListAddressesOfOtherTenants :many
-- Which of the addresses are the sign-in of a user of another tenant.
SELECT lower(email::text)::text AS address
FROM commodore.users
WHERE tenant_id <> sqlc.arg(tenant_id)::text::uuid AND lower(email::text) = ANY(sqlc.arg(addresses)::text[]);
