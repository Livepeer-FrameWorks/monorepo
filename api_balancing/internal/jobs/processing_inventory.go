package jobs

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

const processingInventoryGrace = time.Minute

var processingNodeProtocolOK = control.NodeProcessingProtocolOK

var nodeControlFeatures = control.NodeControlFeatures

var nodesAwaitingChapterFinalize = control.ListNodesAwaitingChapterFinalize

type processingClusterInventory struct {
	ids     []string
	budgets map[string]uint64
	err     error
}

func (i processingClusterInventory) budget(id string, sm *state.StreamStateManager) (uint64, bool) {
	if n := sm.GetNodeState(id); n != nil && n.ProcessingMemoryBudgetBytes != nil {
		if !n.CapProcessing {
			return 0, true
		}
		return *n.ProcessingMemoryBudgetBytes, true
	}
	b, ok := i.budgets[id]
	return b, ok
}

type processingTickInventory struct {
	// mu serializes routing: the jobs of a pass are dispatched side by side and share these caches.
	mu sync.Mutex
	// routed counts the jobs per node that were routed to it and are not delivered yet, so its load does not show them.
	routed    map[string]int
	warm      bool
	clusters  map[string]processingClusterInventory
	protocols map[string]bool
	// indexJobs caches which nodes declared support for index jobs.
	indexJobs map[string]bool
	// finalizeNodes are the recording origins with a chapter awaiting its finalize, read once per
	// tick; finalizeErr is the error reading them.
	finalizeNodes map[string]bool
	finalizeErr   error
}

func newProcessingTickInventory(warm bool) *processingTickInventory {
	return &processingTickInventory{warm: warm, routed: make(map[string]int), clusters: make(map[string]processingClusterInventory), protocols: make(map[string]bool), indexJobs: make(map[string]bool)}
}

// route picks the job's node; settled must be called with it once the job was delivered or given up.
func (t *processingTickInventory) route(ctx context.Context, job *processingJob) (nodeID, reason, waitReason string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	nodeID, reason, waitReason = routeProcessingJobWithInventory(ctx, job, t)
	if nodeID != "" {
		t.routed[nodeID]++
	}
	return nodeID, reason, waitReason
}

func (t *processingTickInventory) settled(nodeID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if nodeID != "" {
		t.routed[nodeID]--
	}
}

func (t *processingTickInventory) protocolCompatible(ctx context.Context, nodeID string) bool {
	if supported, present := t.protocols[nodeID]; present {
		return supported
	}
	supported, known := processingNodeProtocolOK(ctx, nodeID)
	compatible := !known || supported
	t.protocols[nodeID] = compatible
	return compatible
}

// awaitsChapterFinalize reports whether a chapter whose recording origin is the node waits for its
// finalize, or whether that is unknown this tick.
func (t *processingTickInventory) awaitsChapterFinalize(ctx context.Context, nodeID string) bool {
	if t.finalizeNodes == nil && t.finalizeErr == nil {
		nodes, err := nodesAwaitingChapterFinalize(ctx)
		t.finalizeErr = err
		t.finalizeNodes = make(map[string]bool, len(nodes))
		for _, id := range nodes {
			t.finalizeNodes[id] = true
		}
	}
	return t.finalizeErr != nil || t.finalizeNodes[nodeID]
}

// runsIndexJobs reports whether the node declared support for index jobs. Unlike protocolCompatible it
// refuses an unknown version: the send can be relayed to a Foghorn that predates the check on the owning
// connection, and an older sidecar transcodes the published asset.
func (t *processingTickInventory) runsIndexJobs(ctx context.Context, nodeID string) bool {
	if supported, present := t.indexJobs[nodeID]; present {
		return supported
	}
	features, known := nodeControlFeatures(ctx, nodeID)
	t.indexJobs[nodeID] = known && features.MediaIndexJobs
	return t.indexJobs[nodeID]
}

// clipSourceUsable reports whether the node may be sent a job with its source
// node. See setClipSourceAccess.
func clipSourceUsable(ctx context.Context, job *processingJob, nodeID string) bool {
	if !job.SourceParams.Valid || job.S3URL.Valid || strings.TrimSpace(job.SourceURL.String) != "" {
		return true
	}
	var params map[string]string
	if json.Unmarshal([]byte(job.SourceParams.String), &params) != nil {
		return true // dispatch refuses it
	}
	return setClipSourceAccess(ctx, job.TenantID, "", params, nodeID)
}

// setClipSourceAccess decides whether nodeID may use private addresses to read
// a job from its source node, and replaces any decision stored with the job. A
// job that does not read another node keeps no source address. It reports false
// when the node would have to check the address and cannot.
func setClipSourceAccess(ctx context.Context, tenantID, sourceURL string, params map[string]string, nodeID string) bool {
	delete(params, mist.ProcessingSourcePrivateParam)
	sourceNode := strings.TrimSpace(params["source_node_id"])
	if sourceURL != "" || sourceNode == nodeID {
		delete(params, "source_base_url")
	}
	if strings.TrimSpace(params["source_base_url"]) == "" {
		return true
	}
	decision, ok := control.DecideRelayFetch(ctx, tenantID, control.LocalRelaySource(sourceNode), nodeID)
	if ok && decision.PrivateAllowed {
		params[mist.ProcessingSourcePrivateParam] = "true"
	}
	return ok
}

func (t *processingTickInventory) cluster(ctx context.Context, id string) processingClusterInventory {
	if result, ok := t.clusters[id]; ok {
		return result
	}
	ids, err := registeredProcessingNodes(ctx, id)
	result := processingClusterInventory{ids: ids, err: err}
	if err == nil {
		result.budgets, result.err = control.LastProcessingMemoryBudgets(ctx, ids)
	}
	t.clusters[id] = result
	return result
}

// writesIndexVersion reports whether the node's MistServer writes at least the index version an index job
// asks for. Another node would build an index that is outdated again.
func writesIndexVersion(n *state.NodeState, job *processingJob) bool {
	var params map[string]string
	if !job.SourceParams.Valid || json.Unmarshal([]byte(job.SourceParams.String), &params) != nil {
		return false
	}
	version, err := strconv.ParseInt(params[mist.IndexJobVersionParam], 10, 64)
	return err == nil && version > 0 && n.MediaIndexRules[params[mist.IndexJobFormatParam]] >= version
}
