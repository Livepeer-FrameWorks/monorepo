//go:build schema_verify

package jobs

import (
	"testing"

	"frameworks/api_balancing/internal/artifacts"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A failed item whose original is still held follows the customer's retention
// like every other asset. Only one without any media is cleaned up by its age.
func TestFailedMediaFollowsTheCustomersChoice_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	insert := func(hash, kind, set string) {
		t.Helper()
		retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, error_message, created_at, updated_at)
			VALUES ($1, $2, $3::uuid, 'stream', 'failed', 'processing did not start', NOW() - INTERVAL '40 days', NOW() - INTERVAL '40 days')`, hash, kind, retentionTenant)
		retentionExec(t, db, `INSERT INTO foghorn.vod_metadata (artifact_hash, s3_key) VALUES ($1::text, 'vod/' || $1::text)`, hash)
		if set != "" {
			retentionExec(t, db, set, hash)
		}
	}
	insert("object", "vod", `UPDATE foghorn.artifacts SET active_object_key = 'vod/object', sync_status = 'synced' WHERE artifact_hash = $1`)
	insert("completing", "vod", `UPDATE foghorn.vod_metadata SET vod_completion_descriptor = '{}' WHERE artifact_hash = $1`)
	insert("node-copy", "clip", `INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, is_orphaned) VALUES ($1, 'node', false)`)
	insert("segments", "dvr", `INSERT INTO foghorn.dvr_segments (artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status) VALUES ($1, '1', 1, 1000, 2000, 1000, 'k', 'uploaded')`)
	insert("chapter", "vod", `UPDATE foghorn.artifacts SET origin_type = 'dvr_chapter', origin_id = 'chapter-id' WHERE artifact_hash = $1`)
	retentionExec(t, db, `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, playback_artifact_hash)
		VALUES ('chapter-id', 'segments', 'window_sized_chapters', 3600, 0, 3600000, 'failed_permanent', 'chapter')`)
	insert("expired", "vod", `UPDATE foghorn.artifacts SET active_object_key = 'vod/expired', sync_status = 'synced', retention_until = NOW() - INTERVAL '10 days' WHERE artifact_hash = $1`)
	insert("never-uploaded", "vod", "")
	insert("lost-copy", "clip", `INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, is_orphaned) VALUES ($1, 'node', true)`)

	NewRetentionJob(RetentionConfig{DB: db, Logger: logging.NewLogger(), Choices: retentionChoiceFake(confirmHorizon)}).scan()
	purge := NewPurgeDeletedJob(PurgeDeletedConfig{DB: db, Logger: logging.NewLogger(), Choices: retentionChoiceFake(confirmHorizon), Cleaner: &artifacts.Cleaner{LocalBackendID: "backend"}})
	purge.purgeArtifactBytesAndRows(t.Context())
	for hash, want := range map[string]string{
		"object": "failed", "completing": "failed", "node-copy": "failed", "segments": "failed", "chapter": "failed",
		"expired": "deleted retention", "never-uploaded": "deleted other", "lost-copy": "deleted other",
	} {
		var got string
		if err := db.QueryRowContext(t.Context(), `SELECT TRIM(status || ' ' || COALESCE(deletion_cause, '')) FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&got); err != nil || got != want {
			t.Errorf("%s is %q (%v), want %q", hash, got, err, want)
		}
	}

	// One that its age deleted before, without a request for it, is kept for a
	// restore. One the customer deleted is not. Where neither shows, it stays.
	retentionExec(t, db, `UPDATE foghorn.artifacts SET status = 'deleted', deletion_cause = NULL, updated_at = NOW() - INTERVAL '31 days' WHERE artifact_hash IN ('object', 'completing', 'node-copy')`)
	retentionExec(t, db, `UPDATE foghorn.artifacts SET created_at = NOW() - INTERVAL '70 days' WHERE artifact_hash = 'object'`)
	retentionExec(t, db, `INSERT INTO foghorn.artifact_event_outbox (event_kind, tenant_id, artifact_id) VALUES ('artifact_deleted', $1, 'completing')`, retentionTenant)
	purge.purgeArtifactBytesAndRows(t.Context())
	for hash, want := range map[string]string{"object": "retention keep", "completing": "other", "node-copy": "unknown"} {
		var got string
		if err := db.QueryRowContext(t.Context(), `SELECT TRIM(COALESCE(deletion_cause, 'unknown') || ' ' || COALESCE(purge_verdict, '')) FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&got); err != nil || got != want {
			t.Errorf("deleted %s is %q (%v), want %q", hash, got, err, want)
		}
	}
}
