package orchestrator

import (
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
)

// sendHostProfile is replaced in tests.
var sendHostProfile = control.SendHostProfile

// deliverHostProfiles sends the desired host profile to every node of the
// cluster that has not received it. It runs for unpaused targets only, the
// same hold an operator puts on component updates. Every setting of the
// profile applies in place (no media listener moves), so delivery needs no
// drain and uses no rollout budget.
func deliverHostProfiles(clusterID string) {
	_, snapshot := state.DefaultManager().GetClusterSnapshot()
	for _, node := range nodesInCluster(snapshot, clusterID) {
		if control.HostProfileDue(node) {
			sendHostProfile(node.NodeID)
		}
	}
}
