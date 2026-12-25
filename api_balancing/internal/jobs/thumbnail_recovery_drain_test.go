package jobs

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

// Every replica selects the same oldest superseded versions, so each settles a
// share of a full batch. A replica keeps draining while rows are left due;
// stopping at the first pass below a full batch caps the whole cell at about
// one batch per interval, under the rate a live stream supersedes versions.
func TestThumbnailRecoveryKeepsDrainingWhileRowsAreLeftDue(t *testing.T) {
	logger, _ := logrustest.NewNullLogger()
	passes := 0
	job := &ThumbnailRecoveryJob{logger: logger, batch: 20, stopCh: make(chan struct{}),
		recoverPass: func(context.Context, *sql.DB, time.Time, int) (control.ThumbnailRecoveryPass, error) {
			passes++
			if passes <= 5 {
				return control.ThumbnailRecoveryPass{Collected: 4, Backlog: true}, nil
			}
			return control.ThumbnailRecoveryPass{Collected: 2}, nil
		}}
	gced := job.drainGuardedRecovery().gced
	if passes != 6 || gced != 22 {
		t.Fatalf("passes = %d, collected = %d; want 6 passes collecting 22", passes, gced)
	}
}

// A full selection that this replica could not settle any of is held by
// other replicas or completions: the drain stops instead of spinning.
func TestThumbnailRecoveryStopsWhenAFullSelectionSettlesNothing(t *testing.T) {
	logger, _ := logrustest.NewNullLogger()
	passes := 0
	job := &ThumbnailRecoveryJob{logger: logger, batch: 20, stopCh: make(chan struct{}),
		recoverPass: func(context.Context, *sql.DB, time.Time, int) (control.ThumbnailRecoveryPass, error) {
			passes++
			return control.ThumbnailRecoveryPass{Backlog: true}, nil
		}}
	job.drainGuardedRecovery()
	if passes != 1 {
		t.Fatalf("passes = %d, want 1", passes)
	}
}

// A backlog of failed attempts is drained across passes like the other guarded phases: a pass that only discarded
// failed attempts from a full selection is progress, so the drain goes on.
func TestThumbnailRecoveryKeepsDrainingFailedAttemptsWhileRowsAreLeftDue(t *testing.T) {
	logger, _ := logrustest.NewNullLogger()
	passes := 0
	job := &ThumbnailRecoveryJob{logger: logger, batch: 20, stopCh: make(chan struct{}),
		recoverPass: func(context.Context, *sql.DB, time.Time, int) (control.ThumbnailRecoveryPass, error) {
			passes++
			if passes <= 5 {
				return control.ThumbnailRecoveryPass{Discarded: 20, Backlog: true}, nil
			}
			return control.ThumbnailRecoveryPass{Discarded: 3}, nil
		}}
	if discarded := job.drainGuardedRecovery().discarded; passes != 6 || discarded != 103 {
		t.Fatalf("passes = %d, discarded = %d; want 6 passes discarding 103", passes, discarded)
	}
}
