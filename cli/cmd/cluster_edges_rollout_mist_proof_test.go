package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
)

// Each edge shows its newest check of the installed MistServer. An edge whose
// installed MistServer does not match its own package file list has failed,
// also at the target versions; a package without a list, or a Helmsman that
// does not check, decides nothing.
func TestEdgeRolloutShowsTheMistPackageProof(t *testing.T) {
	atTarget := map[string]string{"helmsman": "v0.3.11", "mist": "v3.10.1"}
	verified := edgeStatus("edge-1", "idle", "", atTarget)
	verified.MistPackageProof = &foghorncontrolpb.NodeMistPackageProof{State: "verified", Version: "v3.10.1", FilesChecked: 412, RequestId: "a1b2"}
	noList := edgeStatus("edge-2", "idle", "", atTarget)
	noList.MistPackageProof = &foghorncontrolpb.NodeMistPackageProof{State: "no_list", Version: "v3.10.1"}
	changed := edgeStatus("edge-3", "idle", "", atTarget)
	changed.MistPackageProof = &foghorncontrolpb.NodeMistPackageProof{
		State: "mismatch", Version: "v3.10.1", FilesChecked: 412, FilesFailed: 2,
		Failures: []string{"bin/MistInHLS: missing", "lib/libmist.so: sha256 00, listed 11"},
	}
	older := edgeStatus("edge-4", "idle", "", atTarget)
	src := &fakeEdgeRolloutSource{
		exp:      v0311Expectation(),
		enrolled: []string{"edge-1", "edge-2", "edge-3", "edge-4"},
		statuses: []*foghorncontrolpb.NodeUpdateStatus{verified, noList, changed, older},
	}
	var out bytes.Buffer
	outcome := waitEdgeRollout(context.Background(), &out, src, []string{"media-eu"}, 0, time.Millisecond)
	err := reportEdgeRollout(&out, outcome, 0)
	for _, want := range []string{
		"    edge-1  converged phase=idle mist_proof=verified (412 files, v3.10.1)",
		"    edge-2  converged phase=idle mist_proof=no_list (v3.10.1)",
		"    edge-3  failed phase=idle mist_proof=mismatch (2 of 412 files failed, v3.10.1: bin/MistInHLS: missing; lib/libmist.so: sha256 00, listed 11)",
		"    edge-4  converged phase=idle\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q:\n%s", want, out.String())
		}
	}
	if outcome.Converged() || err == nil {
		t.Errorf("converged=%t err=%v; want the edge with a changed package to fail the rollout", outcome.Converged(), err)
	}
}
