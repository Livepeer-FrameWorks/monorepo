package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/controlplane"
	"frameworks/cli/pkg/health"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// hostFactsWarnings are the doctor warnings for one node's reported host
// facts: the conditions that weaken an edge's sandbox or relay.
func hostFactsWarnings(nodeID string, facts *foghorncontrolpb.NodeHostFacts) []string {
	if facts == nil {
		return []string{nodeID + ": host facts not reported (Helmsman too old or offline)"}
	}
	var warnings []string
	if facts.GetLandlockAbi() == 0 {
		warnings = append(warnings, nodeID+": no Landlock in the kernel")
	}
	// Landlock restricts the network from ABI 4. Mist confines configured
	// commands when any of these three is set, and MistUtilSandbox refuses to
	// start one whose network stays off on an older ABI.
	env := facts.GetMistSandboxEnv()
	_, read := env["MIST_CONFIGURED_READ_PATHS"]
	_, write := env["MIST_CONFIGURED_WRITE_PATHS"]
	net, netSet := env["MIST_CONFIGURED_NET"]
	if abi := facts.GetLandlockAbi(); abi > 0 && abi < 4 && (read || write || netSet) && net != "any" {
		warnings = append(warnings, fmt.Sprintf("%s: Landlock ABI %d cannot keep configured commands off the network, so Mist refuses to start them", nodeID, abi))
	}
	if facts.MistNoNewPrivileges != nil && !facts.GetMistNoNewPrivileges() {
		warnings = append(warnings, nodeID+": Mist controller runs without no-new-privileges (service sandbox inactive)")
	}
	if facts.HasEdgeDomain != nil && !facts.GetHasEdgeDomain() {
		warnings = append(warnings, nodeID+": no edge domain (peer relay reads fall back to plain HTTP)")
	}
	if installed, running := facts.GetMistInstalledControllerSha256(), facts.GetMistRunningControllerSha256(); installed != "" && running != "" && installed != running {
		warnings = append(warnings, nodeID+": Mist controller does not run the installed package")
	}
	return warnings
}

func evaluateEdgeHostFacts(nodes []*quartermasterpb.InfrastructureNode, observations map[string]*foghorncontrolpb.GetNodeHealthResponse) *health.CheckResult {
	result := &health.CheckResult{Name: "edge_host_facts", OK: true, Status: "healthy", CheckedAt: time.Now()}
	var warnings []string
	for _, node := range nodes {
		warnings = append(warnings, hostFactsWarnings(node.GetNodeId(), observations[node.GetNodeId()].GetHostFacts())...)
	}
	if len(warnings) > 0 {
		sort.Strings(warnings)
		result.OK = false
		result.Status = yugabyteLayoutWarning
		result.Message = strings.Join(warnings, "; ")
	} else {
		result.Message = fmt.Sprintf("%d edge hosts report Landlock, a sandboxed Mist controller running its installed package, and an edge domain", len(nodes))
	}
	return result
}

func doctorEdgeHostFacts(ctx context.Context, rc *resolvedCluster) *health.CheckResult {
	notChecked := func(err error) *health.CheckResult {
		return &health.CheckResult{Name: "edge_host_facts", Status: yugabyteLayoutWarning, CheckedAt: time.Now(), Message: "not checked: " + err.Error()}
	}
	cfg, err := lifecycleContextForResolved(ctx, rc)
	if err != nil {
		return notChecked(err)
	}
	resolver := controlplane.NewResolverWithManifest(cfg, rc.Manifest, rc.ManifestPath, rc.AgeKey)
	defer resolver.Close()
	endpoint, err := resolver.ResolveGRPC(ctx, "quartermaster")
	if err != nil {
		return notChecked(err)
	}
	qm, err := qmclient.NewGRPCClient(clusterNodesQuartermasterGRPCConfig(endpoint, cfg))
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
	observations, _, _ := collectNodeHealth(cctx, cfg, nodes, foghornNodeHealthDialer(resolver, cfg))
	return evaluateEdgeHostFacts(nodes, observations)
}

// printHostFacts writes the host facts block of `cluster diagnose node`.
func printHostFacts(w io.Writer, facts *foghorncontrolpb.NodeHostFacts) {
	if facts == nil {
		fmt.Fprintln(w, "  Host facts: not reported (Helmsman does not report them)")
		return
	}
	known := func(v *bool, yes, no string) string {
		switch {
		case v == nil:
			return "unknown"
		case *v:
			return yes
		default:
			return no
		}
	}
	collected := "-"
	if at := facts.GetCollectedAtUnix(); at > 0 {
		collected = time.Unix(at, 0).UTC().Format(time.RFC3339)
	}
	fmt.Fprintf(w, "  Host facts (collected %s):\n", collected)
	fmt.Fprintf(w, "    kernel=%s landlock_abi=%d mptcp=%s shm=%s\n", dashIfEmpty(facts.GetKernelVersion()), facts.GetLandlockAbi(),
		known(facts.MptcpEnabled, "on", "off"), formatGiB(facts.GetShmSizeBytes()))
	fmt.Fprintf(w, "    mist_no_new_privileges=%s ffmpeg=%s edge_domain=%s\n", known(facts.MistNoNewPrivileges, "yes", "no"),
		dashIfEmpty(facts.GetFfmpegPath()), known(facts.HasEdgeDomain, "yes", "no"))
	installed, running := facts.GetMistInstalledControllerSha256(), facts.GetMistRunningControllerSha256()
	switch {
	case installed == "" || running == "":
		fmt.Fprintln(w, "    mist_controller=unknown (executable not readable)")
	case installed == running:
		fmt.Fprintln(w, "    mist_controller=matches installed package")
	default:
		fmt.Fprintf(w, "    mist_controller=DIFFERS from installed package (running %s, installed %s)\n", shortDigest(running), shortDigest(installed))
	}
	if !facts.GetMistEnvironmentRead() {
		fmt.Fprintln(w, "    mist_sandbox_env=unknown (controller environment not readable)")
		return
	}
	names := make([]string, 0, len(facts.GetMistSandboxEnv()))
	for name := range facts.GetMistSandboxEnv() {
		names = append(names, name)
	}
	slices.Sort(names)
	if len(names) == 0 {
		fmt.Fprintln(w, "    mist_sandbox_env=none set")
	}
	for _, name := range names {
		fmt.Fprintf(w, "    %s=%s\n", name, facts.GetMistSandboxEnv()[name])
	}
}

func formatGiB(bytes uint64) string {
	if bytes == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(1<<30))
}

func shortDigest(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}
