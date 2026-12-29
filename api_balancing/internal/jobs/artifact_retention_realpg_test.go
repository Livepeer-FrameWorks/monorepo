//go:build schema_verify

package jobs

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestRetentionKeepsPermanentMedia_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	cases := []struct {
		hash, kind, state, origin, deadline, want string
	}{
		{"permanent-vod", "vod", "ready", "", "", "ready"},
		{"permanent-clip", "clip", "ready", "", "", "ready"},
		{"processing-vod", "vod", "processing", "", "", "processing"},
		{"failed-clip", "clip", "failed", "", "", "deleted"},
		{"expired-vod", "vod", "ready", "", "1 day", "deleted"},
		{"permanent-chapter", "vod", "ready", "dvr_chapter", "", "ready"},
		{"permanent-dvr", "dvr", "completed", "", "", "completed"},
	}
	for _, test := range cases {
		retentionExec(t, db, `INSERT INTO foghorn.artifacts
			(artifact_hash,artifact_type,tenant_id,status,origin_type,created_at,retention_until)
			VALUES ($1,$2,$3::uuid,$4,NULLIF($5,''),NOW()-INTERVAL '31 days',
			CASE WHEN $6='' THEN NULL ELSE NOW()-$6::interval END)`,
			test.hash, test.kind, retentionTenant, test.state, test.origin, test.deadline)
	}
	job := NewRetentionJob(RetentionConfig{DB: db, Logger: logging.NewLogger(), Choices: retentionChoiceFake(confirmHorizon)})
	job.scan()
	for _, test := range cases {
		t.Run(test.hash, func(t *testing.T) {
			var got string
			if err := db.QueryRow(`SELECT status FROM foghorn.artifacts WHERE tenant_id=$1::uuid AND artifact_hash=$2`, retentionTenant, test.hash).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("31-day-old %s = %s; want %s", test.hash, got, test.want)
			}
		})
	}
	t.Run("failed artifact recovered after selection", func(t *testing.T) {
		retentionExec(t, db, `INSERT INTO foghorn.artifacts
			(artifact_hash,artifact_type,tenant_id,status,created_at)
			VALUES ('recovered-clip','clip',$1::uuid,'failed',NOW()-INTERVAL '31 days')`, retentionTenant)
		q := foghorndb.New(db)
		selected, err := q.ListAgedFailedArtifacts(t.Context(), foghorndb.ListAgedFailedArtifactsParams{RetentionDays: 30, PageLimit: 10})
		if err != nil || len(selected) != 1 || selected[0].ArtifactHash != "recovered-clip" {
			t.Fatalf("failed candidate = %v, %v", selected, err)
		}
		retentionExec(t, db, `UPDATE foghorn.artifacts SET status='ready' WHERE tenant_id=$1::uuid AND artifact_hash='recovered-clip'`, retentionTenant)
		_, err = q.ExpireArtifactIfStillEligible(t.Context(), foghorndb.ExpireArtifactIfStillEligibleParams{
			ArtifactHash: "recovered-clip", RetentionDays: 30,
		})
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("recovered permanent clip expired: %v; want no eligible row", err)
		}
	})
}

// The age rule pages by creation time, then hash. A page can end between
// artifacts of one time.
func TestListAgedFailedArtifactsPagesByAge_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, created_at, retention_until)
		SELECT h, k, $1::uuid, s, date_trunc('day', NOW()) - make_interval(days => d), until
		FROM (VALUES ('a-late', 'clip', 'failed', 31, NULL::timestamptz), ('b-same', 'clip', 'failed', 33, NULL), ('c-same', 'vod', 'failed', 33, NULL),
			('d-same', 'clip', 'failed', 33, NULL), ('z-first', 'clip', 'failed', 39, NULL), ('young', 'clip', 'failed', 3, NULL),
			('recording', 'dvr', 'failed', 33, NULL), ('there', 'clip', 'ready', 33, NULL), ('dated', 'clip', 'failed', 33, NOW())) AS v(h, k, s, d, until)`, retentionTenant)
	for _, size := range []int32{1, 2, 10} {
		var got []string
		page := foghorndb.ListAgedFailedArtifactsParams{RetentionDays: 30, PageLimit: size}
		for range 10 {
			rows, err := foghorndb.New(db).ListAgedFailedArtifacts(t.Context(), page)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				got = append(got, row.ArtifactHash)
				page.AfterCreatedAt, page.AfterHash = row.CreatedAt, row.ArtifactHash
			}
			if len(rows) == 0 {
				break
			}
		}
		if want := []string{"z-first", "b-same", "c-same", "d-same", "a-late"}; !slices.Equal(got, want) {
			t.Errorf("pages of %d list %v, want %v", size, got, want)
		}
	}
}

// A page can end between artifacts of one horizon. The next page continues with
// the rest of them, and a chapter comes with its recording.
func TestListExpiredArtifactsPagesByHorizon_RealPG(t *testing.T) {
	db := startRealPGForCleanup(t)
	retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, operator_retain_until, created_at, ended_at, retention_until)
		SELECT h, k, $1::uuid, s, o, held, NOW() - INTERVAL '40 days', NOW() - INTERVAL '39 days', date_trunc('day', NOW()) - make_interval(days => d)
		FROM (VALUES ('a-late', 'clip', 'ready', '', NULL::timestamptz, 1), ('b-same', 'clip', 'ready', '', NULL, 3), ('c-same', 'vod', 'failed', 'dvr_chapter', NULL, 3),
			('d-same', 'dvr', 'completed', '', NULL, 3), ('z-first', 'clip', 'ready', '', NULL, 9), ('gone', 'clip', 'deleted', '', NULL, 3),
			('held', 'clip', 'ready', '', NOW() + INTERVAL '1 day', 3), ('future', 'clip', 'ready', '', NULL, -3)) AS v(h, k, s, o, held, d)`, retentionTenant)
	retentionExec(t, db, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, created_at) VALUES ('forever', 'clip', $1::uuid, 'ready', NOW() - INTERVAL '40 days')`, retentionTenant)
	retentionExec(t, db, `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, playback_artifact_hash)
		VALUES ('chapter-id', 'd-same', 'window_sized_chapters', 3600, 0, 3600000, 'failed_permanent', 'c-same')`)
	for _, size := range []int32{1, 2, 10} {
		var got []string
		page := foghorndb.ListExpiredArtifactsParams{PageLimit: size}
		for range 10 {
			rows, err := foghorndb.New(db).ListExpiredArtifacts(t.Context(), page)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				got = append(got, row.ArtifactHash)
				if want := map[string]string{"c-same": "d-same"}[row.ArtifactHash]; row.RecordingHash != want {
					t.Errorf("%s belongs to recording %q, want %q", row.ArtifactHash, row.RecordingHash, want)
				}
				page.AfterUntil, page.AfterHash = row.RetentionUntil.Time, row.ArtifactHash
			}
			if len(rows) == 0 {
				break
			}
		}
		if want := []string{"z-first", "b-same", "c-same", "d-same", "a-late"}; !slices.Equal(got, want) {
			t.Errorf("pages of %d list %v, want %v", size, got, want)
		}
	}
}
