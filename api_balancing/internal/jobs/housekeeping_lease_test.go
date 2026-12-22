package jobs

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"

	"github.com/DATA-DOG/go-sqlmock"
)

// The housekeeping jobs renew their claims while they work, so a claim's
// lease is short and a batch is sized by the work it holds back from peers,
// not by how much of it fits in one lease.
func TestHousekeepingJobsLeaseAMinuteAndSizeBatchesByWork(t *testing.T) {
	stream := NewStreamCleanupJob(StreamCleanupConfig{BatchSize: 50})
	if stream.leaseTTL > time.Minute || stream.batchSize != 50 {
		t.Fatalf("stream cleanup lease %s batch %d; want at most a minute and the configured 50", stream.leaseTTL, stream.batchSize)
	}
	staging := NewStagingCleanupJob(StagingCleanupConfig{})
	if staging.leaseTTL > time.Minute {
		t.Fatalf("staging cleanup lease %s; want at most a minute", staging.leaseTTL)
	}
	recovery := NewThumbnailRecoveryJob(ThumbnailRecoveryConfig{Batch: 50})
	if recovery.leaseTTL > time.Minute || recovery.batch != 50 {
		t.Fatalf("thumbnail recovery lease %s batch %d; want at most a minute and the configured 50", recovery.leaseTTL, recovery.batch)
	}
}

// leaseRecorder is a lease renewer that counts renewals per claim and reports
// the claims in lost as no longer held.
type leaseRecorder struct {
	mu       sync.Mutex
	renewals map[string]int
	lost     map[string]bool
}

func (r *leaseRecorder) RenewLease(_ context.Context, id, _ string, _ time.Duration) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.renewals == nil {
		r.renewals = map[string]int{}
	}
	r.renewals[id]++
	return !r.lost[id], nil
}

func (r *leaseRecorder) count(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.renewals[id]
}

// holdWork blocks for hold unless ctx ends first, and reports whether it did.
func holdWork(ctx context.Context, hold time.Duration) (ended bool) {
	select {
	case <-time.After(hold):
		return false
	case <-ctx.Done():
		return true
	}
}

// holdingThumbS3 is a local store whose prefix sweep takes hold.
type holdingThumbS3 struct {
	hold  time.Duration
	ended atomic.Bool
	calls atomic.Int32
}

func (s *holdingThumbS3) Delete(context.Context, string) error { return nil }
func (s *holdingThumbS3) ParseS3URL(string) (string, error)    { return "", nil }
func (s *holdingThumbS3) DeletePrefix(ctx context.Context, _ string) (int, error) {
	s.calls.Add(1)
	if holdWork(ctx, s.hold) {
		s.ended.Store(true)
		return 0, ctx.Err()
	}
	return 1, nil
}

// testHousekeepingLease leaves a renewal tick room to run late on a loaded
// host: the worker renews at a third of the lease, and a renewal that misses
// the lease cuts the sweep short.
const testHousekeepingLease = 250 * time.Millisecond

func newLeasedStreamCleanupJob(t *testing.T, store *holdingThumbS3, renewer *leaseRecorder) *StreamCleanupJob {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mockDB.Close() })
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery("UPDATE foghorn.stream_cleanup_obligation o").
		WillReturnRows(sqlmock.NewRows([]string{"asset_key", "tenant_id", "backend_id", "lease_token"}).
			AddRow("stream-1", "tenant-1", "be-local", "token-1"))
	return &StreamCleanupJob{
		db:          mockDB,
		cleaner:     &artifacts.Cleaner{LocalCluster: "local", S3: store, LocalBackendID: "be-local"},
		logger:      logging.NewLogger(),
		interval:    time.Hour,
		batchSize:   5,
		backoffBase: time.Minute,
		leaseTTL:    testHousekeepingLease,
		itemTimeout: time.Minute,
		renewer:     renewer,
		stopCh:      make(chan struct{}),
	}
}

// A thumbnail sweep that outlasts several leases keeps its obligation: the
// worker renews the claim while it sweeps, so no peer may claim the
// obligation and sweep it a second time meanwhile.
func TestStreamCleanupRenewsItsClaimWhileASweepOutlastsTheLease(t *testing.T) {
	store := &holdingThumbS3{hold: 6 * testHousekeepingLease}
	renewer := &leaseRecorder{}
	newLeasedStreamCleanupJob(t, store, renewer).drain()
	if store.ended.Load() {
		t.Fatal("the sweep of a renewed claim was cut short")
	}
	if n := renewer.count("stream-1"); n < 3 {
		t.Fatalf("the claim was renewed %d times over six leases, want at least 3", n)
	}
}

// Once the store reports the claim taken by another worker, the sweep under it
// stops: the other worker owns the obligation now.
func TestStreamCleanupStopsASweepWhoseClaimIsLost(t *testing.T) {
	store := &holdingThumbS3{hold: time.Minute}
	renewer := &leaseRecorder{lost: map[string]bool{"stream-1": true}}
	start := time.Now()
	newLeasedStreamCleanupJob(t, store, renewer).drain()
	if !store.ended.Load() || time.Since(start) > 20*testHousekeepingLease {
		t.Fatalf("a sweep under a lost claim ran on (ended %v after %s)", store.ended.Load(), time.Since(start))
	}
}

