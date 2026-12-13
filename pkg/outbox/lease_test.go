package outbox

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// renewingStore is a token-fenced store that records lease renewals. lostAfter
// makes RenewLease report the lease lost from that renewal on; renewErr fails
// every renewal, as a database the worker can no longer reach would.
type renewingStore struct {
	mu        sync.Mutex
	claims    []Claim[string]
	renewals  map[string]int
	completed []string
	failed    []string
	lostAfter int
	renewErr  error
}

func (s *renewingStore) ClaimBatch(context.Context, int, time.Duration) ([]Claim[string], error) {
	return s.claims, nil
}

func (s *renewingStore) MarkCompleted(context.Context, string) error {
	return errors.New("token required")
}

func (s *renewingStore) RecordFailure(context.Context, string, int, []string, error, time.Duration) error {
	return errors.New("token required")
}

func (s *renewingStore) MarkCompletedToken(_ context.Context, id, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completed = append(s.completed, id)
	return nil
}

func (s *renewingStore) RecordFailureToken(_ context.Context, id string, _ int, _ []string, _ error, _ time.Duration, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = append(s.failed, id)
	return nil
}

func (s *renewingStore) RenewLease(_ context.Context, id, _ string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.renewErr != nil {
		return false, s.renewErr
	}
	if s.renewals == nil {
		s.renewals = map[string]int{}
	}
	s.renewals[id]++
	if s.lostAfter > 0 && s.renewals[id] >= s.lostAfter {
		return false, nil
	}
	return true, nil
}

func (s *renewingStore) snapshot() (renewals map[string]int, completed, failed []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	renewals = map[string]int{}
	for id, n := range s.renewals {
		renewals[id] = n
	}
	return renewals, append([]string(nil), s.completed...), append([]string(nil), s.failed...)
}

// slowDispatcher takes hold per payload unless its context ends first, and
// records which payloads it started and which it saw cancelled.
type slowDispatcher struct {
	hold      time.Duration
	mu        sync.Mutex
	started   []string
	cancelled []string
}

func (d *slowDispatcher) Dispatch(ctx context.Context, payload string) ([]string, error) {
	d.mu.Lock()
	d.started = append(d.started, payload)
	d.mu.Unlock()
	select {
	case <-time.After(d.hold):
		return nil, nil
	case <-ctx.Done():
		d.mu.Lock()
		d.cancelled = append(d.cancelled, payload)
		d.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (d *slowDispatcher) snapshot() (started, cancelled []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.started...), append([]string(nil), d.cancelled...)
}

func leaseWorker(store *renewingStore, disp Dispatcher[string], lease time.Duration) *Worker[string] {
	return &Worker[string]{
		Config:     Config{BaseBackoff: time.Second, MaxBackoff: time.Minute, BatchSize: len(store.claims), Lease: lease},
		Store:      store,
		Dispatcher: disp,
	}
}

func claimsOf(ids ...string) []Claim[string] {
	out := make([]Claim[string], 0, len(ids))
	for _, id := range ids {
		out = append(out, Claim[string]{ID: id, Payload: id, LeaseToken: "token-" + id})
	}
	return out
}

// A live worker whose batch takes longer than one lease keeps every row it has
// not settled: the lease is renewed while it works, so the lease can be short
// enough for a silent worker's rows to come back within about a minute.
func TestWorkerRenewsLeasesWhileABatchOutlastsOneLease(t *testing.T) {
	store := &renewingStore{claims: claimsOf("a", "b")}
	disp := &slowDispatcher{hold: 250 * time.Millisecond}
	leaseWorker(store, disp, 150*time.Millisecond).ProcessBatch(context.Background())

	renewals, completed, _ := store.snapshot()
	if len(completed) != 2 {
		t.Fatalf("completed %v, want both claims settled", completed)
	}
	if renewals["b"] < 2 {
		t.Fatalf("claim b was renewed %d times while it waited and was sent across more than two leases, want at least 2", renewals["b"])
	}
	if _, cancelled := disp.snapshot(); len(cancelled) != 0 {
		t.Fatalf("dispatches %v were cancelled while their leases were renewed", cancelled)
	}
}

// Once the store reports that the worker no longer holds a claim, another
// worker may hold it: the in-flight dispatch is cancelled and the worker
// starts no claim it no longer holds.
func TestWorkerStopsWorkOnALeaseItLost(t *testing.T) {
	store := &renewingStore{claims: claimsOf("a", "b"), lostAfter: 1}
	disp := &slowDispatcher{hold: 2 * time.Second}
	start := time.Now()
	leaseWorker(store, disp, 150*time.Millisecond).ProcessBatch(context.Background())

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("batch took %s; a lost lease must cancel the dispatch", elapsed)
	}
	started, cancelled := disp.snapshot()
	if len(started) != 1 || started[0] != "a" || len(cancelled) != 1 {
		t.Fatalf("started %v, cancelled %v; want only a started and then cancelled", started, cancelled)
	}
	if _, completed, _ := store.snapshot(); len(completed) != 0 {
		t.Fatalf("completed %v after the leases were lost", completed)
	}
}

