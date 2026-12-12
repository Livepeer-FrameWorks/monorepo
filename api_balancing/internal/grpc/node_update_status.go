package grpc

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/orchestrator"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// registeredEdgeNodes lists the edges that Quartermaster has in a cluster,
// also those this Foghorn has no connection for.
var registeredEdgeNodes = control.RegisteredProcessingNodes

// registeredClusterEdges lists those edges with the tenant that owns their
// cluster.
var registeredClusterEdges = control.RegisteredEdges

// ListNodeUpdateStatus reports the release update flow's recorded phase and
// the reported component versions of every node of one cluster this Foghorn
// tracks, and of every edge of the cluster that it no longer tracks but has a
// saved update for. A tenant caller sees only the nodes it owns: a tracked
// node by the owner it registered with, a gone edge by the owner Quartermaster
// records for its cluster. An edge that is gone and has no saved update is
// absent; callers that know the cluster's expected node set report such nodes
// themselves.
func (s *FoghornGRPCServer) ListNodeUpdateStatus(ctx context.Context, req *foghorncontrolpb.ListNodeUpdateStatusRequest) (*foghorncontrolpb.ListNodeUpdateStatusResponse, error) {
	clusterID := strings.TrimSpace(req.GetClusterId())
	if clusterID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id is required")
	}
	callerTenant := ""
	if ctxkeys.GetAuthType(ctx) != "service" {
		callerTenant = ctxkeys.GetTenantID(ctx)
		if callerTenant == "" {
			return nil, status.Error(codes.Unauthenticated, "node lifecycle authentication required")
		}
	}

	_, snapshot := state.DefaultManager().GetClusterSnapshot()
	nodes := make([]*state.NodeState, 0, len(snapshot))
	for _, node := range snapshot {
		if node == nil || node.ClusterID != clusterID {
			continue
		}
		if callerTenant != "" && node.TenantID != callerTenant {
			continue
		}
		nodes = append(nodes, node)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].NodeID < nodes[j].NodeID })

	// A node this Foghorn no longer tracks keeps its saved update. Quartermaster
	// names the cluster's edges and the tenant that owns the cluster.
	var gone []string
	registered, regErr := registeredClusterEdges(ctx, clusterID)
	if regErr != nil {
		s.logger.WithError(regErr).WithField("cluster_id", clusterID).Warn("Could not list the cluster's edges; nodes this Foghorn does not track are left out")
	}
	tracked := make(map[string]bool, len(snapshot))
	for _, node := range snapshot {
		if node != nil {
			tracked[node.NodeID] = true
		}
	}
	for _, edge := range registered {
		if tracked[edge.NodeID] || (callerTenant != "" && edge.OwnerTenantID != callerTenant) {
			continue
		}
		gone = append(gone, edge.NodeID)
	}
	sort.Strings(gone)

	resp := &foghorncontrolpb.ListNodeUpdateStatusResponse{Nodes: make([]*foghorncontrolpb.NodeUpdateStatus, 0, len(nodes))}
	if len(nodes) == 0 && len(gone) == 0 {
		return resp, nil
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	nodeIDs := make([]string, 0, len(nodes)+len(gone))
	for _, node := range nodes {
		nodeIDs = append(nodeIDs, node.NodeID)
	}
	nodeIDs = append(nodeIDs, gone...)
	q := foghorndb.New(s.db)
	updateRows, err := q.ListNodeUpdateStatuses(ctx, nodeIDs)
	if err != nil {
		s.logger.WithError(err).WithField("cluster_id", clusterID).Warn("Failed to load node update states")
		return nil, status.Error(codes.Internal, "failed to load node update states")
	}
	componentRows, err := q.ListComponentVersionsForNodes(ctx, nodeIDs)
	if err != nil {
		s.logger.WithError(err).WithField("cluster_id", clusterID).Warn("Failed to load node component versions")
		return nil, status.Error(codes.Internal, "failed to load node component versions")
	}
	resultRows, err := q.ListLatestNodeUpdateResults(ctx, nodeIDs)
	if err != nil {
		s.logger.WithError(err).WithField("cluster_id", clusterID).Warn("Failed to load node update results")
		return nil, status.Error(codes.Internal, "failed to load node update results")
	}
	mistRows, err := q.ListLatestNodeMistSends(ctx, nodeIDs)
	if err != nil {
		s.logger.WithError(err).WithField("cluster_id", clusterID).Warn("Failed to load node Mist sends")
		return nil, status.Error(codes.Internal, "failed to load node Mist sends")
	}
	updates := make(map[string]foghorndb.ListNodeUpdateStatusesRow, len(updateRows))
	for _, row := range updateRows {
		updates[row.NodeID] = row
	}
	attempts := make(map[string]*foghorncontrolpb.NodeUpdateAttemptStatus, len(nodeIDs))
	attemptOf := func(nodeID string) *foghorncontrolpb.NodeUpdateAttemptStatus {
		if attempts[nodeID] == nil {
			attempts[nodeID] = &foghorncontrolpb.NodeUpdateAttemptStatus{}
		}
		return attempts[nodeID]
	}
	for _, row := range updateRows {
		attempt := attemptOf(row.NodeID)
		attempt.AttemptId = row.AttemptID
		attempt.RowVersion = row.RowVersion
		switch {
		case !row.AttemptIncludesMist.Valid:
			attempt.IncludesMist = "unknown"
		case row.AttemptIncludesMist.Bool:
			attempt.IncludesMist = "included"
		default:
			attempt.IncludesMist = "not_included"
		}
	}
	for _, row := range resultRows {
		attempt := attemptOf(row.NodeID)
		attempt.LastResultAttemptId = row.AttemptID
		attempt.LastResultOutcome = row.Outcome
		attempt.LastResultReceivedAt = row.ReceivedAt.UTC().Format(time.RFC3339)
		attempt.LastResultComponents = savedResultComponents(row.Components)
	}
	for _, row := range mistRows {
		attempt := attemptOf(row.NodeID)
		attempt.LastMistPackage = row.Package
		attempt.LastMistVersion = row.MistVersion
		attempt.LastMistSentAt = row.LastSentAt.UTC().Format(time.RFC3339)
	}
	components := make(map[string][]*foghorncontrolpb.NodeComponentVersion, len(nodes))
	for _, row := range componentRows {
		components[row.NodeID] = append(components[row.NodeID], &foghorncontrolpb.NodeComponentVersion{Component: row.Component, Version: row.CurrentVersion})
	}

	for _, node := range nodes {
		entry := &foghorncontrolpb.NodeUpdateStatus{
			NodeId:            node.NodeID,
			ClusterId:         node.ClusterID,
			ComponentVersions: components[node.NodeID],
			Connected:         node.IsHealthy && !node.IsStale,
			OperationalMode:   string(node.OperationalMode),
			AutomaticUpdates:  orchestrator.NodeSupportsAutomaticReleaseUpdate(node),
			MistPackageProof:  nodeMistPackageProof(node.MistPackageProof),
			HostProfile:       nodeHostProfileResponse(node),
		}
		if entry.OperationalMode == "" {
			entry.OperationalMode = string(state.NodeModeNormal)
		}
		if row, ok := updates[node.NodeID]; ok {
			withSavedUpdate(entry, row)
		}
		entry.Attempt = attemptOf(node.NodeID)
		resp.Nodes = append(resp.Nodes, entry)
	}
	for _, nodeID := range gone {
		row, ok := updates[nodeID]
		if !ok {
			continue
		}
		entry := &foghorncontrolpb.NodeUpdateStatus{NodeId: nodeID, ClusterId: clusterID, ComponentVersions: components[nodeID]}
		withSavedUpdate(entry, row)
		entry.Attempt = attemptOf(nodeID)
		resp.Nodes = append(resp.Nodes, entry)
	}
	return resp, nil
}

