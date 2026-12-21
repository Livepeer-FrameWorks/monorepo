//go:build schema_verify

package jobs

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Phase B reclaims the segments it listed after deleting their S3 objects. A
// segment a re-offer healed in between has a local file again and may be
// uploaded again; reclaiming it would leave that file and object behind with
// no pass to delete them. It keeps its status, so Phase A deletes it later.
func TestChapterReclaimLeavesSegmentHealedDuringPhaseB_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	const hash, tenant = "reclaim-healed", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status) VALUES ($1, 'dvr', $2, 'completed')`, hash, tenant); err != nil {
		t.Fatal(err)
	}
	for i, seg := range []struct{ name, status string }{
		{"acked.ts", "deleted_local"},
		{"healed.ts", "pending"},
		{"stored.ts", "uploaded"},
	} {
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			VALUES ($1, $2, $3, $4::bigint, $4::bigint + 6000, 6000, 'dvr/' || $2, $5)`,
			hash, seg.name, i+1, int64(i)*6000, seg.status); err != nil {
			t.Fatal(err)
		}
	}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: conn, Logger: logging.NewLogger()})
	if err := s.markSegmentsReclaimed(t.Context(), hash, []string{"acked.ts", "healed.ts", "stored.ts"}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"acked.ts": "reclaimed", "healed.ts": "pending", "stored.ts": "uploaded"}
	for name, status := range want {
		var got string
		if err := conn.QueryRowContext(t.Context(), `SELECT status FROM foghorn.dvr_segments WHERE artifact_hash = $1 AND segment_name = $2`,
			hash, name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != status {
			t.Fatalf("segment %s after Phase B = %s, want %s", name, got, status)
		}
	}
}
