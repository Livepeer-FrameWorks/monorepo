package cmd

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/health"

	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// hostProfileText renders a node's host profile as
// "state rA/D (reason: detail)".
func hostProfileText(p *foghorncontrolpb.NodeHostProfile) string {
	if p == nil {
		return "not reported by Foghorn"
	}
	text := fmt.Sprintf("%s r%d/%d", p.GetState(), p.GetAppliedRevision(), p.GetDesiredRevision())
	var why []string
	if p.GetReason() != "" {
		why = append(why, p.GetReason())
	}
	if p.GetDetail() != "" && p.GetState() != "applied" {
		why = append(why, p.GetDetail())
	}
	if len(why) > 0 {
		text += " (" + strings.Join(why, ": ") + ")"
	}
	return text
}

// evaluateEdgeHostProfiles builds the doctor verdict over the cluster's
// edges' host profiles. A failed apply fails the check. An edge without the
// helper is degraded: nothing changes on its host until `edge provision`
// installs the helper once. An edge still applying, or one whose Helmsman or
// Foghorn does not report host profiles, leaves the check unverified. Only a
// reported applied revision counts as converged.
func evaluateEdgeHostProfiles(nodes []*quartermasterpb.InfrastructureNode, healthByID map[string]*foghorncontrolpb.GetNodeHealthResponse, unreported map[string]string) *health.CheckResult {
	result := &health.CheckResult{Name: "edge_host_profile", CheckedAt: time.Now(), Metadata: map[string]string{}}
	if len(nodes) == 0 {
		result.OK, result.Status, result.Message = true, "healthy", "no edge nodes registered"
		return result
	}
	var failed, unsupported, waiting []string
	applied := 0
	for _, n := range nodes {
		name := firstNonEmpty(n.GetNodeName(), n.GetNodeId())
		h := healthByID[n.GetNodeId()]
		switch {
		case h == nil:
			entry := name + " (not reporting"
			if reason := strings.TrimSpace(unreported[n.GetNodeId()]); reason != "" {
				entry += ": " + reason
			}
			waiting = append(waiting, entry+")")
			continue
		case h.GetHostProfile() == nil:
			waiting = append(waiting, name+" (its Foghorn predates host profiles)")
			continue
		}
		entry := fmt.Sprintf("%s (%s)", name, hostProfileText(h.GetHostProfile()))
		switch h.GetHostProfile().GetState() {
		case "applied":
			applied++
		case "failed":
			failed = append(failed, entry)
		case "unsupported":
			unsupported = append(unsupported, entry)
		default:
			waiting = append(waiting, entry)
		}
	}
	sort.Strings(failed)
	sort.Strings(unsupported)
	sort.Strings(waiting)
	var parts []string
	if len(failed) > 0 {
		parts = append(parts, fmt.Sprintf("%d failed: %s", len(failed), strings.Join(failed, "; ")))
	}
	if len(unsupported) > 0 {
		parts = append(parts, fmt.Sprintf("%d without the host profile helper: %s", len(unsupported), strings.Join(unsupported, "; ")))
	}
	if len(waiting) > 0 {
		parts = append(parts, fmt.Sprintf("%d not applied yet: %s", len(waiting), strings.Join(waiting, "; ")))
	}
	summary := fmt.Sprintf("%d/%d edge(s) applied the host profile", applied, len(nodes))
	switch {
	case len(failed) > 0:
		result.Status = "unhealthy"
	case len(unsupported) > 0:
		result.Status = "degraded"
	case len(waiting) > 0:
		result.Status = yugabyteLayoutWarning
	default:
		result.OK, result.Status, result.Message = true, "healthy", summary
		return result
	}
	result.Message = summary + "; " + strings.Join(parts, "; ")
	return result
}

// doctorEdgeHostProfiles reads every edge's host profile from the Foghorn
// serving its cluster.
func doctorEdgeHostProfiles(ctx context.Context, rc *resolvedCluster) *health.CheckResult {
	notChecked := func(err error) *health.CheckResult {
		return &health.CheckResult{Name: "edge_host_profile", Status: yugabyteLayoutWarning, CheckedAt: time.Now(), Message: "not checked: " + err.Error()}
	}
	cfg, err := lifecycleContextForResolved(ctx, rc)
	if err != nil {
		return notChecked(err)
	}
	resolver := controlplane.NewResolverWithManifest(cfg, rc.Manifest, rc.ManifestPath, rc.AgeKey)
	defer resolver.Close()
	qm, err := doctorQuartermasterClient(ctx, resolver, cfg)
	if err != nil {
		return notChecked(err)
	}
	defer func() { _ = qm.Close() }()
	cctx, cancel := clusterNodesRPCContext(ctx, cfg, 30*time.Second)
	defer cancel()
	nodes, err := listCapacityNodes(cctx, qm, cfg.ClusterID)
	if err != nil {
		return notChecked(err)
	}
	healthByID, _, missing := collectNodeHealth(cctx, cfg, nodes, foghornNodeHealthDialer(resolver, cfg))
	return evaluateEdgeHostProfiles(nodes, healthByID, missing)
}

// printHostProfile writes the host profile line of `cluster diagnose node`.
func printHostProfile(w io.Writer, p *foghorncontrolpb.NodeHostProfile) {
	line := "  Host profile: " + hostProfileText(p)
	if p != nil && p.GetHelperVersion() != "" {
		line += " helper=" + p.GetHelperVersion()
	}
	fmt.Fprintln(w, line)
}
