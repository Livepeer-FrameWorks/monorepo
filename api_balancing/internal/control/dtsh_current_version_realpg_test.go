//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A chapter finalized again on another node leaves the previous version's
// origin copy behind until that node drops it. That copy and its .dtsh index
// describe other bytes: it must serve neither a peer-relay read nor the
// chapter's index sync, or the previous version's index is stored as the
// new version's.
func TestPreviousChapterVersionIsNoOriginOrIndexSource_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() { FinalizeRetrySeconds = prevRetry })

	start := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Second)
	const recording = "dvrdtshcurrentversion00000000001"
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
	const playbackHash = "dvrdtshcurrentversionpb000000001"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
		VALUES ($1, 'vod', $2::uuid, 'finalizing', 'dvr_chapter', $3, false)`, playbackHash, domainTenant, chapterID)
	finalizeOn := func(node string, attempt int32, size int64) {
		t.Helper()
		exec(`UPDATE foghorn.dvr_chapters SET state = 'finalizing', finalize_node_id = $2, finalize_attempts = $3, playback_artifact_hash = $4
			WHERE chapter_id = $1`, chapterID, node, attempt, playbackHash)
		if _, err := finalizeChapterArtifactTx(t.Context(), chapterID, playbackHash, "/data/vod/"+playbackHash+".mkv", node, attempt,
			size, 10, false, 0, 60000, 60000, false, "[]", nil, logging.NewLogger(), logging.Fields{}); err != nil {
			t.Fatalf("finalize attempt %d on %s: %v", attempt, node, err)
		}
	}
	finalizeOn("first-node", 1, 1000)
	finalizeOn("second-node", 2, 2000)
	exec(`UPDATE foghorn.artifact_nodes SET last_seen_at = NOW() WHERE artifact_hash = $1`, playbackHash)
	exec(`UPDATE foghorn.dvr_chapters SET finalize_started_at = NOW() - INTERVAL '10 minutes' WHERE chapter_id = $1`, chapterID)

	q := foghorndb.New(conn)
	if row, err := firstFreshOrigin(t.Context(), q, foghorndb.ListFreshRelayOriginNodesParams{
		ArtifactHash: playbackHash, RequestingNodeID: "second-node",
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("peer origin for the node holding the new version = %q (err %v), want none: the other copy is the previous version", row.NodeID, err)
	}
	if row, err := firstFreshOrigin(t.Context(), q, foghorndb.ListFreshRelayOriginNodesParams{ArtifactHash: playbackHash}); err != nil || row.NodeID != "second-node" {
		t.Fatalf("peer origin = %q (err %v), want second-node", row.NodeID, err)
	}

	exec(`UPDATE foghorn.artifacts SET sync_status = 'synced', sync_object_key = 'vod/' || artifact_hash || '.mkv' WHERE artifact_hash = $1`, playbackHash)
	missing, err := q.ListFinalizedChaptersMissingDTSH(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var nodes []string
	for _, row := range missing {
		if row.PlaybackArtifactHash.String == playbackHash {
			nodes = append(nodes, row.NodeID)
		}
	}
	if len(nodes) != 1 || nodes[0] != "second-node" {
		t.Fatalf("index sync sources = %v, want only second-node", nodes)
	}
}

// A finalized chapter whose media is not stored has no object for an index to
// sit beside: an index sync for it can only be refused, on every pass of the
// sweep that asks for it. Its index is stored by the media's freeze; once the
// media is stored, a missing index is asked for.
func TestFinalizedChapterAwaitsItsMediaBeforeAnIndexSync_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() { FinalizeRetrySeconds = prevRetry })

	start := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Second)
	const recording = "dvrdtshawaitsmedia00000000000001"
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
	const playbackHash = "dvrdtshawaitsmediapb000000000001"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
		VALUES ($1, 'vod', $2::uuid, 'finalizing', 'dvr_chapter', $3, false)`, playbackHash, domainTenant, chapterID)
	exec(`UPDATE foghorn.dvr_chapters SET state = 'finalizing', finalize_node_id = 'byoc-node', finalize_attempts = 1, playback_artifact_hash = $2
		WHERE chapter_id = $1`, chapterID, playbackHash)
	if _, err := finalizeChapterArtifactTx(t.Context(), chapterID, playbackHash, "/data/vod/"+playbackHash+".mkv", "byoc-node", 1,
		3503489, 10, false, 0, 5000, 5000, false, "[]", nil, logging.NewLogger(), logging.Fields{}); err != nil {
		t.Fatalf("finalize chapter: %v", err)
	}
	exec(`UPDATE foghorn.dvr_chapters SET finalize_started_at = NOW() - INTERVAL '10 minutes' WHERE chapter_id = $1`, chapterID)

	listed := func() bool {
		t.Helper()
		rows, err := foghorndb.New(conn).ListFinalizedChaptersMissingDTSH(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.PlaybackArtifactHash.String == playbackHash {
				return true
			}
		}
		return false
	}
	if listed() {
		t.Fatal("a finalized chapter whose media is not stored is listed for an index sync")
	}
	exec(`UPDATE foghorn.artifacts SET sync_status = 'synced', sync_object_key = 'vod/' || artifact_hash || '.mkv' WHERE artifact_hash = $1`, playbackHash)
	if !listed() {
		t.Fatal("a finalized chapter whose media is stored without its index is not listed for an index sync")
	}
}

// firstFreshOrigin returns the source a reader is given when every node may
// hold the tenant's media, or sql.ErrNoRows.
func firstFreshOrigin(ctx context.Context, q *foghorndb.Queries, arg foghorndb.ListFreshRelayOriginNodesParams) (foghorndb.ListFreshRelayOriginNodesRow, error) {
	rows, err := q.ListFreshRelayOriginNodes(ctx, arg)
	if err != nil {
		return foghorndb.ListFreshRelayOriginNodesRow{}, err
	}
	if len(rows) == 0 {
		return foghorndb.ListFreshRelayOriginNodesRow{}, sql.ErrNoRows
	}
	return rows[0], nil
}
