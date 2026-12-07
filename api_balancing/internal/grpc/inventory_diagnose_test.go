package grpc

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDiagnoseInventoryAdmitsOnlyServiceAndPlatformOperators(t *testing.T) {
	s := &FoghornGRPCServer{instanceID: "replica-a", inventoryNodes: func() []state.NodeInventoryDiagnosis { return nil }}
	for name, ctx := range map[string]context.Context{
		"tenant jwt":  context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "u"), ctxkeys.KeyTenantID, "t"),
		"api token":   context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "api_token"), ctxkeys.KeyTenantID, "t"),
		"no identity": t.Context(),
	} {
		if _, err := s.DiagnoseInventory(ctx, &foghornpb.DiagnoseInventoryRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s: err = %v, want PermissionDenied", name, err)
		}
	}
	for name, ctx := range map[string]context.Context{
		"service":  context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service"),
		"operator": context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "op"), ctxkeys.KeyPlatformOperator, true),
	} {
		if _, err := s.DiagnoseInventory(ctx, &foghornpb.DiagnoseInventoryRequest{}); err != nil {
			t.Fatalf("%s: err = %v, want admitted", name, err)
		}
	}
}

// The answering replica reports its own nodes and pools live and its peers from their published reports; its own
// published report is not counted twice.
func TestDiagnoseInventoryReportsSelfLiveAndPeersFromTheirReports(t *testing.T) {
	mr := miniredis.RunT(t)
	store := state.NewRedisStateStore(goredis.NewClient(&goredis.Options{Addr: mr.Addr()}), "cell-1")
	now := time.Now().UTC()
	for _, report := range []state.ReplicaInventoryDiagnosis{
		{ReplicaID: "replica-a", ObservedAt: now.Add(-time.Minute), Nodes: []state.NodeInventoryDiagnosis{{NodeID: "old-self-node"}}},
		{ReplicaID: "replica-b", ObservedAt: now.Add(-5 * time.Second),
			Pools: []state.DatabasePoolStats{{Name: "inventory", MaxOpen: 3, InUse: 3, WaitCount: 12, WaitDurationMs: 4500}},
			Nodes: []state.NodeInventoryDiagnosis{{NodeID: "edge-b", PresenceRefreshedAt: now.Add(-40 * time.Second), LastWriteResult: "failed",
				LastWriteKind: "diff", Failures: map[string]int64{"commit_restart": 2, "timeout": 1}, CommitRestartReplays: 3, CopiesHeld: 900}}},
	} {
		if err := store.PutInventoryDiagnostics(t.Context(), report); err != nil {
			t.Fatal(err)
		}
	}
	s := &FoghornGRPCServer{instanceID: "replica-a", redisStore: store,
		inventoryPools: func() []state.DatabasePoolStats {
			return []state.DatabasePoolStats{{Name: "foreground", MaxOpen: 15, InUse: 2}}
		},
		inventoryNodes: func() []state.NodeInventoryDiagnosis {
			return []state.NodeInventoryDiagnosis{{NodeID: "edge-a", PresenceRefreshedAt: now.Add(-10 * time.Second), LastWriteResult: "ok", CopiesHeld: 12}}
		}}
	resp, err := s.DiagnoseInventory(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service"), &foghornpb.DiagnoseInventoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetAnsweringReplicaId() != "replica-a" || len(resp.GetReplicas()) != 2 {
		t.Fatalf("replicas = %+v, want replica-a live and replica-b", resp.GetReplicas())
	}
	self, peer := resp.GetReplicas()[0], resp.GetReplicas()[1]
	if !self.GetAnswering() || self.GetReplicaId() != "replica-a" || self.GetReportAgeMs() != 0 || len(self.GetPools()) != 1 || self.GetPools()[0].GetMaxOpen() != 15 {
		t.Fatalf("answering replica = %+v, want live pools", self)
	}
	if peer.GetReplicaId() != "replica-b" || peer.GetReportAgeMs() < 4000 || peer.GetPools()[0].GetWaitCount() != 12 || peer.GetPools()[0].GetWaitDurationMs() != 4500 {
		t.Fatalf("peer replica = %+v, want replica-b's published pools and report age", peer)
	}
	nodes := map[string]*foghornpb.InventoryNodeDiagnosis{}
	for _, n := range resp.GetNodes() {
		nodes[n.GetNodeId()] = n
	}
	if len(nodes) != 2 || nodes["old-self-node"] != nil {
		t.Fatalf("nodes = %v, want edge-a and edge-b only", nodes)
	}
	a, b := nodes["edge-a"], nodes["edge-b"]
	if a.GetReplicaId() != "replica-a" || a.GetCopiesHeld() != 12 || a.GetPresenceAgeMs() < 9000 || a.GetPresenceAgeMs() > 60000 {
		t.Fatalf("edge-a = %+v", a)
	}
	failures := map[string]int64{}
	for _, f := range b.GetFailures() {
		failures[f.GetKind()] = f.GetCount()
	}
	if b.GetReplicaId() != "replica-b" || b.GetLastWriteResult() != "failed" || failures["commit_restart"] != 2 || failures["timeout"] != 1 ||
		b.GetCommitRestartReplays() != 3 || b.GetCopiesHeld() != 900 || b.GetPresenceAgeMs() < 39000 {
		t.Fatalf("edge-b = %+v", b)
	}
}

func TestDiagnoseInventoryWithoutRedisReportsOnlyItself(t *testing.T) {
	s := &FoghornGRPCServer{instanceID: "solo", inventoryNodes: func() []state.NodeInventoryDiagnosis {
		return []state.NodeInventoryDiagnosis{{NodeID: "edge-1"}}
	}}
	resp, err := s.DiagnoseInventory(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service"), &foghornpb.DiagnoseInventoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetReplicas()) != 1 || len(resp.GetNodes()) != 1 || resp.GetNodes()[0].GetPresenceAgeMs() != -1 {
		t.Fatalf("resp = %+v, want one replica and one never-refreshed node", resp)
	}
}
