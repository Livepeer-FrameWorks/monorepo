package electedjob

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeSource struct {
	mu     sync.Mutex
	states []State
	err    error
}

func (f *fakeSource) set(states []State, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states, f.err = states, err
}

func (f *fakeSource) Snapshot(context.Context) ([]State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]State(nil), f.states...), f.err
}

// Every replica exports what the store records about a job, so a job whose
// leader cannot be scraped still shows who leads it and when it last
// progressed. A survivor that never held the job exports the leader's
// identity, not its own.
func TestExporterExportsTheStoredLeaderFromAReplicaThatDoesNotLead(t *testing.T) {
	heartbeat := time.Unix(1_800_000_000, 0)
	progress := heartbeat.Add(-time.Minute)
	source := &fakeSource{states: []State{{Job: "ledger:delivery_usage_5m", Holder: "regional-eu-1", Heartbeat: heartbeat, Progress: progress}}}
	survivor := NewExporter(source, "regional-us-1", map[string]time.Duration{"ledger:delivery_usage_5m": 15 * time.Minute}, nil)
	reg := prometheus.NewRegistry()
	if err := survivor.Register(reg); err != nil {
		t.Fatal(err)
	}
	if err := survivor.Observe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(survivor.holderInfo.WithLabelValues("ledger:delivery_usage_5m", "regional-eu-1")); got != 1 {
		t.Fatalf("holder info for regional-eu-1 = %v, want 1", got)
	}
	if got := testutil.ToFloat64(survivor.heartbeat.WithLabelValues("ledger:delivery_usage_5m")); got != float64(heartbeat.Unix()) {
		t.Fatalf("heartbeat = %v, want %d", got, heartbeat.Unix())
	}
	if got := testutil.ToFloat64(survivor.progress.WithLabelValues("ledger:delivery_usage_5m")); got != float64(progress.Unix()) {
		t.Fatalf("progress = %v, want %d", got, progress.Unix())
	}
	if n := testutil.CollectAndCount(survivor.holderInfo); n != 1 {
		t.Fatalf("holder series = %d, want only the stored leader", n)
	}
}

// When leadership moves, the old holder's series disappears at the next read,
// so an alert never joins on a holder the store no longer names. A failed
// read keeps the last records and the last observation time, whose age then
// shows the records are stale.
func TestExporterFollowsLeadershipAndKeepsRecordsWhenTheStoreFails(t *testing.T) {
	now := time.Now()
	source := &fakeSource{states: []State{{Job: "poller", Holder: "a", Heartbeat: now}}}
	exporter := NewExporter(source, "b", nil, nil)
	if err := exporter.Observe(context.Background()); err != nil {
		t.Fatal(err)
	}
	observedAt := testutil.ToFloat64(exporter.observation)

	source.set([]State{{Job: "poller", Holder: "b", Heartbeat: now.Add(time.Second)}}, nil)
	if err := exporter.Observe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(exporter.holderInfo); n != 1 {
		t.Fatalf("holder series after the move = %d, want 1", n)
	}
	if got := testutil.ToFloat64(exporter.holderInfo.WithLabelValues("poller", "b")); got != 1 {
		t.Fatalf("holder b = %v, want 1", got)
	}
	if n := testutil.CollectAndCount(exporter.progress); n != 0 {
		t.Fatalf("progress series = %d for a job that never progressed, want none", n)
	}

	source.set(nil, errors.New("connection refused"))
	if err := exporter.Observe(context.Background()); err == nil {
		t.Fatal("a failed store read reported success")
	}
	if got := testutil.ToFloat64(exporter.holderInfo.WithLabelValues("poller", "b")); got != 1 {
		t.Fatal("a failed read dropped the last recorded holder")
	}
	if got := testutil.ToFloat64(exporter.observation); got < observedAt {
		t.Fatalf("observation time went back to %v", got)
	}
}

// The replica's own identity and each job's deadline are exported before the
// first store read, so they exist even when the store is never readable.
func TestExporterRunExportsIdentityAndDeadlines(t *testing.T) {
	source := &fakeSource{err: errors.New("unreachable")}
	exporter := NewExporter(source, "replica-1", map[string]time.Duration{"poller": time.Minute}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		exporter.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for testutil.ToFloat64(exporter.deadline.WithLabelValues("poller")) != 60 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := testutil.ToFloat64(exporter.replica.WithLabelValues("replica-1")); got != 1 {
		t.Fatalf("replica info = %v, want 1", got)
	}
	if got := testutil.ToFloat64(exporter.deadline.WithLabelValues("poller")); got != 60 {
		t.Fatalf("deadline = %v, want 60", got)
	}
}

// A holder overwrites the previous holder's row; progress keeps its previous
// time on a heartbeat-only write.
func TestPostgresStoreUpsertsOneRowPerJob(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store, err := NewPostgresStore(db, "periscope")
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(`INSERT INTO periscope\.elected_jobs \(job_name, holder, heartbeat_at\)[\s\S]+ON CONFLICT \(job_name\) DO UPDATE[\s\S]+SET holder = EXCLUDED\.holder, heartbeat_at = EXCLUDED\.heartbeat_at$`).
		WithArgs("ledger:x", "a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO periscope\.elected_jobs \(job_name, holder, heartbeat_at, progress_at\)[\s\S]+progress_at = EXCLUDED\.progress_at`).
		WithArgs("ledger:x", "a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT job_name, holder, heartbeat_at, progress_at FROM periscope\.elected_jobs`).
		WillReturnRows(sqlmock.NewRows([]string{"job_name", "holder", "heartbeat_at", "progress_at"}).
			AddRow("ledger:x", "a", time.Unix(10, 0), nil).
			AddRow("ledger:y", "b", time.Unix(20, 0), time.Unix(15, 0)))
	if heldErr := store.Held(context.Background(), "ledger:x", "a"); heldErr != nil {
		t.Fatal(heldErr)
	}
	if progressErr := store.Progressed(context.Background(), "ledger:x", "a"); progressErr != nil {
		t.Fatal(progressErr)
	}
	states, err := store.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 || !states[0].Progress.IsZero() || states[1].Progress.Unix() != 15 {
		t.Fatalf("states = %+v", states)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestNewPostgresStoreRefusesAnUnsafeSchema(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := NewPostgresStore(db, "periscope; DROP TABLE x"); err == nil || !strings.Contains(err.Error(), "invalid schema") {
		t.Fatalf("err = %v, want an invalid schema refusal", err)
	}
}

type failingRecorder struct{ calls int }

func (f *failingRecorder) Held(context.Context, string, string) error {
	f.calls++
	return errors.New("store unreachable")
}

func (f *failingRecorder) Progressed(context.Context, string, string) error {
	f.calls++
	return errors.New("store unreachable")
}

// A record write that fails never reaches the job: reporting is for
// observation only.
func TestReporterNeverFailsTheJob(t *testing.T) {
	rec := &failingRecorder{}
	reporter := NewReporter(rec, "a", nil)
	reporter.Held(context.Background(), "job")
	reporter.Progressed(context.Background(), "job")
	if rec.calls != 2 {
		t.Fatalf("recorder calls = %d, want 2", rec.calls)
	}
	var nilReporter *Reporter
	nilReporter.Held(context.Background(), "job")
	nilReporter.Progressed(context.Background(), "job")
}
