package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	fwssh "frameworks/cli/pkg/ssh"

	"github.com/spf13/cobra"
)

// serviceStatus holds the collected version info for a single service entry.
type serviceStatus struct {
	Name              string                 `json:"name"`
	Deployed          string                 `json:"deployed"`
	Available         string                 `json:"available"`
	Status            string                 `json:"status"`
	Mode              string                 `json:"mode"`
	RunningReplicas   int                    `json:"running_replicas"`
	TotalReplicas     int                    `json:"total_replicas"`
	Replicas          []serviceReplicaStatus `json:"replicas"`
	ArtifactComponent string                 `json:"artifact_component,omitempty"`
}

type serviceReplicaStatus struct {
	Host           string                            `json:"host"`
	Deployed       string                            `json:"deployed"`
	Status         string                            `json:"status"`
	Mode           string                            `json:"mode"`
	ArtifactDigest string                            `json:"artifact_digest,omitempty"`
	NativeArtifact *detect.NativeArtifactObservation `json:"native_artifact,omitempty"`
	ArtifactMatch  string                            `json:"artifact_match,omitempty"`
	Error          string                            `json:"error,omitempty"`
}

func newClusterStatusCmd() *cobra.Command {
	var jsonOutput bool
	var evidence bool
	var version string

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show deployed vs available versions for all cluster services",
		Long: `Compare the currently deployed service versions against the latest
available versions from the GitOps manifest.

Fetches the release manifest for the cluster's configured channel (default:
stable) and detects each enabled service on every configured host. The table
shows whether each service is up to date, has an upgrade available, is not
running, is not installed, or has diverged across replicas.`,
		Example: `  frameworks cluster status
  frameworks cluster status --manifest /etc/frameworks/cluster.yaml
  frameworks cluster status --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifestForOutput(cmd, jsonOutput || output == "json" || evidence)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			return runClusterStatus(cmd, rc, jsonOutput || output == "json" || evidence)
		},
	}

	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Emit machine-readable JSON output")
	cmd.Flags().BoolVar(&evidence, "evidence", false, "Emit a release and observed artifact snapshot as JSON")
	cmd.Flags().StringVar(&version, "version", "", "Release to compare with (defaults to cluster channel)")

	return cmd
}

func runClusterStatus(cmd *cobra.Command, rc *resolvedCluster, jsonOutput bool) error {
	manifest := rc.Manifest
	channel := manifest.ResolvedChannel()
	selector := stringFlag(cmd, "version").Value
	evidence := stringFlag(cmd, "evidence").Value == "true"
	gitopsChannel, gitopsVersion := gitops.ResolveVersion(firstNonEmpty(selector, channel))

	gitopsManifest, err := gitops.FetchFromRepositoriesContext(cmd.Context(), gitops.FetchOptions{Fresh: evidence}, rc.ReleaseRepos, gitopsChannel, gitopsVersion)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return &ExitCodeError{Code: 130, Message: "cluster status interrupted"}
		}
		return &ExitCodeError{Code: 2, Message: fmt.Sprintf("failed to fetch gitops manifest (channel: %s): %v", channel, err)}
	}

	return runClusterStatusWithRelease(cmd, rc, jsonOutput, gitopsManifest, nil)
}

type statusDetector func(context.Context, inventory.Host, string) (*detect.ServiceState, error)

func runClusterStatusWithRelease(cmd *cobra.Command, rc *resolvedCluster, jsonOutput bool, gitopsManifest *gitops.Manifest, inspect statusDetector) error {
	return runClusterStatusWithTimeout(cmd, rc, jsonOutput, gitopsManifest, inspect, 60*time.Second)
}

func runClusterStatusWithTimeout(cmd *cobra.Command, rc *resolvedCluster, jsonOutput bool, gitopsManifest *gitops.Manifest, inspect statusDetector, timeout time.Duration) error {
	manifest := rc.Manifest
	channel := manifest.ResolvedChannel()
	evidence := stringFlag(cmd, "evidence").Value == "true"
	started := time.Now().UTC()
	var pins map[string][]releaseArtifactPin
	if evidence {
		pins = manifestArtifactPins(gitopsManifest)
	}
	if !jsonOutput {
		fmt.Fprintf(cmd.OutOrStdout(), "Cluster: %s-%s (channel: %s)\n", manifest.Type, manifest.Profile, channel)
		fmt.Fprintf(cmd.OutOrStdout(), "Platform version: %s\n\n", gitopsManifest.PlatformVersion)
	}

	ctx := cmd.Context()

	sshKey := stringFlag(cmd, "ssh-key").Value
	sshPool := fwssh.NewPool(30*time.Second, sshKey)
	defer sshPool.Close()
	sshPool.LimitPerHost(doctorSSHPerHost)
	var inspectArtifact func(context.Context, inventory.Host, string) (detect.NativeArtifactObservation, error)
	if inspect == nil {
		inspect = func(ctx context.Context, host inventory.Host, service string) (*detect.ServiceState, error) {
			return detect.NewDetector(sshPool, host).Detect(ctx, service)
		}
		if evidence {
			inspectArtifact = func(ctx context.Context, host inventory.Host, service string) (detect.NativeArtifactObservation, error) {
				return detect.NewDetector(sshPool, host).ObserveNativeArtifact(ctx, service)
			}
		}
	}

	var results []serviceStatus
	var checks []doctorCheck
	type serviceCollection struct {
		name, mode, available string
		component             string
		hosts                 []string
		replies               []chan serviceReplicaStatus
	}
	var collections []serviceCollection

	collectStatus := func(name string, svc inventory.ServiceConfig) {
		if !svc.Enabled {
			return
		}

		hostNames := serviceHosts(svc)
		if len(hostNames) == 0 {
			return
		}

		deployName, resolveErr := resolveDeployName(name, svc)
		if resolveErr != nil {
			return
		}

		available := ""
		availableDigest := ""
		component := deployName
		var pinnedDependency *gitops.ExternalDependency
		if svcInfo, infoErr := gitopsManifest.GetServiceInfo(deployName); infoErr == nil {
			available = svcInfo.Version
			availableDigest = svcInfo.Digest
		} else if depName := provisioner.ExternalDependencyForService(deployName); depName != "" {
			if pinnedDependency = gitopsManifest.GetExternalDependency(depName); pinnedDependency != nil {
				available = pinnedDependency.ReleaseTag
				component = depName
			}
		}
		artifactPins := pins[component]

		replies := make([]chan serviceReplicaStatus, len(hostNames))
		for i, hostName := range hostNames {
			i, hostName := i, hostName
			replies[i] = make(chan serviceReplicaStatus, 1)
			probe := func(parent context.Context) serviceReplicaStatus {
				probeCtx, cancel := context.WithTimeout(parent, timeout)
				defer cancel()
				replica := serviceReplicaStatus{Host: hostName, Mode: svc.Mode, Status: "not installed"}
				if evidence {
					replica.ArtifactMatch = "unknown"
				}
				host, ok := manifest.GetHost(hostName)
				if !ok {
					replica.Status = "configuration error"
					replica.Error = "host is not declared in the manifest"
					return replica
				}

				state, detectErr := inspect(probeCtx, host, deployName)
				if detectErr != nil {
					replica.Status = "inspection failed"
					replica.Error = detectErr.Error()
					return replica
				}
				if state == nil || !state.Exists {
					return replica
				}

				replica.Deployed = state.Version
				replica.Mode = state.Mode
				replica.ArtifactDigest = dockerImageDigest(state.Metadata["image"])
				if evidence && state.Running {
					if state.Mode == "native" && inspectArtifact != nil {
						observed, artifactErr := inspectArtifact(probeCtx, host, deployName)
						if artifactErr == nil && observed.ExecutableSHA256 != "" {
							replica.NativeArtifact = &observed
						}
					}
					replica.ArtifactMatch = artifactMatch(replica, artifactPins)
				}
				if pinnedDependency != nil {
					return pinnedDependencyReplicaStatus(replica, state, pinnedDependency)
				}
				switch {
				case !state.Running:
					replica.Status = "not running"
				case available != "" && state.Version != available:
					replica.Status = "upgrade available"
				case state.Mode == "docker" && availableDigest != "" && replica.ArtifactDigest != availableDigest:
					replica.Status = "artifact drift"
					replica.Error = fmt.Sprintf("running digest %s, want %s", displayDigest(replica.ArtifactDigest), availableDigest)
				default:
					replica.Status = "up to date"
				}
				return replica
			}
			checks = append(checks, doctorCheck{name: name + "@" + hostName, run: func(ctx context.Context) doctorOutcome { replies[i] <- probe(ctx); return doctorOutcome{} }})
		}
		collections = append(collections, serviceCollection{name, svc.Mode, available, component, hostNames, replies})
	}

	// Collect from each service group in deterministic order.
	serviceNames := make([]string, 0, len(manifest.Services))
	for n := range manifest.Services {
		serviceNames = append(serviceNames, n)
	}
	sort.Strings(serviceNames)
	for _, n := range serviceNames {
		collectStatus(n, manifest.Services[n])
	}

	ifaceNames := make([]string, 0, len(manifest.Interfaces))
	for n := range manifest.Interfaces {
		ifaceNames = append(ifaceNames, n)
	}
	sort.Strings(ifaceNames)
	for _, n := range ifaceNames {
		collectStatus(n, manifest.Interfaces[n])
	}

	obsNames := make([]string, 0, len(manifest.Observability))
	for n := range manifest.Observability {
		obsNames = append(obsNames, n)
	}
	sort.Strings(obsNames)
	for _, n := range obsNames {
		collectStatus(n, manifest.Observability[n])
	}

	_, _ = runDoctorSections(ctx, io.Discard, []doctorSection{{checks: checks}}, doctorCheckWorkers, func(string, doctorOutcome) {})
	for _, collection := range collections {
		replicas := make([]serviceReplicaStatus, len(collection.replies))
		for i, reply := range collection.replies {
			select {
			case replicas[i] = <-reply:
			default:
				replicas[i] = serviceReplicaStatus{Host: collection.hosts[i], Status: "inspection incomplete", Error: "command cancelled before inspection completed"}
			}
		}
		result := summarizeServiceReplicas(collection.name, collection.mode, collection.available, replicas)
		if evidence {
			result.ArtifactComponent = collection.component
		}
		results = append(results, result)
	}
	resultErr := clusterStatusResult(ctx, results)

	if jsonOutput {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		value := any(results)
		if evidence {
			value = newReleaseEvidence(rc.Cluster, gitopsManifest, pins, results, started, time.Now().UTC())
		}
		if err := enc.Encode(value); err != nil {
			return err
		}
		return resultErr
	}

	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SERVICE\tRUNNING\tDEPLOYED\tAVAILABLE\tSTATUS")
	for _, r := range results {
		deployed := r.Deployed
		if deployed == "" {
			deployed = "unknown"
		}
		available := r.Available
		if available == "" {
			available = "-"
		}
		fmt.Fprintf(w, "%s\t%d/%d\t%s\t%s\t%s\n", r.Name, r.RunningReplicas, r.TotalReplicas, deployed, available, r.Status)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	printReplicaDiscrepancies(cmd, results)

	if ctx.Err() == nil {
		printStatusControlPlaneSection(cmd, rc)
	}
	return resultErr
}

// pinnedDependencyReplicaStatus classifies a replica of a managed dependency
// whose artifact the platform release pins (go-livepeer for the Livepeer
// gateway and signer). The installed artifact is the pinned one exactly when
// the host carries the go_service install sentinel of one of the release's
// artifacts for that dependency: the same identity the role's reinstall
// decision, and so `cluster diff`, compares. A host whose sentinels name
// another artifact runs a different binary and an upgrade is available; one
// with no sentinel is reported from its version label alone.
func pinnedDependencyReplicaStatus(replica serviceReplicaStatus, state *detect.ServiceState, dep *gitops.ExternalDependency) serviceReplicaStatus {
	want := map[string]bool{}
	for _, bin := range dep.Binaries {
		if bin.URL != "" && bin.Checksum != "" {
			want[detect.InstallIdentity(bin.Checksum, bin.URL)] = true
		}
	}
	matched, observed := false, false
	for _, sentinel := range strings.Split(state.Metadata[detect.InstallArtifactSentinelsKey], ",") {
		if sentinel = strings.TrimSpace(sentinel); sentinel == "" {
			continue
		}
		observed = true
		if want[sentinel] {
			matched = true
		}
	}
	if matched && replica.Deployed == "" {
		replica.Deployed = dep.ReleaseTag
	}
	switch {
	case !state.Running:
		replica.Status = "not running"
	case observed && !matched:
		replica.Status = "upgrade available"
		replica.Error = fmt.Sprintf("installed artifact is not the release's %s %s", dep.Name, dep.ReleaseTag)
	case matched:
		replica.Status = "up to date"
	case replica.Deployed != "" && dep.ReleaseTag != "" && replica.Deployed != dep.ReleaseTag:
		replica.Status = "upgrade available"
	case replica.Deployed == "":
		replica.Status = "unverified"
		replica.Error = "no install record or sentinel identifies the installed artifact; check `cluster diff`"
	default:
		replica.Status = "up to date"
	}
	return replica
}

func summarizeServiceReplicas(name, configuredMode, available string, replicas []serviceReplicaStatus) serviceStatus {
	result := serviceStatus{
		Name:          name,
		Available:     available,
		Mode:          configuredMode,
		TotalReplicas: len(replicas),
		Replicas:      replicas,
	}
	versions := map[string]struct{}{}
	modes := map[string]struct{}{}
	statusCounts := map[string]int{}
	for _, replica := range replicas {
		statusCounts[replica.Status]++
		if replica.Status == "up to date" || replica.Status == "upgrade available" || replica.Status == "artifact drift" || replica.Status == "unverified" {
			result.RunningReplicas++
		}
		if replica.Deployed != "" {
			versions[replica.Deployed] = struct{}{}
		}
		if replica.Mode != "" {
			modes[replica.Mode] = struct{}{}
		}
	}

	versionList := sortedStatusKeys(versions)
	switch len(versionList) {
	case 0:
		result.Deployed = ""
	case 1:
		result.Deployed = versionList[0]
	default:
		result.Deployed = "mixed (" + strings.Join(versionList, ", ") + ")"
	}
	modeList := sortedStatusKeys(modes)
	if len(modeList) == 1 {
		result.Mode = modeList[0]
	} else if len(modeList) > 1 {
		result.Mode = "mixed"
	}

	switch {
	case len(replicas) == 0:
		result.Status = "not configured"
	case statusCounts["configuration error"] > 0:
		result.Status = fmt.Sprintf("configuration error (%d/%d)", statusCounts["configuration error"], len(replicas))
	case statusCounts["inspection incomplete"] > 0:
		result.Status = fmt.Sprintf("inspection incomplete (%d/%d)", statusCounts["inspection incomplete"], len(replicas))
	case statusCounts["inspection failed"] > 0:
		result.Status = fmt.Sprintf("inspection failed (%d/%d)", statusCounts["inspection failed"], len(replicas))
	case statusCounts["not installed"] == len(replicas):
		result.Status = "not installed"
	case statusCounts["not installed"] > 0:
		result.Status = fmt.Sprintf("partially installed (%d/%d)", len(replicas)-statusCounts["not installed"], len(replicas))
	case statusCounts["not running"] == len(replicas):
		result.Status = "not running"
	case statusCounts["not running"] > 0:
		result.Status = fmt.Sprintf("partially running (%d/%d)", result.RunningReplicas, len(replicas))
	case len(versionList) > 1:
		result.Status = "mixed versions"
	case statusCounts["artifact drift"] > 0:
		result.Status = fmt.Sprintf("artifact drift (%d/%d)", statusCounts["artifact drift"], len(replicas))
	case statusCounts["upgrade available"] > 0:
		result.Status = "upgrade available"
	case statusCounts["unverified"] > 0:
		result.Status = fmt.Sprintf("unverified (%d/%d)", statusCounts["unverified"], len(replicas))
	default:
		result.Status = "up to date"
	}
	return result
}

func displayDigest(digest string) string {
	if digest == "" {
		return "unknown"
	}
	return digest
}

func sortedStatusKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for value := range values {
		keys = append(keys, value)
	}
	sort.Strings(keys)
	return keys
}

func printReplicaDiscrepancies(cmd *cobra.Command, results []serviceStatus) {
	printedHeader := false
	for _, result := range results {
		if result.Status == "up to date" || result.TotalReplicas <= 1 {
			continue
		}
		for _, replica := range result.Replicas {
			if replica.Status == "up to date" {
				continue
			}
			if !printedHeader {
				fmt.Fprintln(cmd.OutOrStdout(), "\nReplica discrepancies:")
				printedHeader = true
			}
			deployed := replica.Deployed
			if deployed == "" {
				deployed = "unknown"
			}
			detail := replica.Status
			if replica.Error != "" {
				detail += ": " + replica.Error
			}
			fmt.Fprintf(cmd.OutOrStdout(), "  %s@%s: %s (%s)\n", result.Name, replica.Host, deployed, detail)
		}
	}
}

// printStatusControlPlaneSection runs ControlPlaneReadiness without SOPS and
// renders the report. Without a service token the readiness checks return
// Checked=false unless endpoint resolution itself fails — in that case
// buildControlPlaneReport surfaces the failure as a warning and forces
// Checked=true so the policy gate cannot read silent failure as success.
func printStatusControlPlaneSection(cmd *cobra.Command, rc *resolvedCluster) {
	out := cmd.OutOrStdout()
	systemTenantID := contextSystemTenantID(rc)
	if systemTenantID == "" {
		return
	}
	manifest := rc.Manifest

	qmAddr, _ := resolveServiceGRPCAddr(manifest, "quartermaster", 19002) //nolint:errcheck // empty on miss is the intent

	// Route through buildControlPlaneReport so endpoint-resolution failures
	// surface as warnings instead of degrading silently to Checked=false.
	// Status has no service token, so ControlPlaneReadiness returns
	// Checked=false unless resolution itself fails — and that case still
	// produces a warning via endpointResolutionWarnings.
	report := buildControlPlaneReport(cmd.Context(), manifest, map[string]any{
		"system_tenant_id": systemTenantID,
	}, nil)

	fmt.Fprintln(out, "")
	ux.Subheading(out, "Control Plane:")
	fmt.Fprintf(out, "  system tenant:  %s\n", systemTenantID)
	if qmAddr != "" {
		fmt.Fprintf(out, "  quartermaster:  %s\n", qmAddr)
	}
	renderReadinessBlock(cmd, report, statusControlPlaneFallbacks())
}

// statusControlPlaneFallbacks returns the next-steps for an unverified
// control plane. The order is load-bearing — `cluster doctor --deep`
// must lead (see cluster_status_fallback_test.go).
func statusControlPlaneFallbacks() []ux.NextStep {
	return []ux.NextStep{
		{Cmd: "frameworks cluster doctor --deep", Why: "Run the authenticated doctor — decrypts SOPS and verifies default/official cluster, operator account, pricing."},
		{Cmd: "frameworks cluster provision", Why: "Re-run provisioning with SOPS access if the control plane needs reconciliation."},
		{Cmd: "frameworks admin clusters list", Why: "Any admin command that touches Quartermaster reads the service token and will succeed or fail explicitly."},
	}
}

// Incomplete inspection takes precedence over observed drift so automation never
// treats an unread host as a known stopped service.
func clusterStatusResult(ctx context.Context, results []serviceStatus) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return &ExitCodeError{Code: 130, Message: "cluster status interrupted"}
	}
	code := 0
	if ctx.Err() != nil {
		code = 2
	}
	for _, result := range results {
		if strings.HasPrefix(result.Status, "mixed") {
			code = max(code, 1)
		}
		for _, replica := range result.Replicas {
			switch replica.Status {
			case "up to date", "upgrade available":
			case "inspection failed", "inspection incomplete", "configuration error", "unverified":
				code = 2
			default:
				code = max(code, 1)
			}
		}
	}
	if code == 0 {
		return nil
	}
	return &ExitCodeError{Code: code, Message: "cluster status found unavailable or incomplete replicas"}
}
