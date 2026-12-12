package federation

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fixedLatencyReplica answers after latency unless the attempt's deadline
// ends first, the way a healthy remote cell across an ocean does.
func fixedLatencyReplica(latency time.Duration, calls *atomic.Int32) func(context.Context, string) (string, error) {
	return func(ctx context.Context, addr string) (string, error) {
		calls.Add(1)
		select {
		case <-time.After(latency):
			return addr, nil
		case <-ctx.Done():
			return "", status.FromContextError(ctx.Err()).Err()
		}
	}
}

// Every replica of a healthy remote cell answers in 1.1 s. A 2 s operation
// budget covers that answer; dividing the budget across three replicas would
// give each 666 ms and fail the operation although the cell is fine.
func TestCallCellReplicasGivesFirstReplicaMostOfTheBudget(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, answered, err := callCellReplicas(ctx, []string{"a", "b", "c"}, fixedLatencyReplica(1100*time.Millisecond, &calls))
	if err != nil || got != "a" || answered != "a" {
		t.Fatalf("1.1 s replicas under a 2 s budget: %q from %q, %v (calls=%d)", got, answered, err, calls.Load())
	}
	if calls.Load() != 1 {
		t.Fatalf("a replica answering inside its budget was hedged: %d calls", calls.Load())
	}
}

// The budget left after an origin pull's own 2 s cap is the whole budget a
// nested cross-cell call gets; it must not be divided again.
func TestCallCellReplicasNestedCallKeepsInheritedBudget(t *testing.T) {
	var calls atomic.Int32
	outer, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := callCellReplicas(outer, []string{"x", "y", "z"}, func(attemptCtx context.Context, _ string) (string, error) {
		inner, innerCancel := context.WithTimeout(attemptCtx, 2*time.Second)
		defer innerCancel()
		result, _, innerErr := callCellReplicas(inner, []string{"a", "b", "c"}, fixedLatencyReplica(1100*time.Millisecond, &calls))
		return result, innerErr
	})
	if err != nil {
		t.Fatalf("nested 1.1 s call under 2 s budgets failed: %v (calls=%d)", err, calls.Load())
	}
}

// A replica that accepted the call and then stalls is backed up by a hedged
// attempt on the next replica while the reserve still covers it.
func TestCallCellReplicasHedgesAStalledReplica(t *testing.T) {
	var mu sync.Mutex
	var started []string
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	begin := time.Now()
	got, answered, err := callCellReplicas(ctx, []string{"stalled", "fast"}, func(attemptCtx context.Context, addr string) (string, error) {
		mu.Lock()
		started = append(started, addr)
		mu.Unlock()
		if addr == "stalled" {
			<-attemptCtx.Done()
			return "", status.FromContextError(attemptCtx.Err()).Err()
		}
		return addr, nil
	})
	if err != nil || got != "fast" || answered != "fast" {
		t.Fatalf("stalled first replica: %q from %q, %v", got, answered, err)
	}
	if elapsed := time.Since(begin); elapsed >= 2*time.Second {
		t.Fatalf("hedge started too late: answered after %s", elapsed)
	}
}

// With less budget left than a cross-cell round trip needs, no remote call
// is made: it could only spend the caller's last milliseconds and fail.
func TestCallCellReplicasSkipsRemoteCallBelowBudgetFloor(t *testing.T) {
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 125*time.Millisecond)
	defer cancel()
	_, _, err := callCellReplicas(ctx, []string{"a", "b"}, fixedLatencyReplica(time.Millisecond, &calls))
	if status.Code(err) != codes.DeadlineExceeded || calls.Load() != 0 {
		t.Fatalf("below-floor call: err=%v calls=%d, want DeadlineExceeded without a call", err, calls.Load())
	}
}

// Every replica of every peer control cell is pre-dialed under the cell key
// the placement and origin-pull calls use; this cell's own replicas are not.
func TestPeerManagerWarmsEveryPeerCellReplica(t *testing.T) {
	peerCache, _ := setupTestCache(t)
	pm := newTestPeerManager(t, "eu-registry-cluster", peerCache, false)
	pm.controlCellID = "eu-cell"
	pm.applyQuartermasterPeers(&quartermasterpb.ListPeersResponse{Peers: []*quartermasterpb.PeerCluster{
		{ClusterId: "us-virtual", ControlCellId: "us-cell", FoghornAddr: "us-1:18019", FoghornAddrs: []string{"us-1:18019", "us-2:18019"}},
		{ClusterId: "eu-other", ControlCellId: "eu-cell", FoghornAddr: "eu-2:18019"},
	}})
	pool := &fakeFederationPool{}
	pm.warmPeerCells(pool)
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if got := pool.warmed["us-cell"]; len(got) != 2 || got[0] != "us-1:18019" || got[1] != "us-2:18019" {
		t.Fatalf("us-cell warmed %v, want both replicas", got)
	}
	if _, own := pool.warmed["eu-cell"]; own || len(pool.warmed) != 1 {
		t.Fatalf("warmed cells = %v, want only the peer cell", pool.warmed)
	}
}
