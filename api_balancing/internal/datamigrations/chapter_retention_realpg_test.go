//go:build schema_verify

package datamigrations

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/datamigratetest"
	_ "github.com/lib/pq"
)

// A chapter that a stop race left without a retention takes its recording's. A chapter of a recording kept
// forever, a chapter that already has a retention, a deleted chapter and an operator hold stay as they are.
func TestChapterRetentionBackfillTakesTheRecordingsRetention_RealPG(t *testing.T) {
	db := datamigratetest.StartPostgres(t, "foghorn")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const tenantID = "11111111-1111-4111-8111-1111111111f2"
	recordingUntil := time.Date(2027, 1, 2, 5, 31, 8, 0, time.UTC)
	ownUntil := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	hold := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	recording := func(hash string, until sql.NullTime) {
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, retention_until)
			VALUES ($1, 'dvr', $2, 'completed', $3)`, hash, tenantID, until)
	}
	chapter := func(recordingHash, chapterID, playback, status string, until, operatorHold sql.NullTime) {
		exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms, state)
			VALUES ($1, $2, 'fixed_interval', 0, 60000, 'closed')`, chapterID, recordingHash)
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id,
				library_visible, retention_until, operator_retain_until)
			VALUES ($1, 'vod', $2, $3, 'dvr_chapter', $4, false, $5, $6)`, playback, tenantID, status, chapterID, until, operatorHold)
	}
	none := sql.NullTime{}
	at := func(v time.Time) sql.NullTime { return sql.NullTime{Time: v, Valid: true} }

	recording("backfillrecordingwithretention01", at(recordingUntil))
	chapter("backfillrecordingwithretention01", "racedlast", "backfillracedlastchapter00000001", "ready", none, none)
	chapter("backfillrecordingwithretention01", "racedheld", "backfillracedheldchapter00000001", "ready", none, at(hold))
	chapter("backfillrecordingwithretention01", "inherited", "backfillinheritedchapter00000001", "ready", at(ownUntil), none)
	chapter("backfillrecordingwithretention01", "deleted", "backfilldeletedchapter0000000001", "deleted", none, none)
	recording("backfillrecordingkeptforever0001", none)
	chapter("backfillrecordingkeptforever0001", "forever", "backfillforeverchapter0000000001", "ready", none, none)

	t.Cleanup(datamigrate.ReplaceRegistryForTest())
	datamigrate.Register(datamigrate.Migration{
		ID: ChapterRetentionID, Service: "foghorn", IntroducedIn: "v0.3.26",
		Description: "chapter retention", Run: runChapterRetention, Verify: verifyChapterRetention,
	})
	if err := verifyChapterRetention(ctx, db); err == nil {
		t.Fatal("verify accepted chapters without their recording's retention")
	}
	for {
		progress, err := runChapterRetention(ctx, db, datamigrate.RunOptions{BatchSize: 1})
		if err != nil {
			t.Fatal(err)
		}
		if progress.Done {
			break
		}
	}
	if err := verifyChapterRetention(ctx, db); err != nil {
		t.Fatal(err)
	}

	for _, want := range []struct {
		playback  string
		retention sql.NullTime
		hold      sql.NullTime
	}{
		{"backfillracedlastchapter00000001", at(recordingUntil), none},
		{"backfillracedheldchapter00000001", at(recordingUntil), at(hold)},
		{"backfillinheritedchapter00000001", at(ownUntil), none},
		{"backfilldeletedchapter0000000001", none, none},
		{"backfillforeverchapter0000000001", none, none},
	} {
		var retention, operatorHold sql.NullTime
		if err := db.QueryRowContext(ctx, `SELECT retention_until, operator_retain_until FROM foghorn.artifacts WHERE artifact_hash = $1`,
			want.playback).Scan(&retention, &operatorHold); err != nil {
			t.Fatal(err)
		}
		if retention.Valid != want.retention.Valid || (retention.Valid && !retention.Time.Equal(want.retention.Time)) {
			t.Errorf("%s retention_until = %v (valid=%v), want %v (valid=%v)", want.playback, retention.Time, retention.Valid,
				want.retention.Time, want.retention.Valid)
		}
		if operatorHold.Valid != want.hold.Valid || (operatorHold.Valid && !operatorHold.Time.Equal(want.hold.Time)) {
			t.Errorf("%s operator_retain_until = %v, want %v", want.playback, operatorHold, want.hold)
		}
	}
}
