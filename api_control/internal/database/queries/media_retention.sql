-- name: GetTenantMediaRetentionPolicy :one
SELECT default_vod_retention_days,
       default_dvr_retention_days,
       default_clip_retention_days,
       COALESCE(updated_by::text, ''::text)::text AS updated_by,
       updated_at, keep_vod_originals
FROM commodore.tenant_media_retention_policies
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: UpsertTenantMediaRetentionPolicy :exec
INSERT INTO commodore.tenant_media_retention_policies
    (tenant_id,
     default_vod_retention_days,
     default_dvr_retention_days,
     default_clip_retention_days,
     updated_by,
     created_at,
     updated_at)
VALUES
    (sqlc.arg(tenant_id)::uuid,
     CASE WHEN sqlc.arg(apply_vod)::boolean THEN sqlc.narg(vod_days)::integer ELSE NULL END,
     CASE WHEN sqlc.arg(apply_dvr)::boolean THEN sqlc.narg(dvr_days)::integer ELSE NULL END,
     CASE WHEN sqlc.arg(apply_clip)::boolean THEN sqlc.narg(clip_days)::integer ELSE NULL END,
     NULLIF(sqlc.arg(updated_by)::text, '')::uuid,
     NOW(),
     NOW())
ON CONFLICT (tenant_id) DO UPDATE
SET default_vod_retention_days = CASE
        WHEN sqlc.arg(apply_vod)::boolean THEN EXCLUDED.default_vod_retention_days
        ELSE tenant_media_retention_policies.default_vod_retention_days
    END,
    default_dvr_retention_days = CASE
        WHEN sqlc.arg(apply_dvr)::boolean THEN EXCLUDED.default_dvr_retention_days
        ELSE tenant_media_retention_policies.default_dvr_retention_days
    END,
    default_clip_retention_days = CASE
        WHEN sqlc.arg(apply_clip)::boolean THEN EXCLUDED.default_clip_retention_days
        ELSE tenant_media_retention_policies.default_clip_retention_days
    END,
    updated_by = EXCLUDED.updated_by,
    updated_at = NOW();

-- name: GetStreamRetentionOverrides :one
SELECT id::text AS stream_id,
       dvr_retention_days_override,
       clip_retention_days_override
FROM commodore.streams
WHERE id = sqlc.arg(stream_id)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: UpdateStreamRetentionOverrides :one
UPDATE commodore.streams
SET dvr_retention_days_override = CASE
        WHEN sqlc.arg(apply_dvr)::boolean THEN sqlc.narg(dvr_days)::integer
        ELSE dvr_retention_days_override
    END,
    clip_retention_days_override = CASE
        WHEN sqlc.arg(apply_clip)::boolean THEN sqlc.narg(clip_days)::integer
        ELSE clip_retention_days_override
    END,
    updated_at = NOW()
WHERE id = sqlc.arg(stream_id)::uuid
  AND tenant_id = sqlc.arg(tenant_id)::uuid
RETURNING dvr_retention_days_override, clip_retention_days_override;

-- name: ResolveDVRTenantArtifact :one
SELECT COALESCE(origin_cluster_id, '') AS origin_cluster_id, dvr_hash
FROM commodore.dvr_recordings
WHERE (dvr_hash = sqlc.arg(identifier)
       OR id::text = sqlc.arg(identifier)
       OR lower(playback_id::text) = lower(sqlc.arg(identifier)::text))
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ResolveClipTenantArtifact :one
SELECT COALESCE(origin_cluster_id, '') AS origin_cluster_id, clip_hash
FROM commodore.clips
WHERE (clip_hash = sqlc.arg(identifier) OR id::text = sqlc.arg(identifier))
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ResolveVODTenantArtifact :one
SELECT COALESCE(origin_cluster_id, '') AS origin_cluster_id,
       vod_hash,
       COALESCE(origin_type, '') AS origin_type
FROM commodore.vod_assets
WHERE (vod_hash = sqlc.arg(identifier) OR id::text = sqlc.arg(identifier))
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: GetDVRRetentionStreamID :one
SELECT COALESCE(stream_id::text, ''::text)::text AS stream_id
FROM commodore.dvr_recordings
WHERE dvr_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: GetClipRetentionStreamID :one
SELECT COALESCE(stream_id::text, ''::text)::text AS stream_id
FROM commodore.clips
WHERE clip_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: GetDVRRetentionUntil :one
SELECT retention_until
FROM commodore.dvr_recordings
WHERE dvr_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: GetClipRetentionUntil :one
SELECT retention_until
FROM commodore.clips
WHERE clip_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: GetVODRetentionUntil :one
SELECT retention_until
FROM commodore.vod_assets
WHERE vod_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ApplyDVRRetentionState :exec
UPDATE commodore.dvr_recordings
SET retention_override_days = sqlc.narg(override_days)::integer,
    retention_override_until = sqlc.narg(override_until)::timestamptz,
    retention_source = sqlc.arg(retention_source),
    retention_until = sqlc.narg(retention_until)::timestamptz,
    retention_choice_days = sqlc.narg(choice_days)::integer,
    retention_unresolved = FALSE,
    retention_settled_at = NOW(),
    updated_at = NOW()
