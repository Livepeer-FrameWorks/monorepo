package control

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// One connection's messages occupy a bounded number of handlers. Past that its
// own receive loop waits; another connection's work is unaffected.
func TestOneConnectionsHandlersAreBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	var running atomic.Int64
	flooding := newControlWork(ctx, func() string { return "flooding-node" })
	filled := make(chan struct{})
	go func() {
		for i := 0; i < maxControlHandlers+100; i++ {
			flooding.run(func() { running.Add(1); <-release })
			if i == maxControlHandlers-1 {
				close(filled)
			}
		}
	}()
	<-filled
	time.Sleep(50 * time.Millisecond)
	if got := running.Load(); got != maxControlHandlers {
		t.Fatalf("%d handlers run for one connection, want %d", got, maxControlHandlers)
	}
	served := make(chan struct{})
	newControlWork(context.Background(), func() string { return "other-node" }).run(func() { close(served) })
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("another connection's message was not handled")
	}
	close(release)
}

// A message that makes its handler panic ends that handler, not the process
// every other node of the cell is connected to.
func TestPanickingHandlerDoesNotEndTheProcess(t *testing.T) {
	work := newControlWork(context.Background(), func() string { return "node" })
	work.run(func() { panic("malformed report") })
	stream := newAckRecordingStream(nil)
	id := "panicking-delivery"
	dispatchDurableDelivery(work, stream, "node", id, func() error { panic("malformed delivery") })
	deadline := time.Now().Add(5 * time.Second)
	for {
		durableDeliveries.mu.Lock()
		_, inflight := durableDeliveries.inflight[durableDeliveryKey("node", id)]
		durableDeliveries.mu.Unlock()
		if !inflight && len(work.slots) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the panicking handlers did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

// Replay answers are kept per node up to a bound, so one node inventing
// trigger ids cannot grow the cell's memory or push out another node's.
func TestReplayAnswersAreBoundedPerNode(t *testing.T) {
	const flooding, other = "replay-flooding-node", "replay-other-node"
	kept, owner := acquireBlockingTriggerReplay(other, "answer")
	if !owner {
		t.Fatal("fixture answer was already held")
	}
	completeBlockingTriggerReplay(kept, &ipcpb.MistTriggerResponse{}, true)
	for i := range maxReplayEntriesPerNode + 500 {
		entry, isOwner := acquireBlockingTriggerReplay(flooding, strings.Repeat("x", 1000)+strconv.Itoa(i))
		if !isOwner {
			t.Fatalf("trigger %d was answered from another trigger's entry", i)
		}
		completeBlockingTriggerReplay(entry, &ipcpb.MistTriggerResponse{}, true)
	}
	blockingTriggerReplay.Lock()
	held := 0
	for key, entry := range blockingTriggerReplay.entries {
		if entry.nodeID == flooding {
			held++
		}
		if len(key) > 64 {
			t.Fatalf("a node-chosen key of %d bytes is held", len(key))
		}
	}
	blockingTriggerReplay.Unlock()
	if held > maxReplayEntriesPerNode {
		t.Fatalf("%d answers held for one node, want at most %d", held, maxReplayEntriesPerNode)
	}
	if _, isOwner := acquireBlockingTriggerReplay(other, "answer"); isOwner {
		t.Fatal("another node's answer was lost")
	}
}

// The Helmsman edge API lists every stream and client on a node. Only the
// tenant operating the node may read it, and a node learns nothing about a
// token of any other tenant.
func TestEdgeTokenIsValidOnlyForTheNodesOperator(t *testing.T) {
	const operator, stranger = "operator-tenant", "stranger-tenant"
	prevOwner := getNodeOwnerFn
	t.Cleanup(func() { getNodeOwnerFn = prevOwner })
	for _, tc := range []struct {
		name, tokenTenant string
		ownerErr          error
		valid             bool
	}{
		{name: "operator", tokenTenant: operator, valid: true},
		{name: "other tenant", tokenTenant: stranger},
		{name: "owner unreadable", tokenTenant: operator, ownerErr: errors.New("unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getNodeOwnerFn = func(context.Context, string) (*quartermasterpb.NodeOwnerResponse, error) {
				if tc.ownerErr != nil {
					return nil, tc.ownerErr
				}
				owner := operator
				return &quartermasterpb.NodeOwnerResponse{OwnerTenantId: &owner}, nil
			}
			got := edgeTokenAnswer(context.Background(), &commodorepb.ValidateAPITokenResponse{
				Valid: true, TenantId: tc.tokenTenant, UserId: "user", Role: "owner",
			}, "node", logging.NewLogger())
			if got.GetValid() != tc.valid {
				t.Fatalf("valid = %v, want %v", got.GetValid(), tc.valid)
			}
			if !tc.valid && (got.GetTenantId() != "" || got.GetUserId() != "" || got.GetRole() != "") {
				t.Fatalf("a refused token's identity was returned to the node: %v", got)
			}
		})
	}
}

// A node pinned for an artifact receives its viewers directly, so a holder in
// a cluster that may not serve the tenant is never the pinned one.
func TestPinnedArtifactHostBelongsToAnEntitledCluster(t *testing.T) {
	const hash = "abcdefabcdefabcdefabcdefabcdefab"
	_, _, _ = setupArtifactTestDeps(t)
	addArtifactHolder(t, "attacker-edge", "attacker-cluster", hash)
	previous := tenantStorageRoutingFn
	t.Cleanup(func() { tenantStorageRoutingFn = previous })
	tenantStorageRoutingFn = func(context.Context, string) (tenantStorageRouting, bool, error) {
		return tenantStorageRouting{officialCluster: "victim-cluster"}, true, nil
	}
	const tenant = "pinned-host-tenant"
	if host, node := EntitledArtifactHost(hash, tenant); host != "" || node != "" {
		t.Fatalf("pinned %q (%s) of a cluster that may not serve the tenant", host, node)
	}
	addArtifactHolder(t, "victim-edge", "victim-cluster", hash)
	state.DefaultManager().TouchNode("victim-edge", true)
	if _, node := EntitledArtifactHost(hash, tenant); node != "victim-edge" {
		t.Fatalf("pinned %q, want the holder in the tenant's own cluster", node)
	}
}