// holdingDeleter is a staging store whose multi-object delete takes hold.
type holdingDeleter struct {
	hold  time.Duration
	ended atomic.Bool
}

func (*holdingDeleter) AbortMultipartUpload(context.Context, string, string) error { return nil }
func (d *holdingDeleter) DeleteKeys(ctx context.Context, keys []string) map[string]error {
	failed := map[string]error{}
	if holdWork(ctx, d.hold) {
		d.ended.Store(true)
		for _, k := range keys {
			failed[k] = ctx.Err()
		}
	}
	return failed
}

func newLeasedStagingCleanupJob(t *testing.T, del *holdingDeleter, renewer *leaseRecorder) (*StagingCleanupJob, *captureArg) {
	t.Helper()
	j, mock := newStagingCleanupTestJob(t, nil, 100, "local-backend")
	j.s3 = del
	j.leaseTTL = testHousekeepingLease
	mock.MatchExpectationsInOrder(false)
	token := &captureArg{}
	mock.ExpectQuery(claimSQL).WithArgs(sqlmock.AnyArg(), token, int64(-1), int64(stagingCleanupClaimBuckets), 100).
		WillReturnRows(sqlmock.NewRows(claimCols).AddRow("k-1", 0, "local-backend", ""))
	j.newRenewer = func(keys []string) outbox.LeaseRenewer {
		if len(keys) != 1 || keys[0] != "k-1" {
			t.Errorf("renewer for keys %v, want the claimed k-1", keys)
		}
		return renewer
	}
	return j, token
}

// A multi-object delete that outlasts several leases keeps its batch leased.
func TestStagingCleanupRenewsItsBatchWhileADeleteOutlastsTheLease(t *testing.T) {
	del := &holdingDeleter{hold: 6 * testHousekeepingLease}
	renewer := &leaseRecorder{}
	j, token := newLeasedStagingCleanupJob(t, del, renewer)
	if _, _, err := j.processBatch(-1); err != nil {
		t.Fatal(err)
	}
	if del.ended.Load() {
		t.Fatal("the delete of a renewed batch was cut short")
	}
	tok, _ := token.value.(string)
	if n := renewer.count(tok); n < 3 {
		t.Fatalf("the batch was renewed %d times over six leases, want at least 3", n)
	}
}

// A delete whose batch another worker re-claimed stops.
func TestStagingCleanupStopsADeleteWhoseBatchIsLost(t *testing.T) {
	del := &holdingDeleter{hold: time.Minute}
	renewer := &leaseRecorder{}
	j, token := newLeasedStagingCleanupJob(t, del, renewer)
	j.newRenewer = func([]string) outbox.LeaseRenewer {
		return outbox.LeaseRenewerFunc(func(_ context.Context, id, _ string, _ time.Duration) (bool, error) {
			if tok, _ := token.value.(string); id != tok {
				t.Errorf("renewed %q, want the batch token %q", id, tok)
			}
			return false, nil
		})
	}
	start := time.Now()
	if _, _, err := j.processBatch(-1); err != nil {
		t.Fatal(err)
	}
	if !del.ended.Load() || time.Since(start) > 20*testHousekeepingLease {
		t.Fatalf("a delete under a lost batch ran on (ended %v after %s)", del.ended.Load(), time.Since(start))
	}
}

func newLeasedThumbnailRecoveryJob(renewer *leaseRecorder) *ThumbnailRecoveryJob {
	return &ThumbnailRecoveryJob{
		logger:      logging.NewLogger(),
		batch:       5,
		leaseTTL:    testHousekeepingLease,
		itemTimeout: time.Minute,
		backoffBase: time.Second,
		renewer:     renewer,
		stopCh:      make(chan struct{}),
	}
}

func claimOneRecoveryAttempt(context.Context, *sql.DB, time.Time, time.Duration, int) ([]control.ClaimedRecoveryAttempt, error) {
	return []control.ClaimedRecoveryAttempt{{AttemptID: "att-1", Token: "token-1"}}, nil
}

// A re-drive that outlasts several leases keeps its attempt, and one whose
// attempt another worker re-claimed stops.
func TestThumbnailRecoveryRenewsAReDriveAndStopsOneWhoseClaimIsLost(t *testing.T) {
	renewer := &leaseRecorder{}
	var ended bool
	newLeasedThumbnailRecoveryJob(renewer).drainLeasedRecoveryPhase(time.Now(), claimOneRecoveryAttempt,
		func(ctx context.Context, _ string) (bool, error) {
			ended = holdWork(ctx, 6*testHousekeepingLease)
			return true, nil
		}, "complete")
	if ended {
		t.Fatal("the re-drive of a renewed claim was cut short")
	}
	if n := renewer.count("att-1"); n < 3 {
		t.Fatalf("the attempt was renewed %d times over six leases, want at least 3", n)
	}

	lost := &leaseRecorder{lost: map[string]bool{"att-1": true}}
	start := time.Now()
	newLeasedThumbnailRecoveryJob(lost).drainLeasedRecoveryPhase(time.Now(), claimOneRecoveryAttempt,
		func(ctx context.Context, _ string) (bool, error) {
			ended = holdWork(ctx, time.Minute)
			return false, ctx.Err()
		}, "complete")
	if !ended || time.Since(start) > 20*testHousekeepingLease {
		t.Fatalf("a re-drive under a lost claim ran on (ended %v after %s)", ended, time.Since(start))
	}
}