WHERE dvr_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ApplyClipRetentionState :exec
UPDATE commodore.clips
SET retention_override_days = sqlc.narg(override_days)::integer,
    retention_override_until = sqlc.narg(override_until)::timestamptz,
    retention_source = sqlc.arg(retention_source),
    retention_until = sqlc.narg(retention_until)::timestamptz,
    retention_choice_days = sqlc.narg(choice_days)::integer,
    retention_unresolved = FALSE,
    retention_settled_at = NOW(),
    updated_at = NOW()
WHERE clip_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ApplyVODRetentionState :exec
UPDATE commodore.vod_assets
SET retention_override_days = sqlc.narg(override_days)::integer,
    retention_override_until = sqlc.narg(override_until)::timestamptz,
    retention_source = sqlc.arg(retention_source),
    retention_until = sqlc.narg(retention_until)::timestamptz,
    retention_choice_days = sqlc.narg(choice_days)::integer,
    retention_unresolved = FALSE,
    retention_settled_at = NOW(),
    updated_at = NOW()
WHERE vod_hash = sqlc.arg(artifact_hash)
  AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: UpsertVodOriginalPolicy :exec
INSERT INTO commodore.tenant_media_retention_policies (tenant_id, keep_vod_originals, updated_by)
VALUES (sqlc.arg(tenant_id)::uuid, sqlc.narg(keep_vod_originals)::boolean, NULLIF(sqlc.arg(updated_by)::text, '')::uuid)
ON CONFLICT (tenant_id) DO UPDATE SET keep_vod_originals = EXCLUDED.keep_vod_originals,
 updated_by = EXCLUDED.updated_by, updated_at = NOW();

-- name: GetVodOriginalPolicy :one
SELECT keep_vod_originals FROM commodore.tenant_media_retention_policies
WHERE tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListUnsettledRetentionClips :many
SELECT id::text AS id, tenant_id::text AS tenant_id, clip_hash AS artifact_hash, stream_id::text AS stream_id,
       COALESCE(origin_cluster_id, '')::text AS origin_cluster_id, created_at::timestamptz AS anchor_at,
       retention_until, COALESCE(retention_source, '')::text AS retention_source, retention_override_until,
       retention_choice_days, retention_unresolved
FROM commodore.clips
WHERE retention_settled_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM commodore.tenant_account_states account WHERE account.tenant_id = clips.tenant_id AND account.closed_at IS NOT NULL)
  AND id > sqlc.arg(after_id)::uuid
  AND lifecycle_status IN ('completed', 'completed_partial', 'ready', 'failed')
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: SettleRetentionClips :execrows
-- Applies only while the row still says what the sweep decided from.
UPDATE commodore.clips
SET retention_choice_days = sqlc.narg(choice_days)::integer, retention_unresolved = FALSE,
    retention_until = CASE WHEN sqlc.arg(pushed)::boolean THEN sqlc.narg(retention_until)::timestamptz ELSE retention_until END,
    retention_override_until = CASE WHEN sqlc.arg(pushed)::boolean AND retention_source = 'per_asset_override'
        THEN sqlc.narg(retention_until)::timestamptz ELSE retention_override_until END,
    retention_settled_at = NOW(), updated_at = NOW()
