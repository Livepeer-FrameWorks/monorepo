-- name: GetAccountErasure :one
SELECT id::text AS id, state, reference, verification_method, requested_by, requested_at, media_cells, settled_blockers, started_at, progressed_at, completed_at,
    fenced_at, repeated_at, COALESCE(repeated_by, '')::text AS repeated_by
FROM commodore.account_erasures
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListAccountErasureServices :many
SELECT service, cell_id, stage, state, rows_deleted, rows_anonymised, rows_remaining, rows_kept, kept_until, failures,
    COALESCE(last_error, '')::text AS last_error, COALESCE(waiting_for, '')::text AS waiting_for,
    COALESCE(unconfirmed, '')::text AS unconfirmed, COALESCE(kept_outside, '')::text AS kept_outside, not_applicable,
    needs_confirmation, kept_next, attempted_at, completed_at
FROM commodore.account_erasure_services
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
ORDER BY stage, service, cell_id;

-- name: CreateAccountErasure :execrows
INSERT INTO commodore.account_erasures (tenant_id, reference, verification_method, requested_by, media_cells, settled_blockers)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(reference), sqlc.arg(verification_method), sqlc.arg(requested_by), sqlc.arg(media_cells)::text[], sqlc.arg(settled_blockers)::jsonb)
ON CONFLICT (tenant_id) DO NOTHING;

-- name: LockAccountErasure :one
-- Settling and repeating read the request, decide and write in one transaction.
SELECT state, settled_blockers
FROM commodore.account_erasures
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
FOR UPDATE;

-- name: SettleAccountErasureBlockers :exec
-- Stores what an operator settled or confirmed after the request, and lets the
-- waiting services ask again at once.
WITH settled AS (
    UPDATE commodore.account_erasures
    SET settled_blockers = sqlc.arg(settled_blockers)::jsonb
    WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND state <> 'completed'
    RETURNING tenant_id
)
UPDATE commodore.account_erasure_services service
SET retry_after = NULL
FROM settled
WHERE service.tenant_id = settled.tenant_id AND service.state = 'waiting';

-- name: RepeatAccountErasure :exec
-- Starts a recorded erasure again. Consumers keep refusing events of the account.
UPDATE commodore.account_erasures
SET state = 'requested', started_at = NULL, completed_at = NULL, progressed_at = NOW(),
    settled_blockers = sqlc.arg(settled_blockers)::jsonb, repeated_at = NOW(), repeated_by = sqlc.arg(repeated_by)::text,
    media_cells = ARRAY(SELECT DISTINCT cell FROM unnest(media_cells || sqlc.arg(media_cells)::text[]) AS cell ORDER BY cell)
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: RepeatAccountErasureService :exec
-- Keeps what earlier runs deleted and what nobody could confirm.
INSERT INTO commodore.account_erasure_services AS step (tenant_id, service, stage)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(service), sqlc.arg(stage)::smallint)
ON CONFLICT (tenant_id, service, cell_id) DO UPDATE
SET stage = EXCLUDED.stage, state = 'pending', completed_at = NULL, retry_after = NULL, resume_at = '', kept_next = NULL, recheck_at = NULL, found_at = NULL,
    needs_confirmation = false, failures = 0, last_error = NULL, waiting_for = NULL;

-- name: AddAccountErasureService :exec
INSERT INTO commodore.account_erasure_services (tenant_id, service, stage)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(service), sqlc.arg(stage)::smallint);

-- name: ClaimAccountErasureService :many
-- Platform-wide queue. Claims one call for five minutes, longer than the call
-- can take. A service waits for every service of an earlier stage, and the
-- recount also until every consumer had time to read that the account is erased.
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
      AND (candidate.stage <> sqlc.arg(recount_stage)::smallint OR EXISTS (
          SELECT 1 FROM commodore.account_erasures fenced
          WHERE fenced.tenant_id = candidate.tenant_id
            AND fenced.fenced_at <= NOW() - make_interval(secs => sqlc.arg(fence_seconds)::float8)
      ))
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
    claimed.attempted_at, claimed.failures, claimed.resume_at;

