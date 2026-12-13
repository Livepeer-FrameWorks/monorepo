package grpc

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/electedjob"
)

type sweepJobRecords struct {
	mu               sync.Mutex
	held, progressed int
}

func (r *sweepJobRecords) Held(_ context.Context, job, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job == MediaAuthoritySweepsElectedJob {
		r.held++
	}
	return nil
}

func (r *sweepJobRecords) Progressed(_ context.Context, job, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job == MediaAuthoritySweepsElectedJob {
		r.progressed++
	}
	return nil
}

// The sweep leader records that it holds the election when it wins it and
// then at most once a minute, though every sweep asks the election (the
// activation backlog does so every second), and records progress after each
// sweep that finished, so every Commodore replica can export who sweeps and
// when it last finished a sweep even when the leader cannot be scraped.
func TestMediaAuthoritySweepsRecordHoldAndProgress(t *testing.T) {
	records := &sweepJobRecords{}
	s := &CommodoreServer{electedJobs: electedjob.NewReporter(records, "commodore-a", nil)}
	ctx := context.Background()
	start := time.Unix(1_800_000_000, 0)
	for i := 0; i < 90; i++ {
		s.noteMediaAuthoritySweepsHeld(ctx, start.Add(time.Duration(i)*time.Second))
	}
	if records.held != 2 {
		t.Fatalf("90 seconds of leadership checks recorded %d holds, want 2 (one at election, one a minute later)", records.held)
	}
	if err := s.runElectedMediaAuthoritySweep(ctx, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.runElectedMediaAuthoritySweep(ctx, func() error { return errors.New("list tenants failed") }); err == nil {
		t.Fatal("a failed sweep reported success")
	}
	if records.progressed != 1 {
		t.Fatalf("progress recorded %d times, want once for the one sweep that finished", records.progressed)
	}
}

// A replica without an elected-job store records nothing and still sweeps.
func TestMediaAuthoritySweepsRunWithoutAJobStore(t *testing.T) {
	s := &CommodoreServer{}
	s.noteMediaAuthoritySweepsHeld(context.Background(), time.Now())
	ran := false
	if err := s.runElectedMediaAuthoritySweep(context.Background(), func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("sweep ran %v err %v", ran, err)
	}
}

// The progress deadline outlasts a missed hourly reconciliation and a missed
// hourly retention sweep together, so one failed sweep does not alert.
func TestMediaAuthoritySweepsProgressDeadlineCoversAMissedSweep(t *testing.T) {
	if got := MediaAuthoritySweepsProgressDeadline(); got <= 2*mediaAuthorityReconcileInterval || got <= 2*mediaAuthorityRetentionInterval {
		t.Fatalf("deadline %s does not outlast two hourly sweeps", got)
	}
}
