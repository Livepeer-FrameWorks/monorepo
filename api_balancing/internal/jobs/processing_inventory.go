package jobs

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

const processingInventoryGrace = time.Minute

var processingNodeProtocolOK = control.NodeProcessingProtocolOK

var nodeControlFeatures = control.NodeControlFeatures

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
	warm      bool
	clusters  map[string]processingClusterInventory
	protocols map[string]bool
	// indexJobs caches which nodes declared support for index jobs.
	indexJobs map[string]bool
}

func newProcessingTickInventory(warm bool) *processingTickInventory {
	return &processingTickInventory{warm: warm, clusters: make(map[string]processingClusterInventory), protocols: make(map[string]bool), indexJobs: make(map[string]bool)}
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