-- name: ClaimKeptErasureRows :many
-- Platform-wide queue. Claims a completed service whose first kept rows have
-- reached their date.
WITH due AS (
    SELECT candidate.tenant_id, candidate.service, candidate.cell_id
    FROM commodore.account_erasure_services candidate
    WHERE candidate.state = 'completed' AND candidate.kept_next <= NOW()
      AND (candidate.retry_after IS NULL OR candidate.retry_after <= NOW())
    ORDER BY candidate.kept_next, candidate.tenant_id, candidate.service, candidate.cell_id
    LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE commodore.account_erasure_services claimed
SET attempted_at = clock_timestamp(), retry_after = NOW() + INTERVAL '5 minutes'
FROM due, commodore.account_erasures request
WHERE claimed.tenant_id = due.tenant_id AND claimed.service = due.service AND claimed.cell_id = due.cell_id
  AND request.tenant_id = claimed.tenant_id
RETURNING claimed.tenant_id::text AS tenant_id, request.id::text AS request_id, request.requested_by, claimed.service, claimed.cell_id,
    claimed.attempted_at, claimed.failures, claimed.resume_at;

-- name: ClaimErasureRecheck :many
-- Platform-wide queue. Claims a service of a completed request that is due to be
-- asked once more.
WITH due AS (
    SELECT candidate.tenant_id, candidate.service, candidate.cell_id
    FROM commodore.account_erasure_services candidate
    WHERE candidate.state = 'completed' AND candidate.recheck_at <= NOW()
      AND (candidate.retry_after IS NULL OR candidate.retry_after <= NOW())
    ORDER BY candidate.recheck_at, candidate.tenant_id, candidate.service, candidate.cell_id
    LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE commodore.account_erasure_services claimed
SET attempted_at = clock_timestamp(), retry_after = NOW() + INTERVAL '5 minutes'
FROM due, commodore.account_erasures request
WHERE claimed.tenant_id = due.tenant_id AND claimed.service = due.service AND claimed.cell_id = due.cell_id
  AND request.tenant_id = claimed.tenant_id
RETURNING claimed.tenant_id::text AS tenant_id, request.id::text AS request_id, request.requested_by, claimed.service, claimed.cell_id,
    claimed.attempted_at, claimed.failures, claimed.resume_at;

-- name: FenceAccountErasure :execrows
-- Consumers learn to drop events of the account from now on, once every service of the
-- stages before the recount has erased it.
UPDATE commodore.account_erasures request
SET fenced_at = NOW()
WHERE request.tenant_id = sqlc.arg(tenant_id)::uuid AND request.fenced_at IS NULL AND request.state = 'erasing'
  AND NOT EXISTS (
      SELECT 1 FROM commodore.account_erasure_services open
      WHERE open.tenant_id = request.tenant_id AND open.stage < sqlc.arg(recount_stage)::smallint AND open.state <> 'completed'
  );

-- name: ListErasedTenants :many
-- Platform-wide: the accounts whose events consumers drop.
SELECT tenant_id::text AS tenant_id
FROM commodore.account_erasures
WHERE fenced_at IS NOT NULL
ORDER BY tenant_id;

-- name: IsAccountErasureOpen :one
-- A completed request is open again while rows it kept have reached their date,
-- and while a service is due to be asked once more.
SELECT EXISTS (
    SELECT 1 FROM commodore.account_erasures request
    WHERE request.tenant_id = sqlc.arg(tenant_id)::uuid AND request.id = sqlc.arg(id)::uuid
      AND (request.state <> 'completed' OR EXISTS (
          SELECT 1 FROM commodore.account_erasure_services service
          WHERE service.tenant_id = request.tenant_id AND (service.kept_next <= NOW() OR service.recheck_at <= NOW())
      ))
)::boolean;

-- name: RecordAccountErasureResult :execrows
-- Changes nothing when another worker claimed the service meanwhile. A completed
-- service that deletes rows whose date passed stays completed, and is due until
-- it has deleted all of them. So does one whose recheck finds something, which is
-- asked again after a minute until it finds nothing.
WITH recorded AS (
    UPDATE commodore.account_erasure_services
    SET state = CASE WHEN sqlc.arg(done)::boolean OR state = 'completed' THEN 'completed'
                     WHEN sqlc.arg(waiting_for)::text <> '' THEN 'waiting' ELSE 'pending' END,
        completed_at = CASE WHEN state = 'completed' THEN completed_at WHEN sqlc.arg(done)::boolean THEN NOW() END,
        waiting_for = CASE WHEN sqlc.arg(done)::boolean THEN NULL ELSE NULLIF(sqlc.arg(waiting_for)::text, '') END,
        unconfirmed = COALESCE(NULLIF(sqlc.arg(unconfirmed)::text, ''), unconfirmed),
        kept_outside = COALESCE(NULLIF(sqlc.arg(kept_outside)::text, ''), kept_outside),
        not_applicable = sqlc.arg(not_applicable)::boolean,
        needs_confirmation = sqlc.arg(needs_confirmation)::boolean,
        resume_at = sqlc.arg(resume_at)::text,
        rows_deleted = rows_deleted + sqlc.arg(rows_deleted)::bigint,
        rows_anonymised = rows_anonymised + sqlc.arg(rows_anonymised)::bigint,
        rows_remaining = CASE WHEN state = 'completed' THEN rows_remaining ELSE COALESCE(sqlc.narg(rows_remaining)::bigint, rows_remaining) END,
        rows_kept = CASE WHEN sqlc.narg(rows_remaining)::bigint IS NULL OR (state = 'completed' AND NOT sqlc.arg(done)::boolean) THEN rows_kept ELSE sqlc.arg(rows_kept)::bigint END,
        kept_until = CASE WHEN sqlc.narg(rows_remaining)::bigint IS NULL OR (state = 'completed' AND NOT sqlc.arg(done)::boolean) THEN kept_until ELSE sqlc.narg(kept_until)::timestamptz END,
        kept_next = CASE WHEN sqlc.arg(done)::boolean THEN sqlc.narg(kept_next)::timestamptz ELSE kept_next END,
        recheck_at = CASE WHEN sqlc.arg(recheck)::boolean AND sqlc.arg(done)::boolean AND sqlc.arg(rows_deleted)::bigint + sqlc.arg(rows_anonymised)::bigint = 0
                          THEN NOW() + make_interval(secs => sqlc.arg(recheck_seconds)::float8) ELSE recheck_at END,
        found_at = CASE WHEN NOT sqlc.arg(recheck)::boolean THEN found_at
                        WHEN sqlc.arg(rows_deleted)::bigint + sqlc.arg(rows_anonymised)::bigint > 0 THEN COALESCE(found_at, NOW())
                        WHEN sqlc.arg(done)::boolean THEN NULL ELSE found_at END,
        failures = 0, last_error = NULL,
        retry_after = CASE WHEN sqlc.arg(waiting_for)::text <> '' THEN NOW() + CASE WHEN state = 'completed' THEN INTERVAL '1 hour' ELSE INTERVAL '5 minutes' END
                           WHEN sqlc.arg(recheck)::boolean AND sqlc.arg(rows_deleted)::bigint + sqlc.arg(rows_anonymised)::bigint > 0 THEN NOW() + INTERVAL '1 minute' END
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
SET state = CASE WHEN state = 'completed' THEN state ELSE 'pending' END, waiting_for = NULL,
    rows_remaining = CASE WHEN state = 'completed' THEN rows_remaining ELSE COALESCE(sqlc.narg(rows_remaining)::bigint, rows_remaining) END,
    last_error = sqlc.arg(failure)::text, failures = failures + 1,
    retry_after = NOW() + LEAST(INTERVAL '1 minute' * power(2, LEAST(failures, 6)), INTERVAL '1 hour')
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND service = sqlc.arg(service) AND cell_id = sqlc.arg(cell_id)
  AND attempted_at = sqlc.arg(attempted_at);

-- name: ReopenAccountErasureService :exec
-- The final recount found something of the account in a completed service. The
-- pause keeps a store that lists what it already deleted from being called
-- without end.
UPDATE commodore.account_erasure_services
SET state = 'pending', completed_at = NULL, kept_next = NULL, resume_at = '', retry_after = NOW() + INTERVAL '1 minute',
    rows_deleted = rows_deleted + sqlc.arg(rows_deleted)::bigint,
    rows_anonymised = rows_anonymised + sqlc.arg(rows_anonymised)::bigint
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND service = sqlc.arg(service) AND state = 'completed';

-- name: CompleteAccountErasure :execrows
-- What only a person can confirm needs a confirmation by name that a later run
-- did not supersede. The services that can receive late events are asked again
-- after recheck_seconds.
WITH completed AS (
    UPDATE commodore.account_erasures request
    SET state = 'completed', completed_at = NOW(), progressed_at = NOW()
    WHERE request.tenant_id = sqlc.arg(tenant_id)::uuid AND request.state = 'erasing'
      AND NOT EXISTS (
          SELECT 1 FROM commodore.account_erasure_services open
          WHERE open.tenant_id = request.tenant_id AND (open.state <> 'completed' OR open.needs_confirmation AND NOT EXISTS (
              SELECT 1 FROM jsonb_array_elements(request.settled_blockers) AS settled
              WHERE settled->>'blocker' = open.service AND NOT settled ? 'superseded_at'
          ))
      )
    RETURNING request.tenant_id
)
UPDATE commodore.account_erasure_services service
SET recheck_at = NOW() + make_interval(secs => sqlc.arg(recheck_seconds)::float8)
FROM completed
WHERE service.tenant_id = completed.tenant_id AND service.service = ANY(sqlc.arg(rechecked)::text[]);

-- name: CountOpenAccountErasures :one
-- Platform-wide queue metric. A completed request counts as open while something
-- that a recheck found is left. A request is stalled after a week in which no
-- service erased a row or finished, or in which a recheck got no clean answer.
SELECT COUNT(*) FILTER (WHERE request.state <> 'completed' OR rechecks.found) AS open,
    COUNT(*) FILTER (WHERE (request.state <> 'completed' AND request.progressed_at < NOW() - INTERVAL '7 days') OR rechecks.overdue) AS stalled
FROM commodore.account_erasures request
LEFT JOIN (
    SELECT service.tenant_id, bool_or(service.found_at IS NOT NULL) AS found,
        COALESCE(bool_or(service.recheck_at < NOW() - INTERVAL '7 days' OR service.found_at < NOW() - INTERVAL '7 days'), false) AS overdue
    FROM commodore.account_erasure_services service
    WHERE service.found_at IS NOT NULL OR service.recheck_at < NOW() - INTERVAL '7 days'
    GROUP BY service.tenant_id
) rechecks ON rechecks.tenant_id = request.tenant_id;

-- name: ListTenantAbuseHolds :many
-- Decisions about abuse that erasing the account would end, one row for each,
-- with an ID of that very decision, so that settling it settles no later one of
-- its kind. An entry that is added again keeps its row, so its reason, author and
-- end belong to the ID. A blocklist entry counts when it came from the
-- account or names one of its wallets, mailboxes or cards.
-- A block that closing the account placed is no such decision.
SELECT 'suspended'::text AS kind, account.suspension_revision::text AS id, 'an operator suspended the account'::text AS detail
FROM commodore.tenant_account_states account
WHERE account.tenant_id = sqlc.arg(tenant_id)::uuid AND account.suspended_at IS NOT NULL
UNION ALL
SELECT 'contained'::text, (block.stream_id::text || '/' || trunc(extract(epoch FROM block.blocked_at))::bigint::text)::text, 'an operator blocked this stream'::text
FROM commodore.stream_operator_blocks block
WHERE block.tenant_id = sqlc.arg(tenant_id)::uuid
UNION ALL
SELECT 'watched'::text, trunc(extract(epoch FROM watch.added_at))::bigint::text, ('an operator watches the account until ' || to_char(watch.expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD'))::text
FROM commodore.tenant_watches watch
WHERE watch.tenant_id = sqlc.arg(tenant_id)::uuid AND watch.expires_at > NOW()
UNION ALL
SELECT 'blocklisted'::text, (entry.id::text || '/' || left(md5(concat_ws(' ', entry.reason, entry.created_by, extract(epoch FROM entry.expires_at))), 8))::text, ('an operator blocked this ' || replace(entry.entry_type, '_', ' '))::text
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
SELECT lower(btrim(email::text))::text AS address
FROM commodore.users
WHERE tenant_id = sqlc.arg(tenant_id)::text::uuid AND COALESCE(btrim(email::text), '') <> ''
ORDER BY address;

-- name: ListAddressesOfOtherTenants :many
-- Which of the addresses Commodore also holds for another account, as a sign-in
-- or as one that a user is about to add.
SELECT lower(btrim(email::text))::text AS address
FROM commodore.users
WHERE tenant_id <> sqlc.arg(tenant_id)::text::uuid AND lower(btrim(email::text)) = ANY(sqlc.arg(addresses)::text[])
UNION
SELECT lower(btrim(email))::text
FROM commodore.email_link_requests
WHERE tenant_id <> sqlc.arg(tenant_id)::text::uuid AND lower(btrim(email)) = ANY(sqlc.arg(addresses)::text[])
ORDER BY address;
