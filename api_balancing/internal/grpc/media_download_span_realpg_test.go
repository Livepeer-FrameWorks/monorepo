//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/google/uuid"
)

// A chapter download is named after the span its playback artifact holds, and only the
// tenant that owns that artifact can read it.
func TestChapterDownloadSpanIsTheOwnersChapterLedger_RealPG(t *testing.T) {
	conn := startFoghornGRPCRealPG(t)
	ctx := context.Background()
	tenant, other := uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, stream_internal_name)
		VALUES ('span-dvr', 'dvr', $1, 'recording', 'span-stream')`, tenant)
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id)
		VALUES ('span-pb', 'vod', $1, 'ready', 'dvr_chapter', 'span-ch')`, tenant)
	exec(`INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, finalize_attempts,
		 playback_artifact_hash, playback_id, actual_media_start_ms, actual_media_end_ms)
		VALUES ('span-ch', 'span-dvr', 'fixed_interval', 3600, 0, 3600000, 'closed', 1, 'span-pb', 'span-ch', 1500, 3598000)`)

	q := foghorndb.New(conn)
	row, err := q.GetChapterDownloadSpan(ctx, foghorndb.GetChapterDownloadSpanParams{ArtifactHash: "span-pb", TenantID: tenant})
	if err != nil {
		t.Fatal(err)
	}
	if row.StartMs != 0 || row.EndMs != 3600000 || row.ActualMediaStartMs.Int64 != 1500 || row.ActualMediaEndMs.Int64 != 3598000 {
		t.Fatalf("span = %+v, want the chapter bounds 0..3600000 with media 1500..3598000", row)
	}
	if _, err := q.GetChapterDownloadSpan(ctx, foghorndb.GetChapterDownloadSpanParams{ArtifactHash: "span-pb", TenantID: other}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("another tenant's lookup: err = %v, want no rows", err)
	}
	if _, err := q.GetChapterDownloadSpan(ctx, foghorndb.GetChapterDownloadSpanParams{ArtifactHash: "span-dvr", TenantID: tenant}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the recording's own hash: err = %v, want no rows", err)
	}
}
