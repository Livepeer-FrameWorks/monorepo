package orchestrator

import (
	"slices"
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A node that runs the release gets the packages for its install records, and
// no update for them.
func TestANodeOnTheReleaseGetsItsInstalledPackages(t *testing.T) {
	r := newRolloutOrch(t, manifestOrch("helmsman=v2", "mist=v3"), "node-1", "node-2")
	previous := sendInstalledPackages
	t.Cleanup(func() { sendInstalledPackages = previous })
	sent := map[string][]string{}
	sendInstalledPackages = func(nodeID string, components []*ipcpb.DesiredComponent) {
		for _, component := range components {
			sent[nodeID] = append(sent[nodeID], component.GetComponent()+" "+component.GetVersion()+" "+component.GetChecksum())
		}
	}
	for component, version := range map[string]string{"helmsman": "v2", "mist": "v3"} {
		r.complete("node-1", component, version)
	}
	r.complete("node-2", "helmsman", "v1")
	r.complete("node-2", "mist", "v3")

	for _, update := range r.pass() {
		if update != "node-2: helmsman" {
			t.Errorf("update %q; want only the outdated Helmsman of node-2", update)
		}
	}
	if want := []string{"helmsman v2 sha256:bb", "mist v3 sha256:bb"}; !slices.Equal(sent["node-1"], want) || len(sent["node-2"]) != 0 {
		t.Fatalf("packages sent = %v, want %v to node-1 only", sent, want)
	}
}
