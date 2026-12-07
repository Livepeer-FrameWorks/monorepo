package orchestrator

import (
	"testing"
	"time"
)

// A node that leaves this Foghorn's memory while its update is open keeps its
// rollout slot: the slots are counted from the saved rows of the cluster, so
// the next node does not start before that update ends.
func TestEvictedNodeKeepsItsSlotOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-2")
	open := rolloutRowOrch{
		target: "stable:v1.2.3", phase: "updating", expected: `{"mist":"v2"}`,
		deadline: time.Now().Add(time.Minute).Truncate(time.Microsecond), attemptID: "a1", includesMist: true, clusterID: "cluster-a",
	}
	r.db.setRow("edge-1", open)
	r.expectPass()
	// An open update of another cluster takes no slot here.
	open.clusterID = "cluster-b"
	r.db.setRow("edge-1", open)
	r.expectPass("edge-2: mist")
}

// An update an older Foghorn saved has no cluster; it takes a slot while its
// node is one of the cluster's nodes in memory.
func TestOpenUpdateWithoutAClusterTakesTheSlotOfItsNodeOrch(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1", "edge-2")
	r.db.setRow("edge-1", rolloutRowOrch{
		target: "stable:v1.2.3", phase: "updating", expected: `{"mist":"v2"}`,
		deadline: time.Now().Add(time.Minute).Truncate(time.Microsecond),
	})
	r.expectPass()
}
