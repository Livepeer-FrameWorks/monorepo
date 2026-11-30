package state

import (
	"strings"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// SetNodeMediaIndexRules records the index versions a node's MistServer writes. A report without any
// (Mist not answering yet, or an older sidecar) keeps the recorded ones.
func (sm *StreamStateManager) SetNodeMediaIndexRules(nodeID string, rules []*ipcpb.MediaIndexRule) {
	if strings.TrimSpace(nodeID) == "" || len(rules) == 0 {
		return
	}
	versions := make(map[string]int64, len(rules))
	for _, rule := range rules {
		if format := strings.ToLower(strings.TrimSpace(rule.GetFormat())); format != "" && rule.GetVersion() > 0 {
			versions[format] = rule.GetVersion()
		}
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	n := sm.nodes[nodeID]
	if n == nil {
		n = newNodeState(nodeID)
		sm.nodes[nodeID] = n
	}
	n.MediaIndexRules = versions
}

// MediaIndexVersions returns the newest index version per media format that the cluster's healthy
// processing nodes write, by cluster. Only those nodes can rebuild an index to it.
func (sm *StreamStateManager) MediaIndexVersions() map[string]map[string]int64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make(map[string]map[string]int64)
	for _, n := range sm.nodes {
		if n == nil || !n.IsHealthy || n.IsStale || !n.CapProcessing || n.ClusterID == "" {
			continue
		}
		for format, version := range n.MediaIndexRules {
			if out[n.ClusterID] == nil {
				out[n.ClusterID] = make(map[string]int64)
			}
			out[n.ClusterID][format] = max(out[n.ClusterID][format], version)
		}
	}
	return out
}
