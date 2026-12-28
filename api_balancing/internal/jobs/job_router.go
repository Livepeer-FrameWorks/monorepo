package jobs

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// clusterAccessibleForTenant gates media placement on Quartermaster cluster↔tenant entitlement (the candidate
// node's virtual cluster must be entitled to the job's tenant). Seam: tests inject an entitlement map without
// a live Quartermaster; production is the fail-closed control-package resolver.
var clusterAccessibleForTenant = control.ClusterAccessibleForTenantContext

var registeredProcessingNodes = control.RegisteredProcessingNodes

// jobProcessingClass resolves the processing class a job needs, matched against
// a node's advertised per-class capacity during routing. processing_jobs has no
// per-job class column, so every queued job is video_transcode (VOD/clip/DVR).
func jobProcessingClass(_ *processingJob) string {
	return mist.ProcessingClassVideoTranscode
}

// expiringClipParams returns the source params of a clip whose media leaves its
// source while the clip waits (mist.ClipSourceExpires), and nil for any other
// job. Such a clip is placed without a free slot.
func expiringClipParams(job *processingJob) map[string]string {
	if !job.SourceParams.Valid {
		return nil
	}
	var params map[string]string
	if json.Unmarshal([]byte(job.SourceParams.String), &params) != nil || !mist.ClipSourceExpires(params) {
		return nil
	}
	return params
}

// processingSourceParamsIdentity is the part of the job's source params that
// names its source: the node an earlier attempt ran on does not.
func processingSourceParamsIdentity(job *processingJob) string {
	params := expiringClipParams(job)
	if params == nil {
		return job.SourceParams.String
	}
	delete(params, mist.ClipCutNodeParam)
	raw, err := json.Marshal(params)
	if err != nil {
		return job.SourceParams.String
	}
	return string(raw)
}

// nodeEligibleForJobTenant is the tenant-boundary gate on processing placement: the candidate node's virtual
// cluster must be entitled to run the job's tenant's media, per Quartermaster cluster↔tenant entitlement. This
// binds authority to the authenticated node→cluster + cluster→tenant chain, NOT to a NodeState.TenantID string
// (an empty TenantID is not universal authority). Fail-closed: an unentitled or unproven cluster is skipped.
// A job with no tenant is only placeable on a platform-shared cluster (handled inside the predicate).
func nodeEligibleForJobTenant(ctx context.Context, node *state.NodeState, jobTenantID string) bool {
	if node == nil {
		return false
	}
	return clusterAccessibleForTenant(ctx, node.ClusterID, jobTenantID)
}

// nodeAcceptsProcessing applies the operational mode to new processing work:
// maintenance isolates a node from all work, and draining refuses new work
// except on the preferred source node, whose source bytes are already local.
func nodeAcceptsProcessing(node *state.NodeState, preferredSource bool) bool {
	switch node.OperationalMode {
	case "", state.NodeModeNormal:
		return true
	case state.NodeModeDraining:
		return preferredSource
	default:
		return false
	}
}

