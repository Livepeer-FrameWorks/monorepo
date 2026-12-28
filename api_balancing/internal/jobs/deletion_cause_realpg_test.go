//go:build schema_verify

package jobs

import (
	"bytes"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// deletedRecording leaves a recording and its chapters as a release without
// deletion_cause left them: chapter rows gone, every row without a cause. The
// horizons are relative to the deletion; nil is none.
type deletedRecording struct {
	hash, stream string
	deletedAt    time.Time
	rowMoved     time.Duration // a late node report moved the recording's updated_at
	horizon      any
	chapters     []any  // the horizon of each chapter
	failure      string // the error of a recording that failed
	failedAt     bool   // the row still has the time at which the recording ended
}

func (r deletedRecording) insert(t *testing.T, db *sql.DB) {
	t.Helper()
	started := r.deletedAt.Add(-40 * 24 * time.Hour)
	add := func(hash, kind, origin, id string, updated time.Time, horizon any) {
		retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, origin_type, origin_id,
				dvr_chapter_mode, dvr_window_seconds, started_at, ended_at, created_at, updated_at, retention_until, backend_id)
			VALUES ($1, $2::text, $3::uuid, $4, 'deleted', NULLIF($5, ''), NULLIF($6, ''), CASE WHEN $2::text = 'dvr' THEN 'window_sized_chapters' END, CASE WHEN $2::text = 'dvr' THEN 3600 END,
				$7::timestamptz, CASE WHEN $2::text = 'dvr' THEN $7::timestamptz + INTERVAL '10 days' END, $7, $8, $9::timestamp + $10::interval, 'backend')`,
			hash, kind, retentionTenant, r.stream, origin, id, started, updated, r.deletedAt, horizon)
	}
	add(r.hash, "dvr", "", "", r.deletedAt.Add(r.rowMoved), r.horizon)
	retentionExec(t, db, `UPDATE foghorn.artifacts SET error_message = NULLIF($2, ''), ended_at = CASE WHEN $3 THEN updated_at ELSE ended_at END WHERE artifact_hash = $1`, r.hash, r.failure, r.failedAt)
	for n, horizon := range r.chapters {
		id := control.BuildChapterID(r.hash, control.ChapterModeWindowSized, 3600, started.Add(time.Duration(n)*time.Hour).UnixMilli())
		add(fmt.Sprintf("%s-c%d", r.hash, n), "vod", "dvr_chapter", id, r.deletedAt, horizon)
	}
}

// A chapter goes for the reason its recording did, whatever horizon it carried
// itself, and its ID says which recording that was. A deletion nothing accounts
// for keeps no cause, and its media stays.
func TestDeletedChaptersFollowTheirRecording_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	deleted := time.Now().UTC().Add(-40 * 24 * time.Hour).Truncate(time.Second)
	const past, ahead = "-1 minute", "20 days"
	for _, recording := range []deletedRecording{
		{hash: "keep-same-time", stream: "one", deletedAt: deleted, horizon: past, chapters: []any{past, nil, nil}},
		// A late node report moved the recording. The recording deleted on request
		// half an hour later has the time its chapters have.
		{hash: "keep-moved", stream: "two", deletedAt: deleted, rowMoved: 1829 * time.Second, horizon: past, chapters: []any{past, nil, nil}},
		{hash: "asked-neighbour", stream: "two", deletedAt: deleted.Add(-29 * time.Minute), rowMoved: 29 * time.Minute, horizon: ahead, chapters: []any{nil, ahead}},
		{hash: "asked", stream: "three", deletedAt: deleted, rowMoved: 30 * time.Second, horizon: ahead, chapters: []any{nil}},
		{hash: "right", stream: "three", deletedAt: deleted, horizon: past, chapters: []any{past, nil}},
		// Neither retention nor age takes a recording that has no horizon and did
		// not fail.
		{hash: "asked-forever", stream: "four", deletedAt: deleted, chapters: []any{nil, past}},
		// A failed one can go by its age, also when nothing recorded its error: its
		// row then keeps the time at which it ended.
		{hash: "keep-failed", stream: "four", deletedAt: deleted.Add(-15 * 24 * time.Hour), failure: "no playable segments", chapters: []any{nil}},
		{hash: "keep-silent", stream: "four", deletedAt: deleted, failedAt: true, chapters: []any{nil, past}},
		{hash: "gone", stream: "five", deletedAt: deleted, horizon: ahead, chapters: []any{nil, past}},
	} {
		recording.insert(t, db)
	}
	retentionExec(t, db, `DELETE FROM foghorn.artifacts WHERE artifact_hash = 'gone'`)
	retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, created_at, updated_at, backend_id) VALUES ('clip-unknown', 'clip', $1, 'deleted', $2, $2, 'backend')`, retentionTenant, deleted)
	// An aborted upload has no metadata any more; nothing was stored.
	retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, sync_status, s3_url, created_at, updated_at, backend_id) VALUES ('aborted', 'vod', $1, 'deleted', 'failed', 's3://b/k', $2, $2, 'backend')`, retentionTenant, deleted)
	retentionExec(t, db, `UPDATE foghorn.artifacts SET catalog_synced_rev = catalog_revision`)

	var logged bytes.Buffer
	logger := logging.NewLogger()
	logger.SetOutput(&logged)
	NewPurgeDeletedJob(PurgeDeletedConfig{
		DB: db, Logger: logger, RetentionAge: 30 * 24 * time.Hour, Choices: retentionChoiceFake(answerByName),
		Cleaner: &artifacts.Cleaner{LocalCluster: "cell", LocalBackendID: "backend", S3: &fakeS3{}},
	}).purgeArtifactBytesAndRows(t.Context())

	got := map[string]string{}
	rows, err := db.QueryContext(t.Context(), `SELECT artifact_hash, TRIM(COALESCE(deletion_cause, 'unknown') || ' ' || COALESCE(purge_verdict, '')) FROM foghorn.artifacts`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var hash, state string
		if err := rows.Scan(&hash, &state); err != nil {
			t.Fatal(err)
		}
		got[hash] = state
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for hash, want := range map[string]string{
		"keep-same-time": "retention keep", "keep-same-time-c0": "retention keep", "keep-same-time-c1": "retention keep", "keep-same-time-c2": "retention keep",
		"keep-moved": "retention keep", "keep-moved-c0": "retention keep", "keep-moved-c1": "retention keep", "keep-moved-c2": "retention keep",
		"asked-neighbour": "", "asked-neighbour-c0": "", "asked-neighbour-c1": "", "asked": "", "asked-c0": "", "right": "", "right-c0": "", "right-c1": "", "aborted": "",
		"asked-forever": "", "asked-forever-c0": "", "asked-forever-c1": "", "keep-failed": "retention keep", "keep-failed-c0": "retention keep",
		"keep-silent": "unknown", "keep-silent-c0": "unknown", "keep-silent-c1": "unknown", "gone-c0": "unknown", "gone-c1": "unknown", "clip-unknown": "unknown",
	} {
		if got[hash] != want {
			t.Errorf("%s is %q, want %q (empty is purged)", hash, got[hash], want)
		}
		if named := strings.Contains(logged.String(), retentionTenant+"/"+hash+" ") || strings.Contains(logged.String(), retentionTenant+"/"+hash+`"`); named != (want == "unknown") {
			t.Errorf("the purge log names %s: %t", hash, named)
		}
	}
}

