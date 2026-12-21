//go:build schema_verify

package control

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A node that was offline while a chapter was finalized again on another node
// returns with the previous version. Its report names that copy, and only
// that copy: not the node that produced the current version, not a copy of
// the current size, not an artifact that is no chapter, and not while the
// chapter is being finalized again.
func TestSupersededChapterCopiesNameOnlyAPreviousVersion_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() { FinalizeRetrySeconds = prevRetry })

	start := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Second)
	const recording = "dvrsupersededcopy000000000000001"
	insertReplayRecording(t, conn, replayRecording{hash: recording, status: "recording", segment: "uploaded", start: start, end: start.Add(150 * time.Second),
		mode: sql.NullString{String: ChapterModeWindowSized, Valid: true}})
	if res, err := FinalizeDVR(t.Context(), recording, FinalizeOptions{}); err != nil || res.ArtifactStatus != "completed" {
		t.Fatalf("finalize recording: %+v, %v", res, err)
	}
	var chapterID string
	if err := conn.QueryRowContext(t.Context(), `SELECT chapter_id FROM foghorn.dvr_chapters WHERE artifact_hash = $1 ORDER BY start_ms LIMIT 1`,
		recording).Scan(&chapterID); err != nil {
		t.Fatal(err)
	}
	const playbackHash = "dvrsupersededcopypb0000000000001"
	const vodHash = "vodsupersededcopy000000000000001"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
		VALUES ($1, 'vod', $2::uuid, 'finalizing', 'dvr_chapter', $3, false)`, playbackHash, domainTenant, chapterID)
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, size_bytes)
		VALUES ($1, 'vod', $2::uuid, 'ready', 3000)`, vodHash, domainTenant)
	finalizeOn := func(node string, attempt int32, size int64) {
		t.Helper()
		exec(`UPDATE foghorn.dvr_chapters SET state = 'finalizing', finalize_node_id = $2, finalize_attempts = $3, playback_artifact_hash = $4
			WHERE chapter_id = $1`, chapterID, node, attempt, playbackHash)
		if _, _, err := finalizeChapterArtifactTx(t.Context(), chapterID, playbackHash, "/data/vod/"+playbackHash+".mkv", node, attempt,
			size, 10, false, 0, 60000, 60000, false, "[]", nil, logging.NewLogger(), logging.Fields{}); err != nil {
			t.Fatalf("finalize attempt %d on %s: %v", attempt, node, err)
		}
	}
	finalizeOn("first-node", 1, 1000)
	finalizeOn("second-node", 2, 2000)

	q := foghorndb.New(conn)
	superseded := func(node string, sizes map[string]int64) []string {
		t.Helper()
		params := foghorndb.ListSupersededChapterCopiesParams{NodeID: node}
		for hash, size := range sizes {
			params.ArtifactHashes = append(params.ArtifactHashes, hash)
			params.ReportedSizes = append(params.ReportedSizes, size)
		}
		rows, err := q.ListSupersededChapterCopies(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range rows {
			if row.CurrentSizeBytes != 2000 {
				t.Fatalf("current size of %s = %d, want 2000", row.ArtifactHash, row.CurrentSizeBytes)
			}
			got = append(got, row.ArtifactHash)
		}
		slices.Sort(got)
		return got
	}

	if got := superseded("first-node", map[string]int64{playbackHash: 1000, vodHash: 2500}); !slices.Equal(got, []string{playbackHash}) {
		t.Fatalf("first-node superseded copies = %v, want only the chapter's previous version", got)
	}
	if got := superseded("third-node", map[string]int64{playbackHash: 2000}); len(got) != 0 {
		t.Fatalf("a copy of the current size was named: %v", got)
	}
	if got := superseded("second-node", map[string]int64{playbackHash: 1000}); len(got) != 0 {
		t.Fatalf("the node that produced the current version was named: %v", got)
	}

	exec(`UPDATE foghorn.dvr_chapters SET state = 'finalizing', finalize_node_id = 'third-node', finalize_attempts = 3 WHERE chapter_id = $1`, chapterID)
	if got := superseded("first-node", map[string]int64{playbackHash: 1000}); len(got) != 0 {
		t.Fatalf("a chapter being finalized again named a copy: %v", got)
	}
}
