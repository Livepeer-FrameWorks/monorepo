package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/electedjob"
)

type pollerJobRecords struct{ held, progressed int }

func (r *pollerJobRecords) Held(_ context.Context, job, _ string) error {
	if job == HealthPollerElectedJob {
		r.held++
	}
	return nil
}

func (r *pollerJobRecords) Progressed(_ context.Context, job, _ string) error {
	if job == HealthPollerElectedJob {
		r.progressed++
	}
	return nil
}

// The elected poller records that it holds the election before each round
// and that the round progressed once it finished, so every Quartermaster
// replica can export who polls and when it last finished a round, even when
// the poller itself cannot be scraped. A failed round records no progress.
func TestElectedPollRoundRecordsHoldAndProgress(t *testing.T) {
	records := &pollerJobRecords{}
	reporter := electedjob.NewReporter(records, "qm-a", nil)
	if err := runElectedPollRound(context.Background(), reporter, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := runElectedPollRound(context.Background(), reporter, func() error { return errors.New("list failed") }); err == nil {
		t.Fatal("a failed round reported success")
	}
	if records.held != 2 || records.progressed != 1 {
		t.Fatalf("held %d, progressed %d; want 2 and 1", records.held, records.progressed)
	}
}

// The progress deadline covers several jittered rounds, so one slow or failed
// round does not alert.
func TestHealthPollerProgressDeadlineCoversSeveralRounds(t *testing.T) {
	interval := 30 * time.Second
	if got := HealthPollerProgressDeadline(interval); got < 3*(interval+interval/4) {
		t.Fatalf("deadline %s does not cover three jittered rounds of %s", got, interval)
	}
}