// routeProcessingJob selects the best node for a processing job by matching the
// job's processing class against each node's advertised class capacity, then
// picking the lowest in-flight load within that class. Returns (nodeID,
// reason). Empty nodeID means no suitable node found.
func routeProcessingJobWithInventory(ctx context.Context, job *processingJob, tick *processingTickInventory) (string, string, string) {
	sm := state.DefaultManager()
	class := jobProcessingClass(job)
	if job == nil || strings.TrimSpace(job.OriginCluster) == "" {
		return "", "artifact origin cluster unknown", mist.ProcessingWaitClusterUnavailable
	}
	origin := strings.TrimSpace(job.OriginCluster)
	if !clusterAccessibleForTenant(ctx, origin, job.TenantID) {
		return "", "origin cluster entitlement unavailable", mist.ProcessingWaitClusterUnavailable
	}
	inventory := tick.cluster(ctx, origin)
	// Missing reports and a warming inventory cannot establish permanent incapacity.
	if job.RequiredMemoryBytes > 0 && inventory.err == nil {
		known, possible := len(inventory.ids) > 0, false
		for _, id := range inventory.ids {
			budget, ok := inventory.budget(id, sm)
			if !ok {
				known = false
				continue
			}
			if budget >= uint64(job.RequiredMemoryBytes) {
				possible = true
			}
		}
		if tick.warm && known && !possible {
			return "", mist.ProcessingMemoryNoNodeReason, ""
		}
	}
	registered := make(map[string]bool, len(inventory.ids))
	for _, id := range inventory.ids {
		registered[id] = true
	}
	fits := func(n *state.NodeState) bool {
		if job.RequiredMemoryBytes <= 0 {
			return true
		}
		budget, ok := inventory.budget(n.NodeID, sm)
		return ok && budget >= uint64(job.RequiredMemoryBytes)
	}
	candidate := func(n *state.NodeState, preferred bool) bool {
		if n == nil || n.ClusterID != origin || !n.CapProcessing || !nodeEligibleForJobTenant(ctx, n, job.TenantID) {
			return false
		}
		if inventory.err == nil && !registered[n.NodeID] {
			return false
		}
		if !tick.protocolCompatible(ctx, n.NodeID) {
			return false
		}
		if job.JobType == mist.ProcessingJobTypeIndex && (!tick.runsIndexJobs(ctx, n.NodeID) || !writesIndexVersion(n, job)) {
			return false
		}
		return n.IsHealthy && nodeAcceptsProcessing(n, preferred) && fits(n) && clipSourceUsable(ctx, job, n.NodeID)
	}
	clipParams := expiringClipParams(job)
	hasRoom := func(n *state.NodeState) bool {
		if clipParams != nil {
			_, advertised := n.ClassLoad(class)
			return advertised
		}
		return n.CanRunClass(class)
	}
	alive := sm.AliveNodeIDs(60 * time.Second)
	aliveSet := make(map[string]bool, len(alive))
	for _, id := range alive {
		aliveSet[id] = true
	}
	if job.PreferredNode.Valid && job.PreferredNode.String != "" {
		n := sm.GetNodeState(job.PreferredNode.String)
		if candidate(n, true) && aliveSet[n.NodeID] && hasRoom(n) {
			return n.NodeID, "preferred_source_node", ""
		}
		return "", "preferred source node unavailable", mist.ProcessingWaitFittingNodeUnavailable
	}
	// The node of an earlier attempt can still hold the clip's cut when the
	// source no longer holds the range. It is preferred while it runs jobs and
	// waited for while it reconnects.
	if cutNode := clipParams[mist.ClipCutNodeParam]; cutNode != "" {
		n := sm.GetNodeState(cutNode)
		if candidate(n, true) && aliveSet[cutNode] && hasRoom(n) {
			return cutNode, "clip_cut_node", ""
		}
		if n != nil && !aliveSet[cutNode] && processingSourceNodePresent(n, time.Now()) {
			return "", "node holding the clip's cut is reconnecting", mist.ProcessingWaitFittingNodeUnavailable
		}
	}
	bestID := ""
	bestLoad := -1
	slotsBlocked := false
	for _, id := range alive {
		n := sm.GetNodeState(id)
		if !candidate(n, false) {
			continue
		}
		if !hasRoom(n) {
			slotsBlocked = true
			continue
		}
		// A chapter's finalize runs only on its recording origin and waits there for a slot, which
		// a thumbnail backfill job, free to run on any node, would hold for the asset's length: the
		// backfill takes a recording origin's slot only beyond one per chapter waiting there.
		if job.JobType == mist.ProcessingJobTypeThumbnail && !tick.leavesFinalizeSlots(ctx, n, class) {
			slotsBlocked = true
			continue
		}
		load, _ := n.ClassLoad(class)
		load += tick.routed[id]
		if bestID == "" || load < bestLoad {
			bestID, bestLoad = id, load
		}
	}
	if bestID != "" {
		return bestID, "lowest_load:" + class, ""
	}
	reason := mist.ProcessingWaitFittingNodeUnavailable
	if inventory.err != nil || len(inventory.ids) == 0 {
		reason = mist.ProcessingWaitClusterUnavailable
	} else if slotsBlocked {
		reason = mist.ProcessingWaitSlots
	}
	detail := "no nodes in origin cluster " + origin + " with capacity for class " + class
	if len(alive) == 0 {
		detail = "no alive nodes"
	}
	return "", detail, reason
}
