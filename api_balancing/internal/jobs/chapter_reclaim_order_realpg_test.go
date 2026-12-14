//go:build schema_verify

package jobs

import (
	"slices"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A pass orders only the front of the list, so the oldest media comes first:
// it leaves a live recording's rolling manifest before any newer segment does.
// Segment names do not sort by time ("10_100.ts" sorts before "9_90.ts").
func TestChapterReclaimListsOldestMediaFirst_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	const hash, tenant = "reclaim-order", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status) VALUES ($1, 'dvr', $2, 'recording')`, hash, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_chapters
		(chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state,
		 actual_media_start_ms, actual_media_end_ms, source_max_sequence)
		VALUES ('reclaim-order-chapter', $1, 'fixed_interval', 60, 0, 60000, 'frozen', 0, 24000, 4)`, hash); err != nil {
		t.Fatal(err)
	}
	want := []string{"8_80.ts", "9_90.ts", "10_100.ts", "11_110.ts"}
	for i, name := range want {
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			VALUES ($1, $2, $3, $4::bigint, $4::bigint + 6000, 6000, 'dvr/' || $2, 'uploaded')`,
			hash, name, len(want)-i, int64(i)*6000); err != nil {
			t.Fatal(err)
		}
	}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: conn, Logger: logging.NewLogger()})
	segments, err := s.listSegmentsAwaitingLocalDelete(t.Context(), hash, 0, 60000)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, segment := range segments {
		got = append(got, segment.name)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("reclaim lists %v, want the oldest media first: %v", got, want)
	}
}
