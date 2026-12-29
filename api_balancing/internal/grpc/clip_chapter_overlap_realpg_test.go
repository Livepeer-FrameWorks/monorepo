//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/google/uuid"
)

// A clip is cut from what a chapter's served version holds. A chapter closed
// again while its previous version serves is a source, as it is for playback;
// a finalizing one is not, since its row describes the attempt in flight and
// the served version is replaced when it completes. The segments a version left out come back as the ranges it lacks.
func TestListDVRChapterOverlaps_ServedVersionsAndTheirHoles_RealPG(t *testing.T) {
	conn := startFoghornGRPCRealPG(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
		VALUES ('ov-dvr', 'dvr', $1, 'recording', 'ov-stream')`, tenant)
	chapter := func(id, state string, startMs int64, omitted string) {
		t.Helper()
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
			VALUES ($1, 'vod', $2, 'ready', 'dvr_chapter', $3)`, id+"-pb", tenant, id)
		exec(`INSERT INTO foghorn.dvr_chapters
			(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
			 playback_artifact_hash, playback_id, actual_media_start_ms, actual_media_end_ms,
			 source_max_sequence, source_omitted_sequences)
			VALUES ($1, 'ov-dvr', 'fixed_interval', 60, $2::bigint, $2::bigint + 60000, $3, 1, $4, $1, $2::bigint, $2::bigint + 60000, 100, $5::bigint[])`,
			id, startMs, state, id+"-pb", omitted)
	}
	chapter("ov-closed", "closed", 0, "{1}")
	chapter("ov-finalizing", "finalizing", 60000, "{}")
	exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
		VALUES ('ov-dvr', '0.ts', 0, 0, 30000, 30000, 'k0', 'uploaded'),
		       ('ov-dvr', '1.ts', 1, 30000, 36000, 6000, 'k1', 'uploaded'),
		       ('ov-dvr', '2.ts', 2, 36000, 60000, 24000, 'k2', 'uploaded')`)

	rows, err := foghorndb.New(conn).ListDVRChapterOverlaps(ctx, foghorndb.ListDVRChapterOverlapsParams{
		ClipStartMs: 0, ClipEndMs: 120000, TenantID: tenant,
		StreamInternalName: sql.NullString{String: "ov-stream", Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].PlaybackArtifactHash != "ov-closed-pb" || rows[0].DvrArtifactHash != "ov-dvr" {
		t.Fatalf("overlaps = %+v, want only the closed chapter whose previous version serves", rows)
	}
	if got := rows[0]; len(got.LackingStarts) != 1 || got.LackingStarts[0] != 30000 || got.LackingEnds[0] != 36000 {
		t.Fatalf("lacking = %v..%v, want the left-out segment [30000,36000)", got.LackingStarts, got.LackingEnds)
	}
}

// While an operator restore replaced a chapter's served media and no settle
// recorded which segments it holds, the chapter's columns describe the
// version before it. A clip is cut from the served file, which exists, for
// the duration the restore published from the chapter's media start; the old
// version's holes say nothing about it.
func TestListDVRChapterOverlaps_UnrecordedRestore_RealPG(t *testing.T) {
	conn := startFoghornGRPCRealPG(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
		VALUES ('ur-dvr', 'dvr', $1, 'completed', 'ur-stream')`, tenant)
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
		VALUES ('ur-ch-pb', 'vod', $1, 'ready', 'dvr_chapter', 'ur-ch')`, tenant)
	exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, playback_id, actual_media_start_ms, actual_media_end_ms,
		 source_max_sequence, source_omitted_sequences, finalize_started_at)
		VALUES ('ur-ch', 'ur-dvr', 'fixed_interval', 60, 0, 60000, 'frozen', 1, 'ur-ch-pb', 'ur-ch', 0, 60000, 100, '{1}',
		        NOW() - INTERVAL '3 hours')`)
	exec(`INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
		VALUES ('ur-dvr', '0.ts', 0, 0, 6000, 6000, 'k0', 'reclaimed'),
		       ('ur-dvr', '1.ts', 1, 6000, 12000, 6000, 'k1', 'uploaded')`)
	exec(`INSERT INTO foghorn.operator_asset_restores (tenant_id, artifact_hash, sha256, attempt_id, source_size_bytes,
		backend_id, previous_object_key, candidate_key, actor_user_id, expires_at, committed_at, restored_duration_ms)
		VALUES ($1::uuid, 'ur-ch-pb', 'backup', $2::uuid, 100, 'b', 'old', 'new', 'op', NOW() + INTERVAL '1 day',
		        NOW() - INTERVAL '1 hour', 18000)`, tenant, uuid.NewString())

	rows, err := foghorndb.New(conn).ListDVRChapterOverlaps(ctx, foghorndb.ListDVRChapterOverlapsParams{
		ClipStartMs: 0, ClipEndMs: 60000, TenantID: tenant,
		StreamInternalName: sql.NullString{String: "ur-stream", Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("overlaps = %+v, want the restored chapter", rows)
	}
	if got := rows[0]; got.OverlapStart != 0 || got.OverlapEnd != 18000 || len(got.LackingStarts) != 0 {
		t.Fatalf("overlap [%d,%d) holes %v, want [0,18000) of the restored file without the old version's holes",
			got.OverlapStart, got.OverlapEnd, got.LackingStarts)
	}
}
