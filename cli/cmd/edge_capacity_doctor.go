package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/readiness"
	"frameworks/cli/internal/xexec"
	"frameworks/cli/pkg/health"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

func readLocalEdgeCapacity(ctx context.Context, dir, mode string) (*edgeCapacitySnapshot, error) {
	args := []string{"--silent", "--show-error", "--fail", "--max-time", "5", "http://localhost:18017/node/capacity"}
	var out, stderr string
	var err error
	if mode == "container" {
		out, stderr, err = runEdgeDocker(ctx, "", "", append([]string{"exec", "frameworks-edge", "curl"}, args...), dir)
	} else {
		_, out, stderr, err = xexec.Run(ctx, "curl", args, dir)
	}
	if err != nil {
		return nil, fmt.Errorf("local Helmsman capacity unavailable: %w (%s)", err, strings.TrimSpace(stderr))
	}
	var result edgeCapacitySnapshot
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, fmt.Errorf("decode local node capacity: %w", err)
	}
	return &result, nil
}

func evaluateEdgeCapacities(nodes []*quartermasterpb.InfrastructureNode, observations map[string]*foghorncontrolpb.GetNodeHealthResponse) *health.CheckResult {
	result := &health.CheckResult{Name: "edge_capacity", OK: true, Status: "healthy", CheckedAt: time.Now()}
	var warnings []string
	nodes = checkedDoctorEdges(nodes)
	for _, node := range nodes {
		record := node.GetCapacity()
		if record == nil {
			warnings = append(warnings, node.GetNodeId()+": capacity unavailable")
			continue
		}
		if record.GetEgressSource() == quartermasterpb.CapacitySource_CAPACITY_SOURCE_DEFAULT || record.GetIngressSource() == quartermasterpb.CapacitySource_CAPACITY_SOURCE_DEFAULT {
			warnings = append(warnings, node.GetNodeId()+": default 1 Gbit/s budget")
		}
		observed := observations[node.GetNodeId()]
		if observed == nil || observed.CapacityRevisionApplied == nil {
			warnings = append(warnings, node.GetNodeId()+": applied capacity unknown (offline or Helmsman does not report it)")
		} else if observed.GetCapacityRevisionApplied() != record.GetRevision() {
			warnings = append(warnings, node.GetNodeId()+": capacity not applied yet")
		}
	}
	if len(warnings) > 0 {
		sort.Strings(warnings)
		result.OK = false
		result.Status = yugabyteLayoutWarning
		result.Message = strings.Join(warnings, "; ")
	} else {
		result.Message = fmt.Sprintf("%d edge node budgets applied", len(nodes))
	}
	return result
}

func doctorEdgeCapacity(ctx context.Context, rc *resolvedCluster) *health.CheckResult {
	notChecked := func(err error) *health.CheckResult {
		return &health.CheckResult{Name: "edge_capacity", Status: yugabyteLayoutWarning, CheckedAt: time.Now(), Message: "not checked: " + err.Error()}
	}
	r, err := readDoctorEdges(ctx, rc, true)
	if err != nil {
		return notChecked(err)
	}
	return evaluateEdgeCapacities(r.fleet.Checked, r.health)
}

func edgeReadinessCapacity(snapshot *edgeCapacitySnapshot) *readiness.EdgeCapacity {
	if snapshot == nil {
		return nil
	}
	return &readiness.EdgeCapacity{NodeID: snapshot.NodeID, EgressSource: snapshot.EgressSource, IngressSource: snapshot.IngressSource, Revision: snapshot.Revision, AppliedRevision: snapshot.AppliedRevision}
}