// savedResultComponents renders a saved result's components as
// "component version ok|failed", joined by ", ".
func savedResultComponents(encoded string) string {
	var components []struct {
		Component string `json:"component"`
		Version   string `json:"version"`
		Success   bool   `json:"success"`
	}
	if json.Unmarshal([]byte(encoded), &components) != nil {
		return ""
	}
	parts := make([]string, 0, len(components))
	for _, component := range components {
		outcome := "failed"
		if component.Success {
			outcome = "ok"
		}
		parts = append(parts, component.Component+" "+component.Version+" "+outcome)
	}
	return strings.Join(parts, ", ")
}

func withSavedUpdate(entry *foghorncontrolpb.NodeUpdateStatus, row foghorndb.ListNodeUpdateStatusesRow) {
	entry.TargetRelease = row.TargetRelease
	entry.Phase = row.Phase
	entry.LastError = row.LastError
	if row.Deadline.Valid {
		entry.PhaseDeadline = row.Deadline.Time.UTC().Format(time.RFC3339)
	}
	if !row.UpdatedAt.IsZero() {
		entry.PhaseUpdatedAt = row.UpdatedAt.UTC().Format(time.RFC3339)
	}
}

// nodeMistPackageProof copies the node's newest check of its installed
// MistServer into rollout status; nil when the node reported none.
func nodeMistPackageProof(proof *ipcpb.MistPackageProof) *foghorncontrolpb.NodeMistPackageProof {
	if proof == nil {
		return nil
	}
	return &foghorncontrolpb.NodeMistPackageProof{
		State:         proof.GetState(),
		Version:       proof.GetVersion(),
		ListSha256:    proof.GetListSha256(),
		FilesChecked:  proof.GetFilesChecked(),
		FilesFailed:   proof.GetFilesFailed(),
		Failures:      slices.Clone(proof.GetFailures()),
		RequestId:     proof.GetRequestId(),
		CheckedAtUnix: proof.GetCheckedAtUnix(),
	}
}
