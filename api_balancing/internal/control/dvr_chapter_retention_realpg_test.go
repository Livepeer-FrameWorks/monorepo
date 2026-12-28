//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
)

const chapterRetentionRecording = "dvrchapterretentionrace000000001"

// chapterRetentionRecordingAtStop is a recording that is stopping: its retention is not set yet, and its last
// chapter is closed with no playback artifact.
func chapterRetentionRecordingAtStop(t *testing.T, conn *sql.DB, chapterID string) {
	t.Helper()
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	insertReplayRecording(t, conn, replayRecording{hash: chapterRetentionRecording, status: "stopping",
		mode: sql.NullString{String: ChapterModeFixedInterval, Valid: true}, start: start, end: start.Add(30 * time.Minute)})
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms, state)
		VALUES ($1, $2, 'fixed_interval', $3::bigint, $3::bigint + 1800000, 'closed')`,
		chapterID, chapterRetentionRecording, start.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

// ensureChapterPlaybackRow allocates the chapter's playback artifact as the chapter finalization queue does.
func ensureChapterPlaybackRow(ctx context.Context, dbtx foghorndb.DBTX, chapterID, playbackHash string) error {
	return foghorndb.New(dbtx).EnsureChapterPlaybackArtifact(ctx, foghorndb.EnsureChapterPlaybackArtifactParams{
		ArtifactHash: playbackHash, TenantID: domainTenant, DvrHash: chapterRetentionRecording,
		InternalName:       sql.NullString{String: "vod+" + playbackHash, Valid: true},
		StreamInternalName: sql.NullString{String: "stream", Valid: true},
		ChapterID:          sql.NullString{String: chapterID, Valid: true},
	})
}

// finalizeChapterRetentionRecording sets the recording's retention and copies it to its chapters in one
// transaction, as FinalizeDVR does.
func finalizeChapterRetentionRecording(ctx context.Context, conn *sql.DB, until time.Time) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE foghorn.artifacts SET status = 'completed', retention_until = $2 WHERE artifact_hash = $1`,
		chapterRetentionRecording, until); err != nil {
		return err
	}
	if _, err := PropagateChapterRetentionTx(ctx, tx, domainTenant, chapterRetentionRecording, until); err != nil {
		return err
	}
	return tx.Commit()
}

func claimChapterPlayback(t *testing.T, conn *sql.DB, chapterID, playbackHash string) {
	t.Helper()
	if _, err := foghorndb.New(conn).ClaimDVRChapterFinalization(t.Context(), foghorndb.ClaimDVRChapterFinalizationParams{
		PlaybackArtifactHash: sql.NullString{String: playbackHash, Valid: true}, FinalizeNodeID: "node-a",
		ChapterID: chapterID, StaleSeconds: 600, SourceOmittedSequences: []int64{},
	}); err != nil {
		t.Fatalf("claim chapter finalization: %v", err)
	}
}

func chapterRetention(t *testing.T, conn *sql.DB, playbackHash string) sql.NullTime {
	t.Helper()
	var until sql.NullTime
	if err := conn.QueryRowContext(t.Context(), `SELECT retention_until FROM foghorn.artifacts WHERE artifact_hash = $1`, playbackHash).Scan(&until); err != nil {
		t.Fatal(err)
	}
	return until
}

func wantChapterRetention(t *testing.T, conn *sql.DB, playbackHash string, want time.Time) {
	t.Helper()
	got := chapterRetention(t, conn, playbackHash)
	if !got.Valid || !got.Time.Equal(want) {
		t.Fatalf("chapter retention_until = %v (valid=%v), want the recording's %v: the chapter outlives its recording's retention",
			got.Time, got.Valid, want)
	}
}