// A requested deletion records its cause in its own transaction, for a
// recording also on chapters that retention had already deleted; the cascade of
// an expired recording records retention.
func TestDeletionRecordsItsCause_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	control.SetDB(db)
	t.Cleanup(func() { control.SetDB(nil) })
	for _, name := range []string{"asked", "expired"} {
		retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, retention_until) VALUES ($1, 'dvr', $2, 's', 'completed', NOW() - INTERVAL '1 day')`, name, retentionTenant)
		for n, state := range []string{"ready", "deleted"} {
			hash := fmt.Sprintf("%s-c%d", name, n)
			retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, status, origin_type, origin_id, deletion_cause, purge_verdict)
				VALUES ($1::text, 'vod', $2, 's', $3::text, 'dvr_chapter', $1::text, CASE WHEN $3::text = 'deleted' THEN 'retention' END, CASE WHEN $3::text = 'deleted' THEN 'keep' END)`, hash, retentionTenant, state)
			retentionExec(t, db, `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, playback_artifact_hash) VALUES ($1::text, $2, 'window_sized_chapters', 3600, $3, $4, 'reclaimed', $1::text)`, hash, name, n*10, n*10+10)
		}
	}
	if _, _, err := control.SoftDeleteDVRAndChapters(t.Context(), "asked", retentionTenant, ""); err != nil {
		t.Fatal(err)
	}
	NewRetentionJob(RetentionConfig{DB: db, Logger: logging.NewLogger(), Choices: retentionChoiceFake(confirmHorizon)}).scan()

	retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status) VALUES ('clip', 'clip', $1, 'ready'), ('vod', 'vod', $1, 'ready'), ('abort', 'vod', $1, 'aborting'), ('abort-stale', 'vod', $1, 'aborting')`, retentionTenant)
	q := foghorndb.New(db)
	for name, remove := range map[string]func() (int64, error){
		"clip": func() (int64, error) {
			return q.DeleteClipCatalog(t.Context(), foghorndb.DeleteClipCatalogParams{ArtifactHash: "clip", TenantID: retentionTenant})
		},
		"vod": func() (int64, error) {
			return q.SoftDeleteVodArtifact(t.Context(), foghorndb.SoftDeleteVodArtifactParams{ArtifactHash: "vod", TenantID: retentionTenant})
		},
		"abort": func() (int64, error) {
			return q.FinalizeVodAbort(t.Context(), foghorndb.FinalizeVodAbortParams{ArtifactHash: "abort", TenantID: retentionTenant})
		},
		"abort-stale": func() (int64, error) {
			return q.MarkAbortingVODDeleted(t.Context(), foghorndb.MarkAbortingVODDeletedParams{ArtifactHash: "abort-stale", TenantID: retentionTenant})
		},
	} {
		if n, err := remove(); err != nil || n != 1 {
			t.Fatalf("%s: deleted %d (%v)", name, n, err)
		}
	}
	for hash, want := range map[string]string{
		"asked": "other", "asked-c0": "other", "asked-c1": "other", "expired": "retention", "expired-c0": "retention", "expired-c1": "retention keep",
		"clip": "other", "vod": "other", "abort": "other", "abort-stale": "other",
	} {
		var got string
		if err := db.QueryRowContext(t.Context(), `SELECT TRIM(COALESCE(deletion_cause, '') || ' ' || COALESCE(purge_verdict, '')) FROM foghorn.artifacts WHERE artifact_hash = $1 AND status = 'deleted'`, hash).Scan(&got); err != nil || got != want {
			t.Errorf("%s is %q (%v), want %q", hash, got, err, want)
		}
	}
}

// updated_at of a deleted artifact is the time of its deletion, which the purge
// counts from. The report of a node that dropped its copy does not move it.
func TestNodeReportKeepsTheDeletionTime_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, sync_status, updated_at)
		SELECT s, 'dvr', $1, s, 'synced', NOW() - INTERVAL '30 minutes' FROM UNNEST(ARRAY['deleted', 'completed']) s`, retentionTenant)
	for hash, moved := range map[string]bool{"deleted": false, "completed": true} {
		if err := foghorndb.New(db).MarkArtifactS3OnlyWhenUnhosted(t.Context(), hash); err != nil {
			t.Fatal(err)
		}
		var got bool
		var location string
		if err := db.QueryRowContext(t.Context(), `SELECT updated_at > NOW() - INTERVAL '1 minute', storage_location FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&got, &location); err != nil || got != moved || location != "s3" {
			t.Errorf("%s: updated_at moved %t, location %s (%v); want moved %t and s3", hash, got, location, err, moved)
		}
	}
}