WHERE id = sqlc.arg(id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid AND retention_settled_at IS NULL
  AND COALESCE(retention_source, '') = sqlc.arg(retention_source)::text
  AND retention_override_until IS NOT DISTINCT FROM sqlc.narg(override_until)::timestamp
  AND (sqlc.arg(pushed)::boolean OR retention_until IS NOT DISTINCT FROM sqlc.narg(retention_until)::timestamp);

-- name: ReopenRetentionClips :exec
-- The customer changed the retention while the sweep wrote its own to the cell.
UPDATE commodore.clips SET retention_settled_at = NULL
WHERE id = sqlc.arg(id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListUnsettledRetentionDVRs :many
-- anchor_at is the earliest the recording can have ended; its cell knows the exact end.
SELECT id::text AS id, tenant_id::text AS tenant_id, dvr_hash AS artifact_hash, COALESCE(stream_id::text, '')::text AS stream_id,
       COALESCE(origin_cluster_id, '')::text AS origin_cluster_id, 
       (created_at + COALESCE(duration, 0) * INTERVAL '1 millisecond')::timestamptz AS anchor_at,
       retention_until, COALESCE(retention_source, '')::text AS retention_source, retention_override_until,
       retention_choice_days, retention_unresolved
FROM commodore.dvr_recordings
WHERE retention_settled_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM commodore.tenant_account_states account WHERE account.tenant_id = dvr_recordings.tenant_id AND account.closed_at IS NOT NULL)
  AND id > sqlc.arg(after_id)::uuid
  AND lifecycle_status IN ('completed', 'completed_partial', 'ready', 'failed')
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: SettleRetentionDVRs :execrows
-- Applies only while the row still says what the sweep decided from.
UPDATE commodore.dvr_recordings
SET retention_choice_days = sqlc.narg(choice_days)::integer, retention_unresolved = FALSE,
    retention_until = CASE WHEN sqlc.arg(pushed)::boolean THEN sqlc.narg(retention_until)::timestamptz ELSE retention_until END,
    retention_override_until = CASE WHEN sqlc.arg(pushed)::boolean AND retention_source = 'per_asset_override'
        THEN sqlc.narg(retention_until)::timestamptz ELSE retention_override_until END,
    retention_settled_at = NOW(), updated_at = NOW()
WHERE id = sqlc.arg(id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid AND retention_settled_at IS NULL
  AND COALESCE(retention_source, '') = sqlc.arg(retention_source)::text
  AND retention_override_until IS NOT DISTINCT FROM sqlc.narg(override_until)::timestamp
  AND (sqlc.arg(pushed)::boolean OR retention_until IS NOT DISTINCT FROM sqlc.narg(retention_until)::timestamp);

-- name: ReopenRetentionDVRs :exec
-- The customer changed the retention while the sweep wrote its own to the cell.
UPDATE commodore.dvr_recordings SET retention_settled_at = NULL
WHERE id = sqlc.arg(id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListUnsettledRetentionVODs :many
SELECT id::text AS id, tenant_id::text AS tenant_id, vod_hash AS artifact_hash, ''::text AS stream_id,
       COALESCE(origin_cluster_id, '')::text AS origin_cluster_id, created_at::timestamptz AS anchor_at,
       retention_until, COALESCE(retention_source, '')::text AS retention_source, retention_override_until,
       retention_choice_days, retention_unresolved
FROM commodore.vod_assets
WHERE retention_settled_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM commodore.tenant_account_states account WHERE account.tenant_id = vod_assets.tenant_id AND account.closed_at IS NOT NULL)
  AND COALESCE(origin_type, '') <> 'dvr_chapter'
  AND id > sqlc.arg(after_id)::uuid
  AND lifecycle_status IN ('completed', 'completed_partial', 'ready', 'failed')
ORDER BY id LIMIT sqlc.arg(page_limit);

-- name: SettleRetentionVODs :execrows
-- Applies only while the row still says what the sweep decided from.
UPDATE commodore.vod_assets
SET retention_choice_days = sqlc.narg(choice_days)::integer, retention_unresolved = FALSE,
    retention_until = CASE WHEN sqlc.arg(pushed)::boolean THEN sqlc.narg(retention_until)::timestamptz ELSE retention_until END,
    retention_override_until = CASE WHEN sqlc.arg(pushed)::boolean AND retention_source = 'per_asset_override'
        THEN sqlc.narg(retention_until)::timestamptz ELSE retention_override_until END,
    retention_settled_at = NOW(), updated_at = NOW()
WHERE id = sqlc.arg(id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid AND retention_settled_at IS NULL
  AND COALESCE(retention_source, '') = sqlc.arg(retention_source)::text
  AND retention_override_until IS NOT DISTINCT FROM sqlc.narg(override_until)::timestamp
  AND (sqlc.arg(pushed)::boolean OR retention_until IS NOT DISTINCT FROM sqlc.narg(retention_until)::timestamp);

-- name: ReopenRetentionVODs :exec
-- The customer changed the retention while the sweep wrote its own to the cell.
UPDATE commodore.vod_assets SET retention_settled_at = NULL
WHERE id = sqlc.arg(id)::uuid AND tenant_id = sqlc.arg(tenant_id)::uuid;

-- name: ListRetentionChoiceClips :many
SELECT id::text AS id, tenant_id::text AS tenant_id, clip_hash AS artifact_hash, stream_id::text AS stream_id,
       COALESCE(origin_cluster_id, '')::text AS origin_cluster_id, created_at::timestamptz AS anchor_at,
       retention_until, COALESCE(retention_source, '')::text AS retention_source, retention_override_until,
       retention_choice_days, retention_unresolved
FROM commodore.clips
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND clip_hash = ANY(sqlc.arg(artifact_hashes)::text[]);

-- name: ListRetentionChoiceDVRs :many
SELECT id::text AS id, tenant_id::text AS tenant_id, dvr_hash AS artifact_hash, COALESCE(stream_id::text, '')::text AS stream_id,
       COALESCE(origin_cluster_id, '')::text AS origin_cluster_id, (created_at + COALESCE(duration, 0) * INTERVAL '1 millisecond')::timestamptz AS anchor_at,
       retention_until, COALESCE(retention_source, '')::text AS retention_source, retention_override_until,
       retention_choice_days, retention_unresolved
FROM commodore.dvr_recordings
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND dvr_hash = ANY(sqlc.arg(artifact_hashes)::text[]);

-- name: ListRetentionChoiceVODs :many
SELECT id::text AS id, tenant_id::text AS tenant_id, vod_hash AS artifact_hash, ''::text AS stream_id,
       COALESCE(origin_cluster_id, '')::text AS origin_cluster_id, created_at::timestamptz AS anchor_at,
       retention_until, COALESCE(retention_source, '')::text AS retention_source, retention_override_until,
       retention_choice_days, retention_unresolved
FROM commodore.vod_assets
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND vod_hash = ANY(sqlc.arg(artifact_hashes)::text[]);
