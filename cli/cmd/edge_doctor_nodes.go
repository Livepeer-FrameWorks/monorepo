package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/health"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// edgeLongOfflineAfter is how long an edge may go without a Quartermaster
// heartbeat before the doctor stops judging its config, capacity and host
// facts and lists it once as long offline instead.
const edgeLongOfflineAfter = 7 * 24 * time.Hour

// doctorEdgeFleet is a cluster's edges as the doctor's edge checks see them.
// Evicted and retired edges are out of the fleet; long-offline edges are
// still in it but report nothing a check could judge.
type doctorEdgeFleet struct {
	Checked        []*quartermasterpb.InfrastructureNode
	Decommissioned []*quartermasterpb.InfrastructureNode
	LongOffline    []*quartermasterpb.InfrastructureNode
}

// splitDoctorEdges sorts nodes into the edges the checks judge, the evicted
// or retired ones, and those without a heartbeat for edgeLongOfflineAfter. A
// node that never sent a heartbeat counts from its creation.
func splitDoctorEdges(nodes []*quartermasterpb.InfrastructureNode, now time.Time) doctorEdgeFleet {
	var fleet doctorEdgeFleet
	for _, n := range nodes {
		if n == nil {
			continue
		}
		switch n.GetStatus() {
		case quartermasterpb.NodeStatusEvicted, quartermasterpb.NodeStatusRetired:
			fleet.Decommissioned = append(fleet.Decommissioned, n)
			continue
		}
		seen := n.GetLastHeartbeat()
		if seen == nil {
			seen = n.GetCreatedAt()
		}
		if seen != nil && now.Sub(seen.AsTime()) > edgeLongOfflineAfter {
			fleet.LongOffline = append(fleet.LongOffline, n)
			continue
		}
		fleet.Checked = append(fleet.Checked, n)
	}
	return fleet
}

// checkedDoctorEdges is the subset of nodes the edge checks judge.
func checkedDoctorEdges(nodes []*quartermasterpb.InfrastructureNode) []*quartermasterpb.InfrastructureNode {
	return splitDoctorEdges(nodes, time.Now()).Checked
}

// evaluateEdgeInventory is the doctor's one informational line about edges the
// other edge checks leave out. It never fails.
func evaluateEdgeInventory(fleet doctorEdgeFleet, now time.Time) *health.CheckResult {
	result := &health.CheckResult{Name: "edge_inventory", OK: true, Status: "healthy", CheckedAt: now}
	parts := []string{fmt.Sprintf("%d edge(s) checked", len(fleet.Checked))}
	if len(fleet.LongOffline) > 0 {
		names := make([]string, 0, len(fleet.LongOffline))
		for _, n := range fleet.LongOffline {
			entry := firstNonEmpty(n.GetNodeName(), n.GetNodeId())
			if hb := n.GetLastHeartbeat(); hb != nil {
				entry += " (last heartbeat " + hb.AsTime().UTC().Format("2006-01-02") + ")"
			} else {
				entry += " (never sent a heartbeat)"
			}
			names = append(names, entry)
		}
		sort.Strings(names)
		parts = append(parts, fmt.Sprintf("%d long offline, no heartbeat for over %d days, left out of the edge checks: %s",
			len(names), int(edgeLongOfflineAfter.Hours()/24), strings.Join(names, ", ")))
	}
	if len(fleet.Decommissioned) > 0 {
		parts = append(parts, fmt.Sprintf("%d evicted or retired not counted", len(fleet.Decommissioned)))
	}
	result.Message = strings.Join(parts, "; ")
	return result
}

// doctorEdgeReadings is the cluster's edge fleet with each checked edge's
// health from the Foghorn serving its cluster.
type doctorEdgeReadings struct {
	fleet   doctorEdgeFleet
	health  map[string]*foghorncontrolpb.GetNodeHealthResponse
	missing map[string]string
}

// readDoctorEdges lists every edge of the doctor's cluster and, when
// withHealth is set, reads the health of the edges the checks judge, so no
// health read waits on an evicted or long-offline edge.
func readDoctorEdges(ctx context.Context, rc *resolvedCluster, withHealth bool) (doctorEdgeReadings, error) {
	cfg, err := lifecycleContextForResolved(ctx, rc)
	if err != nil {
		return doctorEdgeReadings{}, err
	}
	resolver := controlplane.NewResolverWithManifest(cfg, rc.Manifest, rc.ManifestPath, rc.AgeKey)
	defer resolver.Close()
	qm, err := doctorQuartermasterClient(ctx, resolver, cfg)
	if err != nil {
		return doctorEdgeReadings{}, err
	}
	defer func() { _ = qm.Close() }()
	cctx, cancel := clusterNodesRPCContext(ctx, cfg, 30*time.Second)
	defer cancel()
	nodes, err := listCapacityNodes(cctx, qm, cfg.ClusterID)
	if err != nil {
		return doctorEdgeReadings{}, fmt.Errorf("list edge nodes: %w", err)
	}
	r := doctorEdgeReadings{fleet: splitDoctorEdges(nodes, time.Now())}
	if withHealth {
		r.health, _, r.missing = collectNodeHealth(cctx, cfg, r.fleet.Checked, foghornNodeHealthDialer(resolver, cfg))
	}
	return r, nil
}

// doctorEdgeInventory reports the edges the edge checks leave out.
func doctorEdgeInventory(ctx context.Context, rc *resolvedCluster) *health.CheckResult {
	r, err := readDoctorEdges(ctx, rc, false)
	if err != nil {
		return &health.CheckResult{Name: "edge_inventory", Status: yugabyteLayoutWarning, CheckedAt: time.Now(), Message: "not checked: " + err.Error()}
	}
	return evaluateEdgeInventory(r.fleet, time.Now())
}
