package cmd

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

func hostProfileHealth(state, reason string, applied uint32) *foghorncontrolpb.GetNodeHealthResponse {
	return &foghorncontrolpb.GetNodeHealthResponse{HostProfile: &foghorncontrolpb.NodeHostProfile{
		DesiredRevision: 1, NodeDesiredRevision: 1, AppliedRevision: applied, State: state, Reason: reason,
	}}
}

func TestEvaluateEdgeHostProfilesCountsOnlyReportedApplies(t *testing.T) {
	nodes := []*quartermasterpb.InfrastructureNode{{NodeId: "n1", NodeName: "edge-eu-1"}, {NodeId: "n2", NodeName: "edge-us-1"}}
	for name, tc := range map[string]struct {
		health     map[string]*foghorncontrolpb.GetNodeHealthResponse
		unreported map[string]string
		wantStatus string
		wantOK     bool
		wantText   []string
	}{
		"every edge applied": {
			health:     map[string]*foghorncontrolpb.GetNodeHealthResponse{"n1": hostProfileHealth("applied", "", 1), "n2": hostProfileHealth("applied", "", 1)},
			wantStatus: "healthy", wantOK: true, wantText: []string{"2/2"},
		},
		"one failed": {
			health:     map[string]*foghorncontrolpb.GetNodeHealthResponse{"n1": hostProfileHealth("failed", "resolution_failed", 0), "n2": hostProfileHealth("applied", "", 1)},
			wantStatus: "unhealthy", wantText: []string{"1 failed", "edge-eu-1", "resolution_failed"},
		},
		"prod today: no helper on either edge": {
			health:     map[string]*foghorncontrolpb.GetNodeHealthResponse{"n1": hostProfileHealth("unsupported", "helper_missing", 0), "n2": hostProfileHealth("unsupported", "helper_missing", 0)},
			wantStatus: "degraded", wantText: []string{"0/2", "2 without the host profile helper", "helper_missing"},
		},
		"still applying, one not reporting": {
			health:     map[string]*foghorncontrolpb.GetNodeHealthResponse{"n1": hostProfileHealth("pending", "", 0)},
			unreported: map[string]string{"n2": "no heartbeat"},
			wantStatus: yugabyteLayoutWarning, wantText: []string{"2 not applied yet", "edge-us-1 (not reporting: no heartbeat)"},
		},
		"Foghorn before host profiles": {
			health:     map[string]*foghorncontrolpb.GetNodeHealthResponse{"n1": {}, "n2": {}},
			wantStatus: yugabyteLayoutWarning, wantText: []string{"predates host profiles"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			result := evaluateEdgeHostProfiles(nodes, tc.health, tc.unreported)
			if result.Status != tc.wantStatus || result.OK != tc.wantOK {
				t.Fatalf("status %s ok %t, want %s %t: %s", result.Status, result.OK, tc.wantStatus, tc.wantOK, result.Message)
			}
			for _, want := range tc.wantText {
				if !strings.Contains(result.Message, want) {
					t.Errorf("message lacks %q: %s", want, result.Message)
				}
			}
		})
	}
}

// The release verdict and the host profile verdict stay apart: an edge on the
// target release is converged for the release while its host profile is
// pending, and the report says the host profile is not applied.
func TestRolloutStatusNeverLetsTheReleaseClaimHostConvergence(t *testing.T) {
	exp := edgeRolloutExpectation{ClusterID: "media-eu-1", TargetRelease: "stable:v2", Components: map[string]string{"helmsman": "v2"}}
	node := evaluateEdgeNode(exp, &foghorncontrolpb.NodeUpdateStatus{
		NodeId: "edge-eu-1", Connected: true, AutomaticUpdates: true,
		ComponentVersions: []*foghorncontrolpb.NodeComponentVersion{{Component: "helmsman", Version: "v2"}},
		HostProfile:       &foghorncontrolpb.NodeHostProfile{DesiredRevision: 1, State: "unsupported", Reason: "helper_missing"},
	})
	outcome := edgeRolloutOutcome{Clusters: []edgeClusterRollout{{Expectation: exp, Nodes: []edgeNodeRollout{node}}}}
	if !outcome.Converged() {
		t.Fatal("the release verdict depends on the host profile")
	}
	summary, converged := outcome.hostProfileSummary()
	if converged || !strings.Contains(summary, "applied on 0/1") || !strings.Contains(summary, "1 unsupported") {
		t.Fatalf("host profile summary = %q converged=%t", summary, converged)
	}
	var out bytes.Buffer
	if err := reportEdgeRollout(&out, outcome, 0); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"host_profile=unsupported r0/1 (helper_missing)", "All edges run the target release", "Host profile revision 1 applied on 0/1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}

	node.HostProfile = &foghorncontrolpb.NodeHostProfile{DesiredRevision: 1, AppliedRevision: 1, State: "applied"}
	outcome.Clusters[0].Nodes[0] = node
	if summary, converged := outcome.hostProfileSummary(); !converged || !strings.Contains(summary, "1/1") {
		t.Fatalf("applied: %q converged=%t", summary, converged)
	}

	node.HostProfile = nil
	outcome.Clusters[0].Nodes[0] = node
	if summary, _ := outcome.hostProfileSummary(); summary != "" {
		t.Fatalf("a Foghorn without host profiles produced %q", summary)
	}
}

// The profile reserves every fixed listener the doctor plans on an edge, so
// the doctor's source-port check passes on an edge that applied it.
func TestHostProfileReservesEveryListenerTheDoctorPlansOnAnEdge(t *testing.T) {
	reserved := edgehostprofile.EdgeFixedListenerPorts()
	for _, mode := range []string{"native", "container"} {
		for _, l := range edgeBundleListeners(mode, true) {
			if !slices.Contains(reserved, uint32(l.Port)) { //nolint:gosec // listener ports are below 65536
				t.Errorf("%s edge listener %d (%s) is not in the host profile's reserved ports", mode, l.Port, l.Owner)
			}
		}
	}
	profile := edgehostprofile.Desired()
	if exposed := listenersInEphemeralRange(int(profile.GetLocalPortRangeLow()), int(profile.GetLocalPortRangeHigh()), reservedSet(profile.GetReservedPorts()), edgeBundleListeners("native", true)); len(exposed) != 0 {
		t.Fatalf("listeners still exposed under the profile: %v", exposed)
	}
	// The prod finding: the wide range an old CLI wrote, now with the
	// profile's reservations.
	if exposed := listenersInEphemeralRange(1024, 65535, reservedSet(profile.GetReservedPorts()), edgeBundleListeners("native", true)); len(exposed) != 0 {
		t.Fatalf("listeners exposed in a wide range despite the reservation: %v", exposed)
	}
}

func reservedSet(ports []uint32) portSet {
	set := portSet{}
	for _, port := range ports {
		set = append(set, [2]int{int(port), int(port)})
	}
	return set
}
