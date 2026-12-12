package cmd

import (
	"strings"
	"testing"
	"time"

	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// doctorFleetFixture is one live edge that reports everything a check reads,
// one evicted edge and one edge silent for weeks; neither of the last two
// reports health, as in production.
func doctorFleetFixture() ([]*quartermasterpb.InfrastructureNode, map[string]*foghorncontrolpb.GetNodeHealthResponse) {
	now := time.Now()
	nodes := []*quartermasterpb.InfrastructureNode{
		{NodeId: "edge-live", NodeName: "edge-live", Status: quartermasterpb.NodeStatusActive, LastHeartbeat: timestamppb.New(now.Add(-time.Minute))},
		{NodeId: "prod-qa-newyork-native", NodeName: "prod-qa-newyork-native", Status: quartermasterpb.NodeStatusEvicted, LastHeartbeat: timestamppb.New(now.Add(-12 * 24 * time.Hour))},
		{NodeId: "edge-gone-quiet", NodeName: "edge-gone-quiet", Status: quartermasterpb.NodeStatusOffline, LastHeartbeat: timestamppb.New(now.Add(-10 * 24 * time.Hour))},
	}
	health := map[string]*foghorncontrolpb.GetNodeHealthResponse{
		"edge-live": {HostFacts: &foghorncontrolpb.NodeHostFacts{LandlockAbi: 6, MistNoNewPrivileges: proto.Bool(true), HasEdgeDomain: proto.Bool(true)}},
	}
	return nodes, health
}

func requireNoDecommissionedEdge(t *testing.T, check, message string) {
	t.Helper()
	for _, name := range []string{"prod-qa-newyork-native", "edge-gone-quiet"} {
		if strings.Contains(message, name) {
			t.Fatalf("%s judges %s, which is evicted or long offline: %s", check, name, message)
		}
	}
}

func TestEdgeDoctorChecksLeaveOutEvictedAndLongOfflineEdges(t *testing.T) {
	nodes, health := doctorFleetFixture()

	facts := evaluateEdgeHostFacts(nodes, health)
	requireNoDecommissionedEdge(t, "host facts", facts.Message)
	if !facts.OK {
		t.Fatalf("host facts = %s, want healthy for the one live edge", facts.Message)
	}

	requireNoDecommissionedEdge(t, "bandwidth capacity", evaluateEdgeCapacities(nodes, health).Message)
	requireNoDecommissionedEdge(t, "host profile", evaluateEdgeHostProfiles(nodes, health, nil).Message)

	config := edgeConfigNodesFromHealth(nodes, health, nil)
	if len(config) != 1 || config[0].Name != "edge-live" {
		t.Fatalf("edge config version judges %+v, want only edge-live", config)
	}
}

func TestSplitDoctorEdgesAndInventoryLine(t *testing.T) {
	now := time.Now()
	nodes, _ := doctorFleetFixture()
	nodes = append(nodes,
		&quartermasterpb.InfrastructureNode{NodeId: "edge-retired", Status: quartermasterpb.NodeStatusRetired},
		&quartermasterpb.InfrastructureNode{NodeId: "edge-new", Status: quartermasterpb.NodeStatusActive, CreatedAt: timestamppb.New(now.Add(-time.Hour))},
		&quartermasterpb.InfrastructureNode{NodeId: "edge-never", Status: quartermasterpb.NodeStatusActive, CreatedAt: timestamppb.New(now.Add(-30 * 24 * time.Hour))},
	)
	fleet := splitDoctorEdges(nodes, now)
	ids := func(ns []*quartermasterpb.InfrastructureNode) string {
		var out []string
		for _, n := range ns {
			out = append(out, n.GetNodeId())
		}
		return strings.Join(out, ",")
	}
	if got := ids(fleet.Checked); got != "edge-live,edge-new" {
		t.Fatalf("checked = %s", got)
	}
	if got := ids(fleet.Decommissioned); got != "prod-qa-newyork-native,edge-retired" {
		t.Fatalf("decommissioned = %s", got)
	}
	if got := ids(fleet.LongOffline); got != "edge-gone-quiet,edge-never" {
		t.Fatalf("long offline = %s", got)
	}

	line := evaluateEdgeInventory(fleet, now)
	if !line.OK {
		t.Fatalf("inventory line failed: %s", line.Message)
	}
	wantDate := now.Add(-10 * 24 * time.Hour).UTC().Format("2006-01-02")
	for _, want := range []string{"2 edge(s) checked", "edge-gone-quiet (last heartbeat " + wantDate + ")", "edge-never (never sent a heartbeat)", "2 evicted or retired not counted"} {
		if !strings.Contains(line.Message, want) {
			t.Fatalf("inventory line %q lacks %q", line.Message, want)
		}
	}
	if strings.Contains(line.Message, "prod-qa-newyork-native") {
		t.Fatalf("inventory line names an evicted edge: %s", line.Message)
	}
}