// A recording's last chapter closes when the recording stops. Its playback artifact is allocated while the
// recording's retention is still unset, and FinalizeDVR sets the recording's retention before the chapter's row
// names that artifact. Whatever the order, the chapter ends up with the recording's retention.
func TestLastChapterCarriesItsRecordingsRetentionWhateverTheStopOrder_RealPG(t *testing.T) {
	until := time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Millisecond)
	orders := []struct {
		name string
		run  func(t *testing.T, conn *sql.DB, chapterID, playback string)
	}{
		{"allocated before finalize, named after", func(t *testing.T, conn *sql.DB, chapterID, playback string) {
			if err := ensureChapterPlaybackRow(t.Context(), conn, chapterID, playback); err != nil {
				t.Fatal(err)
			}
			if err := finalizeChapterRetentionRecording(t.Context(), conn, until); err != nil {
				t.Fatal(err)
			}
			claimChapterPlayback(t, conn, chapterID, playback)
		}},
		{"allocated after finalize", func(t *testing.T, conn *sql.DB, chapterID, playback string) {
			if err := finalizeChapterRetentionRecording(t.Context(), conn, until); err != nil {
				t.Fatal(err)
			}
			if err := ensureChapterPlaybackRow(t.Context(), conn, chapterID, playback); err != nil {
				t.Fatal(err)
			}
			claimChapterPlayback(t, conn, chapterID, playback)
		}},
		{"allocation in flight while finalize commits", func(t *testing.T, conn *sql.DB, chapterID, playback string) {
			tx, err := conn.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if err := ensureChapterPlaybackRow(t.Context(), tx, chapterID, playback); err != nil {
				t.Fatal(err)
			}
			finalized := make(chan error, 1)
			go func() { finalized <- finalizeChapterRetentionRecording(context.Background(), conn, until) }()
			select {
			case err := <-finalized:
				t.Logf("finalize committed before the allocation (err=%v)", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-finalized:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("finalize did not finish")
			}
			claimChapterPlayback(t, conn, chapterID, playback)
		}},
		{"finalize in flight while the allocation runs", func(t *testing.T, conn *sql.DB, chapterID, playback string) {
			tx, err := conn.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET status = 'completed', retention_until = $2 WHERE artifact_hash = $1`,
				chapterRetentionRecording, until); err != nil {
				t.Fatal(err)
			}
			allocated := make(chan error, 1)
			go func() { allocated <- ensureChapterPlaybackRow(context.Background(), conn, chapterID, playback) }()
			time.Sleep(300 * time.Millisecond)
			if _, err := PropagateChapterRetentionTx(t.Context(), tx, domainTenant, chapterRetentionRecording, until); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-allocated:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("allocation did not finish")
			}
			claimChapterPlayback(t, conn, chapterID, playback)
		}},
	}
	for _, o := range orders {
		t.Run(o.name, func(t *testing.T) {
			conn := startRealPG(t)
			prev := db
			SetDB(conn)
			t.Cleanup(func() { SetDB(prev) })
			const chapterID, playback = "lastchapter", "lastchapterplayback0000000000001"
			chapterRetentionRecordingAtStop(t, conn, chapterID)
			o.run(t, conn, chapterID, playback)
			wantChapterRetention(t, conn, playback, until)
		})
	}
}

// A recording kept forever leaves its chapters without a retention.
func TestChapterOfARecordingKeptForeverHasNoRetention_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	const chapterID, playback = "foreverchapter", "foreverchapterplayback0000000001"
	chapterRetentionRecordingAtStop(t, conn, chapterID)
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET status = 'completed' WHERE artifact_hash = $1`, chapterRetentionRecording); err != nil {
		t.Fatal(err)
	}
	if err := ensureChapterPlaybackRow(t.Context(), conn, chapterID, playback); err != nil {
		t.Fatal(err)
	}
	if got := chapterRetention(t, conn, playback); got.Valid {
		t.Fatalf("chapter of a recording kept forever has retention %v", got.Time)
	}
}

// Foghorn replicas woken together allocate the same chapter's playback artifact at once, and FinalizeDVR
// holding the recording's row releases them in the same instant. Every allocation succeeds and the chapter
// keeps one row: the row the others raced to insert is the one they allocate.
func TestConcurrentChapterPlaybackAllocationsAllSucceed_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	// Every allocation, the transaction holding the recording and the lock poll each need a connection.
	conn.SetMaxOpenConns(40)
	chapterRetentionRecordingAtStop(t, conn, "concurrentallocseed")
	var collided atomic.Int64
	prevCollided := chapterPlaybackAllocationCollided
	chapterPlaybackAllocationCollided = func() { collided.Add(1) }
	t.Cleanup(func() { chapterPlaybackAllocationCollided = prevCollided })
	// About one simultaneous insert in a hundred passes the arbiter's pre-check with another; rounds stop
	// at the first round whose collisions the allocation absorbed.
	const rounds, replicas = 200, 32
	for round := range rounds {
		chapterID := fmt.Sprintf("concurrentalloc%02d", round)
		playback := fmt.Sprintf("concurrentallocplayback%09d", round)
		// FinalizeDVR's update holds the recording's row; each allocation's FOR SHARE waits on it.
		finalize, err := conn.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := finalize.ExecContext(t.Context(), `SELECT 1 FROM foghorn.artifacts WHERE artifact_hash = $1 FOR UPDATE`, chapterRetentionRecording); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		errs := make(chan error, replicas)
		var wg sync.WaitGroup
		for range replicas {
			wg.Go(func() {
				<-start
				errs <- EnsureChapterPlaybackArtifact(context.Background(), conn, foghorndb.EnsureChapterPlaybackArtifactParams{
					ArtifactHash: playback, TenantID: domainTenant, DvrHash: chapterRetentionRecording,
					InternalName:       sql.NullString{String: playback, Valid: true},
					StreamInternalName: sql.NullString{String: "stream", Valid: true},
					ChapterID:          sql.NullString{String: chapterID, Valid: true},
				})
			})
		}
		close(start)
		waitForLockWaiters(t, conn, replicas)
		if err := finalize.Commit(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: a replica's allocation of a chapter another replica allocated at the same time failed: %v", round, err)
			}
		}
		var rows int
		if err := conn.QueryRowContext(t.Context(), `SELECT count(*) FROM foghorn.artifacts WHERE origin_type = 'dvr_chapter' AND origin_id = $1`, chapterID).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Fatalf("round %d: chapter has %d playback artifacts, want 1", round, rows)
		}
		if collided.Load() > 0 {
			break
		}
	}
	collisions := collided.Load()
	t.Logf("%d allocations lost the insert to another replica", collisions)
	if collisions == 0 {
		t.Fatal("no allocation lost the insert to another replica, so the race was never exercised")
	}
}

// waitForLockWaiters waits until n sessions wait on a row lock.
func waitForLockWaiters(t *testing.T, conn *sql.DB, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := conn.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database()`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d allocations wait on the recording's row lock", waiting, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
