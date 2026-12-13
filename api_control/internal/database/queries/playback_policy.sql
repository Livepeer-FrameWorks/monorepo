-- name: GetStreamWebhookSecret :one
SELECT playback_webhook_secret_enc
FROM commodore.streams
WHERE id::text = sqlc.arg(target_id)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: GetVODWebhookSecret :one
SELECT playback_webhook_secret_enc
FROM commodore.vod_assets
WHERE (id::text = sqlc.arg(target_id) OR vod_hash = sqlc.arg(target_id))
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: GetClipWebhookSecret :one
SELECT playback_webhook_secret_enc
FROM commodore.clips
WHERE (id::text = sqlc.arg(target_id) OR clip_hash = sqlc.arg(target_id))
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: SetStreamPlaybackPolicy :one
-- Runs first in a stream policy change. Its row lock serializes the change with
-- recording registration, chapter minting and clip creation, and the statements
-- after it take new snapshots, so they see every row those writers committed.
UPDATE commodore.streams
SET requires_auth = sqlc.arg(requires_auth),
    playback_policy = sqlc.arg(playback_policy)::text::jsonb,
    playback_webhook_secret_enc = sqlc.narg(webhook_secret),
    updated_at = NOW()
WHERE id = sqlc.arg(stream_id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid
RETURNING id::text;

-- name: SetStreamRecordingsPlaybackPolicy :many
-- An ordinary change reaches recordings that are still capturing, a state
-- Foghorn projects (NULL before the first projection), and recordings with no
-- policy of their own, which follow the stream.
UPDATE commodore.dvr_recordings AS dvr
SET requires_auth = sqlc.arg(requires_auth),
    playback_policy = sqlc.arg(playback_policy)::text::jsonb,
    playback_webhook_secret_enc = sqlc.narg(webhook_secret),
    playback_authority_ready = TRUE
WHERE dvr.stream_id = sqlc.arg(stream_id)::uuid
  AND dvr.tenant_id = sqlc.arg(tenant_id)::uuid
  AND (sqlc.arg(apply_to_existing)::boolean
       OR NOT dvr.playback_authority_ready
       OR (dvr.ended_at IS NULL
           AND COALESCE(dvr.lifecycle_status, 'requested') IN ('requested', 'starting', 'recording', 'stopping')))
  AND COALESCE(dvr.lifecycle_status, '') <> 'deleted'
  AND NOT EXISTS (
      SELECT 1 FROM commodore.artifact_catalog_tombstones AS tombstone
      WHERE tombstone.tenant_id = dvr.tenant_id AND tombstone.kind = 'dvr'
        AND tombstone.artifact_hash = dvr.dvr_hash)
RETURNING dvr.dvr_hash;

-- name: SetRecordingPlaybackPolicy :one
UPDATE commodore.dvr_recordings AS dvr
SET requires_auth = sqlc.arg(requires_auth),
    playback_policy = sqlc.arg(playback_policy)::text::jsonb,
    playback_webhook_secret_enc = sqlc.narg(webhook_secret),
    playback_authority_ready = TRUE
WHERE (dvr.id::text = sqlc.arg(target_id) OR dvr.dvr_hash = sqlc.arg(target_id))
  AND dvr.tenant_id = sqlc.arg(tenant_id)::uuid
  AND COALESCE(dvr.lifecycle_status, '') <> 'deleted'
  AND NOT EXISTS (
      SELECT 1 FROM commodore.artifact_catalog_tombstones AS tombstone
      WHERE tombstone.tenant_id = dvr.tenant_id AND tombstone.kind = 'dvr'
        AND tombstone.artifact_hash = dvr.dvr_hash)
RETURNING dvr.dvr_hash, dvr.id::text AS id;

-- The statements below find rows by key in materialized steps and filter by
-- tenant_id after them. Without statistics YugabyteDB otherwise reads a whole
-- tenant for every chapter. ARRAY(SELECT ...) keeps a long list a key lookup.

-- name: ListRecordingChapterHashes :many
WITH keyed AS MATERIALIZED (
    SELECT artifact_hash, tenant_id FROM commodore.dvr_chapter_playback
    WHERE dvr_hash = ANY(ARRAY(SELECT unnest(sqlc.arg(dvr_hashes)::text[])))
)
SELECT artifact_hash FROM keyed WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListUnownedStreamChapters :many
-- The stream's chapters that no recording row decides: a chapter with no link
-- follows the stream, and one whose recording row is gone fails closed.
WITH mine AS MATERIALIZED (
    SELECT vod_hash FROM commodore.vod_assets
    WHERE stream_id = sqlc.arg(stream_id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid
      AND origin_type = 'dvr_chapter'
), keyed_links AS MATERIALIZED (
    SELECT artifact_hash, dvr_hash, tenant_id FROM commodore.dvr_chapter_playback
    WHERE artifact_hash = ANY(ARRAY(SELECT vod_hash FROM mine))
), links AS MATERIALIZED (
    SELECT artifact_hash, dvr_hash FROM keyed_links
    WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND dvr_hash IS NOT NULL
), keyed_recordings AS MATERIALIZED (
    SELECT dvr_hash, tenant_id FROM commodore.dvr_recordings
    WHERE dvr_hash = ANY(ARRAY(SELECT DISTINCT dvr_hash FROM links))
), gone AS MATERIALIZED (
    SELECT dvr_hash FROM links
    EXCEPT
    SELECT dvr_hash FROM keyed_recordings WHERE tenant_id = sqlc.arg(tenant_id)::uuid
), unlinked AS MATERIALIZED (
    SELECT vod_hash FROM mine EXCEPT SELECT artifact_hash FROM links
)
SELECT vod_hash::text AS vod_hash, FALSE::boolean AS recording_missing FROM unlinked
UNION ALL
SELECT artifact_hash::text, TRUE FROM links
WHERE dvr_hash = ANY(ARRAY(SELECT dvr_hash FROM gone));

-- name: SetChaptersPlaybackPolicy :execrows
WITH wanted AS MATERIALIZED (
    SELECT unnest(sqlc.arg(hashes)::text[]) AS vod_hash
), live AS MATERIALIZED (
    SELECT vod_hash FROM wanted
    EXCEPT
    SELECT artifact_hash FROM commodore.artifact_catalog_tombstones
    WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND kind = 'vod'
      AND artifact_hash = ANY(ARRAY(SELECT vod_hash FROM wanted))
), keyed AS MATERIALIZED (
    SELECT id FROM commodore.vod_assets WHERE vod_hash = ANY(ARRAY(SELECT vod_hash FROM live))
)
UPDATE commodore.vod_assets
SET requires_auth = sqlc.arg(requires_auth),
    playback_policy = sqlc.narg(playback_policy)::text::jsonb,
    playback_webhook_secret_enc = sqlc.narg(webhook_secret),
    updated_at = NOW()
WHERE id = ANY(ARRAY(SELECT id FROM keyed))
  AND tenant_id = sqlc.arg(tenant_id)::uuid
  AND origin_type = 'dvr_chapter'
  AND COALESCE(lifecycle_status, '') <> 'deleted';

-- name: SetStreamClipsPlaybackPolicy :execrows
WITH mine AS MATERIALIZED (
    SELECT id, clip_hash FROM commodore.clips
    WHERE stream_id = sqlc.arg(stream_id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid
      AND COALESCE(lifecycle_status, '') <> 'deleted'
), live AS MATERIALIZED (
    SELECT clip_hash FROM mine
    EXCEPT
    SELECT artifact_hash FROM commodore.artifact_catalog_tombstones
    WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND kind = 'clip'
      AND artifact_hash = ANY(ARRAY(SELECT clip_hash FROM mine))
), keyed AS MATERIALIZED (
    SELECT id FROM commodore.clips WHERE clip_hash = ANY(ARRAY(SELECT clip_hash FROM live))
)
UPDATE commodore.clips
SET requires_auth = sqlc.arg(requires_auth),
    playback_policy = sqlc.arg(playback_policy)::text::jsonb,
    playback_webhook_secret_enc = sqlc.narg(webhook_secret),
    updated_at = NOW()
WHERE id = ANY(ARRAY(SELECT id FROM keyed)) AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: SetVODPlaybackPolicy :one
UPDATE commodore.vod_assets AS v
SET requires_auth = sqlc.arg(requires_auth),
    playback_policy = sqlc.arg(playback_policy)::text::jsonb,
    playback_webhook_secret_enc = sqlc.narg(webhook_secret),
    updated_at = NOW()
WHERE (v.id::text = sqlc.arg(target_id) OR v.vod_hash = sqlc.arg(target_id))
  AND v.tenant_id = sqlc.arg(tenant_id)::uuid
  AND COALESCE(v.origin_type, '') <> 'dvr_chapter'
  AND NOT EXISTS (
      SELECT 1 FROM commodore.artifact_catalog_tombstones t
      WHERE t.tenant_id = v.tenant_id AND t.kind = 'vod' AND t.artifact_hash = v.vod_hash
  )
RETURNING v.vod_hash, v.id::text AS id;

-- name: IsDVRChapterPlaybackTarget :one
SELECT EXISTS (
    SELECT 1
    FROM commodore.vod_assets v
    WHERE (v.id::text = sqlc.arg(target_id) OR v.vod_hash = sqlc.arg(target_id))
      AND v.tenant_id = sqlc.arg(tenant_id)::uuid
      AND v.origin_type = 'dvr_chapter'
);

-- name: SetClipPlaybackPolicy :one
UPDATE commodore.clips AS c
SET requires_auth = sqlc.arg(requires_auth),
    playback_policy = sqlc.arg(playback_policy)::text::jsonb,
    playback_webhook_secret_enc = sqlc.narg(webhook_secret),
    updated_at = NOW()
WHERE (c.id::text = sqlc.arg(target_id) OR c.clip_hash = sqlc.arg(target_id))
  AND c.tenant_id = sqlc.arg(tenant_id)::uuid
  AND NOT EXISTS (
      SELECT 1 FROM commodore.artifact_catalog_tombstones t
      WHERE t.tenant_id = c.tenant_id AND t.kind = 'clip' AND t.artifact_hash = c.clip_hash
  )
RETURNING c.clip_hash, c.id::text AS id;

-- name: LookupStreamPolicyByPlaybackID :one
SELECT COALESCE(playback_policy::text, ''::text)::text AS playback_policy, playback_webhook_secret_enc,
       tenant_id::text AS tenant_id,
       EXISTS (SELECT 1 FROM commodore.stream_operator_blocks b WHERE b.stream_id = streams.id)::boolean AS operator_blocked
FROM commodore.streams
WHERE lower(playback_id::text) = lower(sqlc.arg(playback_id)::text)
  AND deleted_at IS NULL;

-- name: LookupVODPolicyByPlaybackID :one
SELECT COALESCE(playback_policy::text, ''::text)::text AS playback_policy, playback_webhook_secret_enc,
       tenant_id::text AS tenant_id
FROM commodore.vod_assets
WHERE lower(playback_id::text) = lower(sqlc.arg(playback_id)::text);

-- name: LookupClipPolicyByPlaybackID :one
SELECT COALESCE(playback_policy::text, ''::text)::text AS playback_policy, playback_webhook_secret_enc,
       tenant_id::text AS tenant_id
FROM commodore.clips
WHERE lower(playback_id::text) = lower(sqlc.arg(playback_id)::text);

-- name: LookupDVRPolicyByPlaybackID :one
SELECT COALESCE((CASE WHEN d.playback_authority_ready THEN d.playback_policy ELSE parent.playback_policy END)::text, ''::text)::text AS playback_policy,
       COALESCE(CASE WHEN d.playback_authority_ready THEN d.playback_webhook_secret_enc ELSE parent.playback_webhook_secret_enc END, '')::text AS playback_webhook_secret_enc,
       d.tenant_id::text AS tenant_id
FROM commodore.dvr_recordings d
LEFT JOIN commodore.streams parent ON parent.id = d.stream_id AND parent.tenant_id = d.tenant_id
WHERE lower(d.playback_id::text) = lower(sqlc.arg(playback_id)::text)
  AND (d.playback_authority_ready OR parent.id IS NOT NULL);

-- name: LookupStreamPolicyByInternalName :one
SELECT COALESCE(playback_policy::text, ''::text)::text AS playback_policy, playback_webhook_secret_enc,
       tenant_id::text AS tenant_id,
       EXISTS (SELECT 1 FROM commodore.stream_operator_blocks b WHERE b.stream_id = streams.id)::boolean AS operator_blocked
FROM commodore.streams
WHERE internal_name = sqlc.arg(internal_name)
  AND deleted_at IS NULL;

-- name: LookupVODPolicyByInternalName :one
SELECT COALESCE(playback_policy::text, ''::text)::text AS playback_policy, playback_webhook_secret_enc,
       tenant_id::text AS tenant_id
FROM commodore.vod_assets
WHERE internal_name = sqlc.arg(internal_name);

-- name: LookupClipPolicyByInternalName :one
SELECT COALESCE(playback_policy::text, ''::text)::text AS playback_policy, playback_webhook_secret_enc,
       tenant_id::text AS tenant_id
FROM commodore.clips
WHERE internal_name = sqlc.arg(internal_name);

-- name: LookupDVRPolicyByInternalName :one
SELECT COALESCE((CASE WHEN d.playback_authority_ready THEN d.playback_policy ELSE parent.playback_policy END)::text, ''::text)::text AS playback_policy,
       COALESCE(CASE WHEN d.playback_authority_ready THEN d.playback_webhook_secret_enc ELSE parent.playback_webhook_secret_enc END, '')::text AS playback_webhook_secret_enc,
       d.tenant_id::text AS tenant_id
FROM commodore.dvr_recordings d
LEFT JOIN commodore.streams parent ON parent.id = d.stream_id AND parent.tenant_id = d.tenant_id
WHERE d.internal_name = sqlc.arg(internal_name)
  AND (d.playback_authority_ready OR parent.id IS NOT NULL);

-- name: GetStreamPolicyScopeName :one
SELECT internal_name
FROM commodore.streams
WHERE id::text = sqlc.arg(target_id)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: GetVODPolicyScopeName :one
SELECT v.internal_name
FROM commodore.vod_assets v
WHERE (v.id::text = sqlc.arg(target_id) OR v.vod_hash = sqlc.arg(target_id))
  AND v.tenant_id = sqlc.arg(tenant_id)::uuid
  AND NOT EXISTS (
      SELECT 1 FROM commodore.artifact_catalog_tombstones t
      WHERE t.tenant_id = v.tenant_id AND t.kind = 'vod' AND t.artifact_hash = v.vod_hash
  );

-- name: GetClipPolicyScopeName :one
SELECT c.internal_name
FROM commodore.clips c
WHERE (c.id::text = sqlc.arg(target_id) OR c.clip_hash = sqlc.arg(target_id))
  AND c.tenant_id = sqlc.arg(tenant_id)::uuid
  AND NOT EXISTS (
      SELECT 1 FROM commodore.artifact_catalog_tombstones t
      WHERE t.tenant_id = c.tenant_id AND t.kind = 'clip' AND t.artifact_hash = c.clip_hash
  );

-- name: GetStreamPolicyForBundle :one
SELECT COALESCE(playback_policy::text, ''::text)::text AS playback_policy,
       internal_name, tenant_id::text AS tenant_id
FROM commodore.streams
WHERE id = sqlc.arg(stream_id)::uuid
  AND deleted_at IS NULL;

-- name: NextPolicyBundleVersion :one
SELECT (COALESCE(MAX(bundle_version), 0::bigint) + 1::bigint)::bigint AS bundle_version
FROM commodore.policy_bundle_versions
WHERE tenant_id = sqlc.arg(tenant_id)::uuid
  AND stream_id = sqlc.arg(stream_id)::uuid;

-- name: LockPolicyBundleStream :exec
SELECT pg_advisory_xact_lock(
    hashtext(sqlc.arg(tenant_id)::text),
    hashtext(sqlc.arg(stream_id)::text)
);

-- name: InsertPolicyBundle :exec
INSERT INTO commodore.policy_bundle_versions
    (tenant_id, stream_id, bundle_version, bundle_jwt, issued_at, expires_at)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.arg(stream_id)::uuid,
        sqlc.arg(bundle_version), sqlc.arg(bundle_jwt),
        sqlc.arg(issued_at), sqlc.arg(expires_at));
