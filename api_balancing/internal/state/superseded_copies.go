package state

import (
	"context"
	"sync"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// SupersededCopyReconciler runs after a node's artifact report is durable. It
// returns, by artifact hash, the size of each reported copy that is a
// previous version of its artifact, and ok=false when it could not decide,
// which keeps the node's earlier verdict.
type SupersededCopyReconciler func(ctx context.Context, nodeID string, artifacts []*ipcpb.StoredArtifact) (superseded map[string]uint64, ok bool)

// supersededCopies holds, per node, the copies that are a previous version of
// their artifact, by size. A node's next report replaces its verdict, so a
// copy of the current version it writes later is not kept out for long.
type supersededCopies struct {
	mu        sync.RWMutex
	byNode    map[string]map[string]uint64
	reconcile SupersededCopyReconciler
}

// SetSupersededCopyReconciler installs the check that runs after each durable
// artifact report.
func (sm *StreamStateManager) SetSupersededCopyReconciler(fn SupersededCopyReconciler) {
	sm.superseded.mu.Lock()
	defer sm.superseded.mu.Unlock()
	sm.superseded.reconcile = fn
}

// ReplaceSupersededCopies records the node's previous-version copies, hash to
// size, in place of what was recorded for it before.
func (sm *StreamStateManager) ReplaceSupersededCopies(nodeID string, copies map[string]uint64) {
	sm.superseded.mu.Lock()
	defer sm.superseded.mu.Unlock()
	if len(copies) == 0 {
		delete(sm.superseded.byNode, nodeID)
		return
	}
	if sm.superseded.byNode == nil {
		sm.superseded.byNode = make(map[string]map[string]uint64)
	}
	kept := make(map[string]uint64, len(copies))
	for hash, size := range copies {
		kept[hash] = size
	}
	sm.superseded.byNode[nodeID] = kept
}

// MarkArtifactVersionReplaced records every copy of the artifact that another
// node than keepNodeID holds as a previous version: one of another size than
// currentSize, and, when objectVersion names the new stored object, every
// copy, since a node cannot show its copy is that object and a repair can keep
// the size.
func (sm *StreamStateManager) MarkArtifactVersionReplaced(hash, keepNodeID string, currentSize uint64, objectVersion string) {
	// Stale and unhealthy nodes too: their copies must stay out of routing once they recover.
	snapshot := sm.GetAllNodesSnapshot()
	if snapshot == nil || hash == "" || currentSize == 0 {
		return
	}
	sm.superseded.mu.Lock()
	defer sm.superseded.mu.Unlock()
	for _, node := range snapshot.Nodes {
		if node.NodeID == keepNodeID {
			continue
		}
		for _, artifact := range node.Artifacts {
			if artifact.GetClipHash() != hash || artifact.GetSizeBytes() == 0 {
				continue
			}
			if artifact.GetSizeBytes() == currentSize && objectVersion == "" {
				continue
			}
			if sm.superseded.byNode == nil {
				sm.superseded.byNode = make(map[string]map[string]uint64)
			}
			if sm.superseded.byNode[node.NodeID] == nil {
				sm.superseded.byNode[node.NodeID] = make(map[string]uint64)
			}
			sm.superseded.byNode[node.NodeID][hash] = artifact.GetSizeBytes()
			break
		}
	}
}

func (sm *StreamStateManager) isSupersededCopy(nodeID string, artifact *ipcpb.StoredArtifact) bool {
	sm.superseded.mu.RLock()
	defer sm.superseded.mu.RUnlock()
	size, ok := sm.superseded.byNode[nodeID][artifact.GetClipHash()]
	return ok && size == artifact.GetSizeBytes()
}

// afterInventoryWrite runs once a node's artifact report is durable.
func (sm *StreamStateManager) afterInventoryWrite(ctx context.Context, nodeID string, artifacts []*ipcpb.StoredArtifact) {
	sm.checkAndTriggerDtshSync(ctx, nodeID, artifacts)
	sm.superseded.mu.RLock()
	reconcile := sm.superseded.reconcile
	sm.superseded.mu.RUnlock()
	if reconcile == nil {
		return
	}
	if copies, ok := reconcile(ctx, nodeID, artifacts); ok {
		sm.ReplaceSupersededCopies(nodeID, copies)
	}
}
