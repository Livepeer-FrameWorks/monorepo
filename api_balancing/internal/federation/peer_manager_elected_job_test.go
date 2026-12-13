package federation

import (
	"context"
	"testing"
	"time"
)

// Every Foghorn replica of a cell reads the PeerManager lease and the
// leader's progress record from the cell's Redis, so the cell's federation
// leader and its last advertisement round are visible from replicas that do
// not lead, even when the leader cannot be scraped.
func TestPeerManagerElectedJobIsVisibleFromAReplicaThatDoesNotLead(t *testing.T) {
	cache, mr := setupTestCache(t)
	ctx := context.Background()
	if !cache.TryAcquireLeaderLease(ctx, leaderRole, "foghorn-a") {
		t.Fatal("lease not acquired")
	}
	before := time.Now()
	if err := cache.RecordLeaderProgress(ctx, leaderRole, "foghorn-a"); err != nil {
		t.Fatal(err)
	}
	mr.FastForward(4 * time.Second)

	source := NewPeerManagerElectedJobs(cache)
	states, err := source.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("states = %+v, want the cell's PeerManager", states)
	}
	st := states[0]
	if st.Job != "peer_manager:cluster-a" || st.Holder != "foghorn-a" {
		t.Fatalf("state = %+v, want peer_manager:cluster-a held by foghorn-a", st)
	}
	if st.Progress.Before(before.Truncate(time.Millisecond)) || st.Progress.After(time.Now()) {
		t.Fatalf("progress = %s, want the time it was recorded", st.Progress)
	}
	// The lease was renewed 4 s before the read, measured by Redis' TTL.
	if age := time.Since(st.Heartbeat); age < 3*time.Second || age > 6*time.Second {
		t.Fatalf("heartbeat age = %s, want about 4s", age)
	}
}

// With no lease holder the cell has no federation leader: the record keeps
// the last leader that progressed, without a heartbeat, so a progress alert
// fires while an unobservable-leader alert does not.
func TestPeerManagerElectedJobWithoutALeaseKeepsTheLastProgress(t *testing.T) {
	cache, _ := setupTestCache(t)
	ctx := context.Background()
	if err := cache.RecordLeaderProgress(ctx, leaderRole, "foghorn-a"); err != nil {
		t.Fatal(err)
	}
	states, err := NewPeerManagerElectedJobs(cache).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || states[0].Holder != "foghorn-a" || !states[0].Heartbeat.IsZero() || states[0].Progress.IsZero() {
		t.Fatalf("states = %+v, want foghorn-a's progress without a heartbeat", states)
	}

	empty, _ := setupTestCache(t)
	if states, err := NewPeerManagerElectedJobs(empty).Snapshot(ctx); err != nil || len(states) != 0 {
		t.Fatalf("a cell that never elected a leader reported %+v, %v", states, err)
	}
}
