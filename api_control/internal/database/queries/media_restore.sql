-- name: ResolveDeletedAssetIdentity :many
-- A chapter's artifact hash follows from its chapter ID.
SELECT tenant_id::text AS tenant_id, kind, artifact_hash, origin_cluster_id, deleted_at::timestamptz AS deleted_at
FROM commodore.artifact_catalog_tombstones
WHERE artifact_hash = sqlc.arg(identifier)::text OR artifact_hash = sqlc.arg(chapter_artifact_hash)::text
LIMIT 2;

-- name: GetRegisteredMediaPlaybackID :one
SELECT playback_id::text AS playback_id FROM (
    SELECT playback_id FROM commodore.clips WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND clip_hash = sqlc.arg(artifact_hash)::text
    UNION ALL
    SELECT playback_id FROM commodore.dvr_recordings WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND dvr_hash = sqlc.arg(artifact_hash)::text
    UNION ALL
    SELECT playback_id FROM commodore.vod_assets WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND vod_hash = sqlc.arg(artifact_hash)::text
) AS registered
LIMIT 1;

-- name: ListMediaAuthorityPayloads :many
SELECT payload FROM commodore.media_authority_versions
WHERE authority_kind = 'media_object' AND authority_id = sqlc.arg(authority_id)
ORDER BY authority_version DESC
LIMIT 20;

-- name: RestoreDVRRegistration :execrows
-- Access is the stream's, as when the recording started. restrict keeps media
-- that was protected from becoming public with it: a signed token is needed
-- until the customer sets a policy.
INSERT INTO commodore.dvr_recordings (
    id, tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id, stream_internal_name,
    origin_cluster_id, storage_cluster_id, duration, retention_until, requires_auth, playback_policy,
    playback_webhook_secret_enc, playback_authority_ready, retention_choice_days,
    catalog_revision, supersedes_id, restored_at, created_at, updated_at
)
SELECT sqlc.arg(id)::uuid, stream.tenant_id, sqlc.arg(user_id)::uuid, stream.id, sqlc.arg(artifact_hash), sqlc.arg(internal_name),
       sqlc.arg(playback_id), stream.internal_name, sqlc.arg(origin_cluster_id)::text, NULLIF(sqlc.arg(storage_cluster_id)::text, ''),
       NULLIF(sqlc.arg(duration_ms)::bigint, 0), sqlc.narg(retention_until)::timestamp,
       stream.requires_auth OR sqlc.arg(restrict)::boolean,
       CASE WHEN sqlc.arg(restrict)::boolean AND NOT stream.requires_auth THEN '{"type":"jwt","jwt":{}}'::jsonb ELSE stream.playback_policy END,
       stream.playback_webhook_secret_enc, TRUE, sqlc.narg(retention_choice_days)::integer,
       sqlc.narg(catalog_revision)::bigint, NULLIF(sqlc.arg(supersedes_id)::text, '')::uuid, NOW(), sqlc.arg(created_at)::timestamp, NOW()
FROM commodore.streams AS stream
WHERE stream.internal_name = sqlc.arg(stream_internal_name) AND stream.tenant_id = sqlc.arg(tenant_id)::uuid AND stream.deleted_at IS NULL;

-- name: RestoreClipRegistration :execrows
INSERT INTO commodore.clips (
    id, tenant_id, user_id, stream_id, clip_hash, internal_name, playback_id, title, description, start_time, duration,
    origin_cluster_id, storage_cluster_id, retention_until, requires_auth, playback_policy, playback_webhook_secret_enc,
    retention_choice_days, catalog_revision, supersedes_id, restored_at, created_at, updated_at
)
SELECT sqlc.arg(id)::uuid, stream.tenant_id, sqlc.arg(user_id)::uuid, stream.id, sqlc.arg(artifact_hash), sqlc.arg(internal_name),
       sqlc.arg(playback_id), sqlc.arg(title)::text, NULLIF(sqlc.arg(description)::text, ''), sqlc.arg(start_ms), sqlc.arg(duration_ms),
       sqlc.arg(origin_cluster_id)::text, NULLIF(sqlc.arg(storage_cluster_id)::text, ''), sqlc.narg(retention_until)::timestamp,
       stream.requires_auth OR sqlc.arg(restrict)::boolean,
       CASE WHEN sqlc.arg(restrict)::boolean AND NOT stream.requires_auth THEN '{"type":"jwt","jwt":{}}'::jsonb ELSE stream.playback_policy END,
       stream.playback_webhook_secret_enc, sqlc.narg(retention_choice_days)::integer,
       sqlc.narg(catalog_revision)::bigint, NULLIF(sqlc.arg(supersedes_id)::text, '')::uuid, NOW(), sqlc.arg(created_at)::timestamp, NOW()
FROM commodore.streams AS stream
WHERE stream.internal_name = sqlc.arg(stream_internal_name) AND stream.tenant_id = sqlc.arg(tenant_id)::uuid AND stream.deleted_at IS NULL;

-- name: RestoreVODRegistration :execrows
INSERT INTO commodore.vod_assets (
    id, tenant_id, user_id, vod_hash, internal_name, playback_id, title, description, filename, content_type,
    origin_cluster_id, storage_cluster_id, retention_until, requires_auth, playback_policy,
    retention_choice_days, catalog_revision, supersedes_id, restored_at, created_at, updated_at
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(tenant_id)::uuid, sqlc.arg(user_id)::uuid, sqlc.arg(artifact_hash), sqlc.arg(internal_name),
    sqlc.arg(playback_id), sqlc.arg(title)::text, NULLIF(sqlc.arg(description)::text, ''), sqlc.arg(filename), NULLIF(sqlc.arg(content_type)::text, ''),
    sqlc.arg(origin_cluster_id)::text, NULLIF(sqlc.arg(storage_cluster_id)::text, ''), sqlc.narg(retention_until)::timestamp,
    sqlc.arg(restrict)::boolean, CASE WHEN sqlc.arg(restrict)::boolean THEN '{"type":"jwt","jwt":{}}'::jsonb END,
    sqlc.narg(retention_choice_days)::integer, sqlc.narg(catalog_revision)::bigint,
    NULLIF(sqlc.arg(supersedes_id)::text, '')::uuid, NOW(), sqlc.arg(created_at)::timestamp, NOW()
);

-- name: MarkRestoredChapter :execrows
UPDATE commodore.vod_assets
SET retention_until = sqlc.narg(retention_until)::timestamp, catalog_revision = sqlc.narg(catalog_revision)::bigint,
    supersedes_id = NULLIF(sqlc.arg(supersedes_id)::text, '')::uuid, restored_at = NOW(), created_at = sqlc.arg(created_at)::timestamp
WHERE tenant_id = sqlc.arg(tenant_id)::uuid AND vod_hash = sqlc.arg(artifact_hash) AND origin_type = 'dvr_chapter';