// A worker that cannot renew, such as one cut off from its database, cannot
// know whether its lease still holds: once the last renewal that landed is a
// lease old, it cancels the dispatch in flight and starts no other claim, so
// it stops sending about when another replica may take the rows over.
func TestWorkerStopsWorkWhenItCannotRenewForALease(t *testing.T) {
	store := &renewingStore{claims: claimsOf("a", "b"), renewErr: errors.New("connection timed out")}
	disp := &slowDispatcher{hold: 2 * time.Second}
	start := time.Now()
	leaseWorker(store, disp, 200*time.Millisecond).ProcessBatch(context.Background())

	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("batch took %s; an unrenewable lease must cancel the dispatch", elapsed)
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("dispatch cancelled after %s, before the lease could have ended", elapsed)
	}
	started, cancelled := disp.snapshot()
	if len(started) != 1 || len(cancelled) != 1 {
		t.Fatalf("started %v, cancelled %v; want one claim started and cancelled", started, cancelled)
	}
}

// A job that claims rows outside an outbox Worker keeps them with the exported
// keeper: it renews every unsettled claim while the work outlasts several
// leases, stops renewing a settled one, and ends the work context of a claim
// the store reports lost.
func TestLeaseKeeperRenewsHeldClaimsAndEndsLostOnes(t *testing.T) {
	var mu sync.Mutex
	renewals := map[string]int{}
	renewer := LeaseRenewerFunc(func(_ context.Context, id, token string, _ time.Duration) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		renewals[id]++
		return token != "stolen", nil
	})
	lease := 60 * time.Millisecond
	keeper := KeepLeases(renewer, lease, []LeaseClaim{{ID: "a", Token: "t-a"}, {ID: "b", Token: "stolen"}, {ID: "c", Token: "t-c"}}, time.Now())
	defer keeper.Stop()

	ctxA, cancelA, held := keeper.Context(context.Background(), "a")
	if !held {
		t.Fatal("a fresh claim is not held")
	}
	defer cancelA()
	ctxB, cancelB, held := keeper.Context(context.Background(), "b")
	if !held {
		t.Fatal("a fresh claim is not held")
	}
	defer cancelB()
	keeper.Settled("c")

	select {
	case <-ctxB.Done():
		if !errors.Is(context.Cause(ctxB), errLeaseNotHeld) {
			t.Fatalf("lost claim ended with %v, want errLeaseNotHeld", context.Cause(ctxB))
		}
	case <-time.After(5 * lease):
		t.Fatal("the work context of a lost claim was not ended")
	}
	time.Sleep(4 * lease)
	if ctxA.Err() != nil {
		t.Fatalf("a renewed claim's work ended after several leases: %v", context.Cause(ctxA))
	}
	if _, _, held := keeper.Context(context.Background(), "b"); held {
		t.Fatal("a lost claim may be started again")
	}
	mu.Lock()
	defer mu.Unlock()
	if renewals["a"] < 3 {
		t.Fatalf("a was renewed %d times over five leases, want at least 3", renewals["a"])
	}
	if renewals["c"] != 0 {
		t.Fatalf("settled claim c was renewed %d times", renewals["c"])
	}
}

// A nil keeper, as KeepLeases returns without a renewer, leaves every claim
// to its caller.
func TestNilLeaseKeeperHoldsEveryClaim(t *testing.T) {
	keeper := KeepLeases(nil, time.Minute, []LeaseClaim{{ID: "a", Token: "t"}}, time.Now())
	ctx, cancel, held := keeper.Context(context.Background(), "a")
	defer cancel()
	if !held || ctx.Err() != nil {
		t.Fatal("a nil keeper refused a claim")
	}
	keeper.Settled("a")
	keeper.Stop()
}
