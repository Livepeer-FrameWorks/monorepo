package grpc

import (
	"context"
	"sort"
	"strings"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetClusterUpdateCompletion answers whether every edge the caller names runs
// the named release with no update open, from this cell's saved update rows
// and saved component versions alone: also for an edge this Foghorn no longer
// tracks. It is computed on each call; nothing records a finished release.
func (s *FoghornGRPCServer) GetClusterUpdateCompletion(ctx context.Context, req *foghorncontrolpb.GetClusterUpdateCompletionRequest) (*foghorncontrolpb.GetClusterUpdateCompletionResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "only a platform operator may read a cluster's update completion")
	}
	if strings.TrimSpace(req.GetClusterId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id is required")
	}
	nodeIDs := make([]string, 0, len(req.GetNodeIds()))
	for _, nodeID := range req.GetNodeIds() {
		if nodeID = strings.TrimSpace(nodeID); nodeID != "" {
			nodeIDs = append(nodeIDs, nodeID)
		}
	}
	sort.Strings(nodeIDs)
	resp := &foghorncontrolpb.GetClusterUpdateCompletionResponse{}
	if len(nodeIDs) == 0 {
		return resp, nil
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	q := foghorndb.New(s.db)
	updateRows, err := q.ListNodeUpdateStatuses(ctx, nodeIDs)
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to load node update states")
	}
	componentRows, err := q.ListComponentVersionsForNodes(ctx, nodeIDs)
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to load node component versions")
	}
	updates := make(map[string]foghorndb.ListNodeUpdateStatusesRow, len(updateRows))
	for _, row := range updateRows {
		updates[row.NodeID] = row
	}
	saved := make(map[string]map[string]string, len(nodeIDs))
	for _, row := range componentRows {
		if saved[row.NodeID] == nil {
			saved[row.NodeID] = map[string]string{}
		}
		saved[row.NodeID][row.Component] = row.CurrentVersion
	}
	target := strings.TrimSpace(req.GetTargetRelease())
	resp.Done = true
	for _, nodeID := range nodeIDs {
		entry := &foghorncontrolpb.NodeUpdateCompletion{NodeId: nodeID}
		update, hasUpdate := updates[nodeID]
		if hasUpdate {
			entry.Phase, entry.TargetRelease = update.Phase, update.TargetRelease
		}
		var behind []string
		for _, component := range req.GetComponents() {
			name, want := strings.TrimSpace(component.GetComponent()), strings.TrimSpace(component.GetVersion())
			if got, ok := saved[nodeID][name]; !ok || got != want {
				behind = append(behind, name+" "+got+"->"+want)
			}
		}
		switch {
		case hasUpdate && update.Phase != "" && update.Phase != "idle" && update.Phase != "failed":
			entry.State = "open"
		case hasUpdate && update.Phase == "failed" && update.TargetRelease == target:
			entry.State = "failed"
		case !hasUpdate && len(saved[nodeID]) == 0:
			entry.State = "unknown"
		case len(behind) > 0:
			entry.State, entry.Detail = "behind", strings.Join(behind, ", ")
		default:
			entry.State = "done"
		}
		if entry.State != "done" {
			resp.Done = false
		}
		resp.Nodes = append(resp.Nodes, entry)
	}
	return resp, nil
}
