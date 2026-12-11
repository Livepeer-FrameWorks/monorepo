package server

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// A worker that is mid-statement when the service stops finishes that statement on an open pool: the pool closes
// only after every worker has returned, so the worker never sees "sql: database is closed".
func TestStopWorkersThenCloseClosesThePoolAfterTheWorkersReturn(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec("UPDATE outbox").WillDelayFor(100 * time.Millisecond).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectClose()

	workers := NewWorkers()
	started := make(chan struct{})
	statementErr := make(chan error, 1)
	workers.Go(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		// The statement in flight when shutdown began runs to completion on a context of its own.
		_, execErr := db.ExecContext(context.Background(), "UPDATE outbox SET claimed = false")
		statementErr <- execErr
	})
	<-started

	logger, logs := logtest.NewNullLogger()
	StopWorkersThenClose(workers, logger, db.Close)

	if execErr := <-statementErr; execErr != nil {
		t.Fatalf("worker statement during shutdown failed: %v", execErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	for _, entry := range logs.AllEntries() {
		if entry.Level <= logrus.WarnLevel {
			t.Fatalf("clean shutdown logged %s: %s", entry.Level, entry.Message)
		}
	}
}

// Stop cancels the workers' context before it waits, so a worker blocked on its context returns.
func TestWorkersStopCancelsAndWaits(t *testing.T) {
	workers := NewWorkers()
	returned := make(chan struct{})
	workers.Go(func(ctx context.Context) {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		close(returned)
	})
	if !workers.Stop(t.Context()) {
		t.Fatal("Stop reported a worker still running")
	}
	select {
	case <-returned:
	default:
		t.Fatal("Stop returned before the worker did")
	}
	if workers.Context().Err() == nil {
		t.Fatal("workers' context was not cancelled")
	}
	ran := make(chan struct{}, 1)
	workers.Go(func(context.Context) { ran <- struct{}{} })
	if !workers.Stop(t.Context()) {
		t.Fatal("a second Stop reported a worker still running")
	}
	select {
	case <-ran:
		t.Fatal("work handed to a stopped set ran")
	default:
	}
}

// A worker that ignores cancellation cannot hold the service open: Stop gives up when its context ends and
// StopWorkersThenClose still closes the resource, with a warning.
func TestStopWorkersThenCloseGivesUpOnAStuckWorker(t *testing.T) {
	workers := NewWorkers()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	workers.Go(func(context.Context) { <-release })

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if workers.Stop(ctx) {
		t.Fatal("Stop reported a stuck worker as returned")
	}
}
