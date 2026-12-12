package grpc

import (
	"context"
	"sort"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// inventoryPeerReadTimeout bounds the Redis read of the peer replicas' published reports.
const inventoryPeerReadTimeout = 5 * time.Second

// SetInventoryDiagnostics names this replica and the source of its database pool statistics for
// DiagnoseInventory.
func (s *FoghornGRPCServer) SetInventoryDiagnostics(instanceID string, pools func() []state.DatabasePoolStats) {
	s.instanceID = instanceID
	s.inventoryPools = pools
}

// DiagnoseInventory reports durable node inventory for a service or platform-operator caller: this replica's
// nodes and pools as they are now, and every peer replica's from the report it last published to Redis. A
// node is reported by the replica that writes its inventory. Reads only; spans tenants, so tenant credentials
// are refused.
func (s *FoghornGRPCServer) DiagnoseInventory(ctx context.Context, _ *foghornpb.DiagnoseInventoryRequest) (*foghornpb.DiagnoseInventoryResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	self := state.ReplicaInventoryDiagnosis{ReplicaID: s.instanceID, ObservedAt: now}
	if s.inventoryPools != nil {
		self.Pools = s.inventoryPools()
	}
	if s.inventoryNodes != nil {
		self.Nodes = s.inventoryNodes()
	} else {
		self.Nodes = state.DefaultManager().InventoryDiagnostics()
	}
	resp := &foghornpb.DiagnoseInventoryResponse{AnsweringReplicaId: s.instanceID, ObservedAtUnixMs: now.UnixMilli()}
	appendReplicaInventory(resp, self, now, true)
	if s.redisStore != nil {
		readCtx, cancel := context.WithTimeout(ctx, inventoryPeerReadTimeout)
		peers, err := s.redisStore.ListInventoryDiagnostics(readCtx)
		cancel()
		if err != nil {
			resp.PeersError = err.Error()
		}
		for _, peer := range peers {
			if peer.ReplicaID == s.instanceID {
				continue
			}
			appendReplicaInventory(resp, peer, now, false)
		}
	}
	if s.db != nil {
		ids := make([]string, 0, len(resp.Nodes))
		for _, node := range resp.Nodes {
			ids = append(ids, node.NodeId)
		}
		versions, err := reportedNodeVersions(ctx, foghorndb.New(s.db), ids)
		if err != nil {
			s.logger.WithError(err).Warn("Failed to read component versions for inventory diagnosis")
		}
		for _, node := range resp.Nodes {
			node.ComponentVersions = versions[node.NodeId]
		}
	}
	return resp, nil
}

func appendReplicaInventory(resp *foghornpb.DiagnoseInventoryResponse, report state.ReplicaInventoryDiagnosis, now time.Time, answering bool) {
	replica := &foghornpb.InventoryReplicaDiagnosis{ReplicaId: report.ReplicaID, Answering: answering}
	if !report.ObservedAt.IsZero() {
		replica.ObservedAtUnixMs = report.ObservedAt.UnixMilli()
		if !answering {
			replica.ReportAgeMs = now.Sub(report.ObservedAt).Milliseconds()
		}
	}
	for _, p := range report.Pools {
		replica.Pools = append(replica.Pools, &foghornpb.InventoryPoolStats{
			Name: p.Name, MaxOpen: int32(p.MaxOpen), Open: int32(p.Open), InUse: int32(p.InUse), Idle: int32(p.Idle),
			WaitCount: p.WaitCount, WaitDurationMs: p.WaitDurationMs,
			MaxIdleClosed: p.MaxIdleClosed, MaxIdleTimeClosed: p.MaxIdleTimeClosed, MaxLifetimeClosed: p.MaxLifetimeClosed,
		})
	}
	resp.Replicas = append(resp.Replicas, replica)
	for _, n := range report.Nodes {
		node := &foghornpb.InventoryNodeDiagnosis{
			NodeId: n.NodeID, ReplicaId: report.ReplicaID, PresenceAgeMs: -1,
			LastWriteKind: n.LastWriteKind, LastWriteResult: n.LastWriteResult, LastWriteError: n.LastWriteError,
			CommitRestartReplays: n.CommitRestartReplays, CopiesHeld: int32(n.CopiesHeld),
		}
		if !n.PresenceRefreshedAt.IsZero() {
			node.PresenceRefreshedAtUnixMs = n.PresenceRefreshedAt.UnixMilli()
			node.PresenceAgeMs = now.Sub(n.PresenceRefreshedAt).Milliseconds()
		}
		if !n.LastWriteAt.IsZero() {
			node.LastWriteAtUnixMs = n.LastWriteAt.UnixMilli()
		}
		kinds := make([]string, 0, len(n.Failures))
		for kind := range n.Failures {
			kinds = append(kinds, kind)
		}
		sort.Strings(kinds)
		for _, kind := range kinds {
			node.Failures = append(node.Failures, &foghornpb.InventoryFailureCount{Kind: kind, Count: n.Failures[kind]})
		}
		resp.Nodes = append(resp.Nodes, node)
	}
}
