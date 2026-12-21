package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	fwcredentials "frameworks/cli/internal/credentials"
	"frameworks/cli/internal/platformauth"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	fwssh "frameworks/cli/pkg/ssh"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	clusterNodesQuartermasterClientTimeout = 60 * time.Second
	clusterNodesFoghornClientTimeout       = 30 * time.Second
)

const defaultClusterNodeDrainDeadline = 4 * time.Hour

type edgeProbeAction string

const (
	edgeProbeActionDeploy       edgeProbeAction = "deploy"
	edgeProbeActionAlreadyAdded edgeProbeAction = "already-added"
)

func newClusterNodesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "nodes",
		Short: "Manage edge nodes in the active cluster",
		Long: `Manage edge nodes in the active cluster.

This is the lifecycle surface for operators who manage edge nodes in clusters
registered with the FrameWorks control plane. Platform contexts use service-token
control-plane access. BYO edge and hosted user contexts use Bridge workflows,
not direct node lifecycle changes.`,
	}
	cmd.AddCommand(newClusterNodesAddCmd())
	cmd.AddCommand(newClusterNodesListCmd())
	cmd.AddCommand(newClusterNodesModeCmd("drain", "draining", "Cordon a node and let existing sessions finish"))
	cmd.AddCommand(newClusterNodesModeCmd("resume", "normal", "Return a drained node to normal routing"))
	cmd.AddCommand(newClusterNodesFenceCmd("remove", "Gracefully take a node out of service"))
	cmd.AddCommand(newClusterNodesFenceCmd("evict", "Immediately fence a node out of service"))
	return cmd
}

func newClusterNodesAddCmd() *cobra.Command {
	var (
		clusterID         string
		nodeName          string
		sshTarget         string
		sshKey            string
		mode              string
		email             string
		version           string
		tokenTTL          string
		timeout           time.Duration
		hostBaselineFlags edgeHostBaselineFlags
		skipPreflight     bool
		skipProbe         bool
		forceReapply      bool
	)

	cmd := &cobra.Command{
		Use:   "add --ssh user@host",
		Short: "Add an edge node to the active cluster",
		Long: `Add an edge node to an existing cluster.

The command requires an existing cluster from --cluster-id or the active
context. It mints a short-lived enrollment token through Quartermaster, pipes
it into the existing edge deploy pipeline, and never prints the token.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctxCfg, err := loadActiveContextLax()
			if err != nil {
				return err
			}
			if guardErr := requireClusterLifecycleContext(ctxCfg); guardErr != nil {
				return guardErr
			}
			if clusterID == "" {
				clusterID = ctxCfg.ClusterID
				if clusterID != "" {
					ux.ContextNotice(cmd.OutOrStdout(), "cluster", clusterID)
				}
			}
			if strings.TrimSpace(clusterID) == "" {
				selectedCluster, selectErr := promptSelectCluster(cmd)
				if selectErr != nil {
					return selectErr
				}
				clusterID = selectedCluster.GetClusterId()
			}
			if strings.TrimSpace(sshTarget) == "" {
				return fmt.Errorf("--ssh is required for cluster node expansion")
			}
			if tokenTTL != "" {
				normalizedTTL, ttlErr := normalizeDuration(tokenTTL)
				if ttlErr != nil {
					return fmt.Errorf("--token-ttl: %w", ttlErr)
				}
				tokenTTL = normalizedTTL
			}

			versionExplicit := cmd.Flags().Changed("version")
			installVersion := version
			if !versionExplicit {
				resolvedVersion, versionErr := resolveClusterNodeInstallVersion(cmd, clusterID, version)
				if versionErr != nil {
					return versionErr
				}
				installVersion = resolvedVersion
			}

			probeAction := edgeProbeActionDeploy
			probeTargetVersion := ""
			if versionExplicit {
				probeTargetVersion = version
			}
			if !skipProbe {
				probedAction, probeErr := probeEdgeTarget(cmd, clusterID, sshTarget, sshKey, forceReapply, probeTargetVersion, installVersion)
				if probeErr != nil {
					return probeErr
				}
				probeAction = probedAction
			}
			if probeAction == edgeProbeActionAlreadyAdded {
				ux.PrintNextSteps(cmd.OutOrStdout(), []ux.NextStep{
					{Cmd: "frameworks cluster nodes list", Why: "Review the existing node registration and routing mode."},
					{Cmd: fmt.Sprintf("frameworks edge status --ssh %s", sshTarget), Why: "Check services directly on the node."},
				})
				return nil
			}

			ux.Heading(cmd.OutOrStdout(), fmt.Sprintf("Adding edge node to cluster %s", clusterID))
			cfg := deployConfig{
				clusterID: clusterID,
				nodeName:  nodeName,
				sshTarget: sshTarget,
				sshKey:    sshKey,
				mode:      mode,
				email:     email,
				// Nodes a platform operator adds are platform-managed hosts.
				configureHostBaseline: func(cfg *provisioner.EdgeProvisionConfig) error {
					return hostBaselineFlags.configure(cmd, cfg, provisioner.HostPolicyManaged)
				},
				skipPreflight:      skipPreflight,
				version:            installVersion,
				timeout:            timeout,
				enrollmentTokenTTL: tokenTTL,
			}

			var nodeID, domain, clusterSlug string
			token, tokenErr := createClusterNodeEnrollmentToken(cmd, clusterID, nodeName, tokenTTL)
			if tokenErr != nil {
				return tokenErr
			}
			cfg.enrollmentToken = token
			err = runEdgeDeploy(cmd.Context(), cmd, ctxCfg, cfg, &nodeID, &domain, &clusterSlug)
			renderEdgeDeployResult(cmd, edgeDeployResultFields{
				modeA:         true,
				bridgeCreated: false,
				nodeID:        nodeID,
				domain:        domain,
				clusterSlug:   clusterSlug,
				provisioned:   err == nil,
				failed:        err,
			})
			if err != nil {
				return err
			}
			ux.PrintNextSteps(cmd.OutOrStdout(), []ux.NextStep{
				{Cmd: "frameworks cluster nodes list", Why: "Review node registration and current routing mode."},
				{Cmd: fmt.Sprintf("frameworks edge status --ssh %s", sshTarget), Why: "Check services directly on the node."},
			})
			return nil
		},
	}

	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster to expand (defaults to active context cluster_id)")
	cmd.Flags().StringVar(&nodeName, "node-name", "", "preferred node name/id")
	cmd.Flags().StringVar(&sshTarget, "ssh", "", "SSH target (user@host)")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	cmd.Flags().StringVar(&mode, "mode", "native", "deployment mode: native or container ('docker' is a deprecated alias for container)")
	cmd.Flags().StringVar(&email, "email", "", "ACME email for TLS certificates")
	cmd.Flags().StringVar(&version, "version", "stable", "platform version for binary resolution")
	cmd.Flags().StringVar(&tokenTTL, "token-ttl", "5m", "short-lived enrollment token TTL")
	cmd.Flags().DurationVar(&timeout, "timeout", 3*time.Minute, "HTTPS verification timeout")
	hostBaselineFlags.register(cmd)
	cmd.Flags().BoolVar(&skipPreflight, "skip-preflight", false, "skip deploy preflight checks")
	cmd.Flags().BoolVar(&skipProbe, "skip-probe", false, "skip the existing-edge state probe")
	cmd.Flags().BoolVar(&forceReapply, "force-reapply", false, "allow deployment over an existing detected edge stack")
	return cmd
}

// clusterReleaseTargetClient is the narrow Quartermaster surface
// runResolveInstallVersion needs.
type clusterReleaseTargetClient interface {
	GetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.GetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error)
}

func resolveClusterNodeInstallVersion(cmd *cobra.Command, clusterID, fallbackVersion string) (string, error) {
	qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
	if err != nil {
		return "", err
	}
	defer cleanup()
	defer func() { _ = qm.Close() }()
	return runResolveInstallVersion(cmd.Context(), qm, ctxCfg, clusterID, fallbackVersion)
}

// runResolveInstallVersion picks the edge install version: the cluster's pinned
// target_version, else its channel, else the caller's fallback. A missing
// release target (NotFound or nil) is not an error — it falls back.
func runResolveInstallVersion(ctx context.Context, qm clusterReleaseTargetClient, ctxCfg fwcfg.Context, clusterID, fallbackVersion string) (string, error) {
	cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, 10*time.Second)
	defer cancel()
	resp, err := qm.GetClusterReleaseTarget(cctx, &quartermasterpb.GetClusterReleaseTargetRequest{ClusterId: clusterID})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return fallbackVersion, nil
		}
		return "", fmt.Errorf("load cluster release target: %w", err)
	}
	target := resp.GetTarget()
	if target == nil {
		return fallbackVersion, nil
	}
	if version := strings.TrimSpace(target.GetTargetVersion()); version != "" {
		return version, nil
	}
	if channel := strings.TrimSpace(target.GetChannel()); channel != "" {
		return channel, nil
	}
	return fallbackVersion, nil
}

// clusterEnrollmentTokenClient is the narrow Quartermaster surface
// runCreateClusterEnrollmentToken needs.
type clusterEnrollmentTokenClient interface {
	GetCluster(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error)
	CreateEnrollmentToken(ctx context.Context, req *quartermasterpb.CreateEnrollmentTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error)
}

func createClusterNodeEnrollmentToken(cmd *cobra.Command, clusterID, nodeName, tokenTTL string) (string, error) {
	qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
	if err != nil {
		return "", err
	}
	defer cleanup()
	defer func() { _ = qm.Close() }()
	return runCreateClusterEnrollmentToken(cmd.Context(), qm, ctxCfg, clusterID, nodeName, tokenTTL)
}

func runCreateClusterEnrollmentToken(ctx context.Context, qm clusterEnrollmentTokenClient, ctxCfg fwcfg.Context, clusterID, nodeName, tokenTTL string) (string, error) {
	tokenName := "cluster nodes add"
	if strings.TrimSpace(nodeName) != "" {
		tokenName = "cluster nodes add: " + strings.TrimSpace(nodeName)
	}
	req := &quartermasterpb.CreateEnrollmentTokenRequest{
		ClusterId: clusterID,
		Name:      &tokenName,
	}
	if strings.TrimSpace(tokenTTL) != "" {
		req.Ttl = &tokenTTL
	}
	cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, 15*time.Second)
	defer cancel()
	// Platform contexts mint with service auth, so the request must name the
	// token's tenant. Quartermaster returns a cluster's bootstrap Foghorn only
	// to its owner's token, or to any token if the cluster has no owner.
	if clusterNodesUseServiceAuth(ctxCfg) {
		cluster, err := qm.GetCluster(cctx, clusterID)
		if err != nil {
			return "", fmt.Errorf("resolve owner of cluster %s: %w", clusterID, err)
		}
		tenantID := firstNonEmpty(strings.TrimSpace(cluster.GetCluster().GetOwnerTenantId()), ctxCfg.SystemTenantID)
		if tenantID == "" {
			return "", fmt.Errorf("cluster %s has no owner and platform context %q has no system_tenant_id for enrollment token minting", clusterID, ctxCfg.Name)
		}
		req.TenantId = &tenantID
	}
	resp, err := qm.CreateEnrollmentToken(cctx, req)
	if err != nil {
		return "", err
	}
	token := resp.GetToken().GetToken()
	if token == "" {
		return "", fmt.Errorf("quartermaster returned an empty enrollment token")
	}
	return token, nil
}

func probeEdgeTarget(cmd *cobra.Command, clusterID, sshTarget, sshKey string, forceReapply bool, targetVersion, fallbackVersion string) (edgeProbeAction, error) {
	host := sshTargetToHost(sshTarget)
	pool := fwssh.NewPool(30*time.Second, sshKey)
	defer func() { _ = pool.Close() }()
	ep := provisioner.NewEdgeProvisioner(pool)
	state, err := ep.Detect(cmd.Context(), host)
	if err != nil {
		return edgeProbeActionDeploy, fmt.Errorf("probe existing edge state: %w", err)
	}
	envState, err := readRemoteEdgeEnv(cmd.Context(), ep, host)
	if err != nil {
		return edgeProbeActionDeploy, fmt.Errorf("probe existing edge environment: %w", err)
	}
	if (state == nil || !state.Exists) && envState.File == "" {
		ux.Result(cmd.OutOrStdout(), []ux.ResultField{{Key: "probe", OK: true, Detail: "clean edge target"}})
		return edgeProbeActionDeploy, nil
	}
	if envState.ClusterID != "" {
		if envState.ClusterID != clusterID {
			return edgeProbeActionDeploy, fmt.Errorf("target belongs to cluster %s, not %s; reclaim is intentionally not implicit", envState.ClusterID, clusterID)
		}
		if state == nil || !state.Exists {
			if !forceReapply {
				return edgeProbeActionDeploy, fmt.Errorf("target has cluster marker %s but no detectable edge stack; pass --force-reapply only after confirming ownership", envState.File)
			}
			ux.Result(cmd.OutOrStdout(), []ux.ResultField{{Key: "probe", OK: true, Detail: "same-cluster marker without detected stack, reapply forced"}})
			return edgeProbeActionDeploy, nil
		}
		if envState.NodeID == "" {
			if !forceReapply {
				return edgeProbeActionDeploy, fmt.Errorf("target has cluster marker %s but no node marker; pass --force-reapply only after confirming ownership", envState.File)
			}
			ux.Result(cmd.OutOrStdout(), []ux.ResultField{{Key: "probe", OK: true, Detail: "same-cluster marker without node marker, reapply forced"}})
			return edgeProbeActionDeploy, nil
		}
		if err := verifyExistingClusterNode(cmd, clusterID, envState.NodeID, targetVersion, fallbackVersion); err != nil {
			if !forceReapply {
				return edgeProbeActionDeploy, err
			}
			ux.Result(cmd.OutOrStdout(), []ux.ResultField{{Key: "probe", OK: true, Detail: "same-cluster marker not current, reapply forced"}})
			return edgeProbeActionDeploy, nil
		}
		detail := "same-cluster edge stack"
		if envState.NodeID != "" {
			detail = fmt.Sprintf("same-cluster edge stack node=%s", envState.NodeID)
		}
		ux.Result(cmd.OutOrStdout(), []ux.ResultField{{Key: "probe", OK: true, Detail: detail}})
		return edgeProbeActionAlreadyAdded, nil
	}
	if envState.HasFrameworksEnv() && !forceReapply {
		return edgeProbeActionDeploy, fmt.Errorf("target has Frameworks edge environment without cluster marker (%s); pass --force-reapply only after confirming ownership", envState.File)
	}
	if state == nil || !state.Exists {
		ux.Result(cmd.OutOrStdout(), []ux.ResultField{{Key: "probe", OK: true, Detail: "unmarked edge env found, reapply forced"}})
		return edgeProbeActionDeploy, nil
	}
	mode := state.Metadata["mode"]
	if mode == "" {
		mode = "unknown"
	}
	if !forceReapply {
		return edgeProbeActionDeploy, fmt.Errorf("target already has a Frameworks edge stack (%s) but no cluster marker; pass --force-reapply only after confirming ownership", mode)
	}
	ux.Result(cmd.OutOrStdout(), []ux.ResultField{{Key: "probe", OK: true, Detail: fmt.Sprintf("existing edge stack (%s), reapply forced", mode)}})
	return edgeProbeActionDeploy, nil
}

func verifyExistingClusterNode(cmd *cobra.Command, clusterID, nodeID, targetVersion, fallbackVersion string) error {
	qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	defer func() { _ = qm.Close() }()

	cctx, cancel := clusterNodesRPCContext(cmd.Context(), ctxCfg, 15*time.Second)
	resp, err := qm.ListNodes(cctx, clusterID, "edge", "", nil)
	cancel()
	if err != nil {
		return fmt.Errorf("verify existing node registration: %w", err)
	}
	var registered *quartermasterpb.InfrastructureNode
	for _, node := range resp.GetNodes() {
		if node == nil {
			continue
		}
		if node.GetNodeId() == nodeID || node.GetNodeName() == nodeID || node.GetId() == nodeID {
			registered = node
			break
		}
	}
	if registered == nil {
		return fmt.Errorf("target has same-cluster marker node=%s but Quartermaster has no active edge node registration; pass --force-reapply only after confirming ownership", nodeID)
	}
	if registered.GetStatus() != "" && registered.GetStatus() != "active" {
		return fmt.Errorf("target node %s is registered with status=%s; re-add is not treated as current", nodeID, registered.GetStatus())
	}

	fh, fhCtxCfg, fhCleanup, err := clusterNodesFoghornClientFor(cmd, firstNonEmpty(registered.GetClusterId(), clusterID))
	if err != nil {
		return fmt.Errorf("verify existing node health: %w", err)
	}
	defer fhCleanup()
	defer func() { _ = fh.Close() }()
	hctx, hcancel := clusterNodesRPCContext(cmd.Context(), fhCtxCfg, 5*time.Second)
	health, _, err := fh.GetNodeHealth(hctx, &foghorncontrolpb.GetNodeHealthRequest{NodeId: registered.GetNodeId()})
	hcancel()
	if err != nil {
		return fmt.Errorf("same-cluster node %s is registered but not reporting health through Foghorn: %w", registered.GetNodeId(), err)
	}
	if desired, err := desiredEdgeComponentVersionsForExistingNode(cmd.Context(), qm, ctxCfg, clusterID, targetVersion, fallbackVersion); err != nil {
		return err
	} else if len(desired) > 0 {
		reported := map[string]string{}
		for _, component := range health.GetComponentVersions() {
			if component != nil && strings.TrimSpace(component.GetComponent()) != "" {
				reported[component.GetComponent()] = strings.TrimSpace(component.GetVersion())
			}
		}
		var stale []string
		for component, target := range desired {
			if component == "config_schema" {
				continue
			}
			if target == "" {
				continue
			}
			current := reported[component]
			if current == "" || current != target {
				stale = append(stale, fmt.Sprintf("%s current=%s target=%s", component, firstNonEmpty(current, "unknown"), target))
			}
		}
		if len(stale) > 0 {
			sort.Strings(stale)
			return fmt.Errorf("same-cluster node %s is stale (%s); re-run with --force-reapply or use the release updater", registered.GetNodeId(), strings.Join(stale, ", "))
		}
	}
	ux.Result(cmd.OutOrStdout(), []ux.ResultField{{
		Key:    "probe",
		OK:     true,
		Detail: fmt.Sprintf("same-cluster registered node=%s mode=%s streams=%d", registered.GetNodeId(), health.GetOperationalMode(), health.GetActiveStreams()),
	}})
	return nil
}

func desiredEdgeComponentVersionsForExistingNode(ctx context.Context, qm *qmclient.GRPCClient, ctxCfg fwcfg.Context, clusterID, targetVersion, fallbackVersion string) (map[string]string, error) {
	if strings.TrimSpace(targetVersion) != "" {
		return desiredEdgeComponentVersions(targetVersion)
	}
	cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, 10*time.Second)
	defer cancel()
	targetResp, err := qm.GetClusterReleaseTarget(cctx, &quartermasterpb.GetClusterReleaseTargetRequest{ClusterId: clusterID})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			if strings.TrimSpace(fallbackVersion) != "" {
				return desiredEdgeComponentVersions(fallbackVersion)
			}
			return nil, nil
		}
		return nil, fmt.Errorf("load cluster release target: %w", err)
	}
	if targetResp.GetTarget() == nil {
		if strings.TrimSpace(fallbackVersion) != "" {
			return desiredEdgeComponentVersions(fallbackVersion)
		}
		return nil, nil
	}
	target := targetResp.GetTarget()
	releaseReq := &quartermasterpb.ListEdgeReleasesRequest{
		Channel: strings.TrimSpace(target.GetChannel()),
		Version: strings.TrimSpace(target.GetTargetVersion()),
	}
	cctx, cancel = clusterNodesRPCContext(ctx, ctxCfg, 10*time.Second)
	defer cancel()
	releases, err := qm.ListEdgeReleases(cctx, releaseReq)
	if err != nil {
		return nil, fmt.Errorf("load edge release: %w", err)
	}
	if len(releases.GetReleases()) == 0 {
		return nil, fmt.Errorf("cluster release target %s:%s has no published release", releaseReq.GetChannel(), releaseReq.GetVersion())
	}
	return desiredEdgeComponentVersionsFromJSON(releases.GetReleases()[0].GetComponentsJson())
}

func desiredEdgeComponentVersions(targetVersion string) (map[string]string, error) {
	if strings.TrimSpace(targetVersion) == "" {
		return nil, nil
	}
	channel, resolved := gitops.ResolveVersion(targetVersion)
	fetcher, err := gitops.NewFetcher(gitops.FetchOptions{})
	if err != nil {
		return nil, fmt.Errorf("resolve target release: %w", err)
	}
	manifest, err := fetcher.Fetch(channel, resolved)
	if err != nil {
		return nil, fmt.Errorf("fetch target release %s/%s: %w", channel, resolved, err)
	}
	desired := map[string]string{}
	if info, err := manifest.GetServiceInfo("helmsman"); err == nil {
		desired["helmsman"] = strings.TrimSpace(info.Version)
	}
	if dep := manifest.GetExternalDependency("mistserver"); dep != nil {
		desired["mist"] = firstNonEmpty(strings.TrimSpace(dep.ReleaseTag), strings.TrimSpace(dep.Digest), strings.TrimSpace(dep.ReleaseURL), strings.TrimSpace(dep.Image))
	}
	if dep := manifest.GetExternalDependency("caddy"); dep != nil {
		desired["caddy"] = firstNonEmpty(strings.TrimSpace(dep.ReleaseTag), strings.TrimSpace(dep.Digest), strings.TrimSpace(dep.ReleaseURL), strings.TrimSpace(dep.Image))
	}
	if desired["caddy"] == "" {
		if infra := manifest.GetInfrastructure("caddy"); infra != nil {
			desired["caddy"] = strings.TrimSpace(infra.Version)
		}
	}
	if desired["caddy"] == "" {
		if info, err := manifest.GetServiceInfo("caddy"); err == nil {
			desired["caddy"] = strings.TrimSpace(info.Version)
		}
	}
	return desired, nil
}

func desiredEdgeComponentVersionsFromJSON(raw string) (map[string]string, error) {
	var components map[string]struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(raw), &components); err != nil {
		return nil, fmt.Errorf("parse target release components: %w", err)
	}
	desired := make(map[string]string, len(components))
	for component, spec := range components {
		if component == "config_schema" {
			continue
		}
		desired[component] = strings.TrimSpace(spec.Version)
	}
	return desired, nil
}

type remoteEdgeEnv struct {
	File       string
	ClusterID  string
	NodeID     string
	DeployMode string
	Domain     string
	Foghorn    string
}

func (s remoteEdgeEnv) HasFrameworksEnv() bool {
	return s.File != "" || s.NodeID != "" || s.DeployMode != "" || s.Domain != "" || s.Foghorn != ""
}

func readRemoteEdgeEnv(ctx context.Context, ep *provisioner.EdgeProvisioner, host inventory.Host) (remoteEdgeEnv, error) {
	command := `found=0
for f in /opt/frameworks/edge/.edge.env /etc/frameworks/helmsman.env /usr/local/etc/frameworks/helmsman.env "$HOME/.config/frameworks/helmsman.env"; do
  if [ -r "$f" ]; then
    echo "__FRAMEWORKS_ENV_FILE=$f"
    grep -E '^(CLUSTER_ID|NODE_ID|DEPLOY_MODE|EDGE_DOMAIN|FOGHORN_CONTROL_ADDR)=' "$f" || true
    found=1
    break
  fi
done
if [ "$found" = 0 ]; then echo "__FRAMEWORKS_ENV_FILE="; fi`
	result, err := ep.RunCommand(ctx, host, command)
	if err != nil {
		return remoteEdgeEnv{}, err
	}
	return parseRemoteEdgeEnvOutput(result.Stdout), nil
}

// parseRemoteEdgeEnvOutput folds the discovery script's key=value lines into a
// remoteEdgeEnv. Pure; non-matching lines are ignored.
func parseRemoteEdgeEnvOutput(stdout string) remoteEdgeEnv {
	out := remoteEdgeEnv{}
	for _, line := range strings.Split(stdout, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "__FRAMEWORKS_ENV_FILE":
			out.File = strings.TrimSpace(value)
		case "CLUSTER_ID":
			out.ClusterID = strings.TrimSpace(value)
		case "NODE_ID":
			out.NodeID = strings.TrimSpace(value)
		case "DEPLOY_MODE":
			out.DeployMode = strings.TrimSpace(value)
		case "EDGE_DOMAIN":
			out.Domain = strings.TrimSpace(value)
		case "FOGHORN_CONTROL_ADDR":
			out.Foghorn = strings.TrimSpace(value)
		}
	}
	return out
}

func promptSelectCluster(cmd *cobra.Command) (*quartermasterpb.InfrastructureCluster, error) {
	if !isatty.IsTerminal(os.Stdin.Fd()) {
		return nil, fmt.Errorf("--cluster-id is required when interactive cluster selection is unavailable")
	}
	qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	defer func() { _ = qm.Close() }()
	cctx, cancel := clusterNodesRPCContext(cmd.Context(), ctxCfg, 15*time.Second)
	defer cancel()
	resp, err := qm.ListClusters(cctx, nil)
	if err != nil {
		return nil, err
	}
	clusters := resp.GetClusters()
	if len(clusters) == 0 {
		return nil, fmt.Errorf("no clusters available to the active context")
	}
	sort.SliceStable(clusters, func(i, j int) bool {
		return clusterDisplayName(clusters[i]) < clusterDisplayName(clusters[j])
	})
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Select cluster:")
	for i, cluster := range clusters {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  %d. %s\n", i+1, clusterDisplayName(cluster))
	}
	_, _ = fmt.Fprint(cmd.OutOrStdout(), "> ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read selection: %w", err)
	}
	idx, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || idx < 1 || idx > len(clusters) {
		return nil, fmt.Errorf("invalid cluster selection")
	}
	selected := clusters[idx-1]
	ux.ContextNotice(cmd.OutOrStdout(), "cluster", selected.GetClusterId())
	return selected, nil
}

func clusterDisplayName(cluster *quartermasterpb.InfrastructureCluster) string {
	if cluster == nil {
		return ""
	}
	name := cluster.GetClusterName()
	if name == "" || name == cluster.GetClusterId() {
		name = cluster.GetClusterId()
	} else {
		name = fmt.Sprintf("%s (%s)", name, cluster.GetClusterId())
	}
	tags := []string{}
	if cluster.GetClusterType() != "" {
		tags = append(tags, cluster.GetClusterType())
	}
	if cluster.GetDeploymentModel() != "" {
		tags = append(tags, cluster.GetDeploymentModel())
	}
	if cluster.GetIsPlatformOfficial() {
		tags = append(tags, "platform-official")
	}
	if len(tags) == 0 {
		return name
	}
	return fmt.Sprintf("%s [%s]", name, strings.Join(tags, ", "))
}

func newClusterNodesListCmd() *cobra.Command {
	var clusterID string
	var nodeType string
	var region string
	var withHealth bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List nodes in the active cluster",
		RunE: func(cmd *cobra.Command, args []string) error {
			active, err := loadActiveContextLax()
			if err != nil {
				return err
			}
			if guardErr := requireClusterLifecycleContext(active); guardErr != nil {
				return guardErr
			}
			qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			clusterID, err = resolveClusterIDForLifecycle(cmd, ctxCfg, clusterID)
			if err != nil {
				return err
			}
			var loadHealth clusterNodesHealthLoader
			if withHealth {
				loadHealth = func(nodes []*quartermasterpb.InfrastructureNode) map[string]*foghorncontrolpb.GetNodeHealthResponse {
					return loadNodeHealth(cmd, nodes)
				}
			}
			return runClusterNodesList(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg, clusterID, nodeType, region, output == "json", loadHealth)
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "filter by cluster ID (defaults to active context cluster_id)")
	cmd.Flags().StringVar(&nodeType, "type", "edge", "filter by node type")
	cmd.Flags().StringVar(&region, "region", "", "filter by region")
	cmd.Flags().BoolVar(&withHealth, "health", true, "include Foghorn health/mode data when foghorn_grpc_addr is configured")
	return cmd
}

// clusterNodesListQM is the narrow Quartermaster surface runClusterNodesList needs.
type clusterNodesListQM interface {
	ListNodes(ctx context.Context, clusterID, nodeType, region string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error)
}

// clusterNodesHealthLoader resolves per-node Foghorn health for the nodes the
// list RPC returned. It is nil when --health is off and is invoked only on the
// text path, after the JSON short-circuit.
type clusterNodesHealthLoader func(nodes []*quartermasterpb.InfrastructureNode) map[string]*foghorncontrolpb.GetNodeHealthResponse

// runClusterNodesList lists cluster nodes and renders them. JSON output dumps
// the raw response; text output joins each node with optional Foghorn health
// (mode/streams/component versions) when loadHealth is non-nil.
func runClusterNodesList(ctx context.Context, w io.Writer, qm clusterNodesListQM, ctxCfg fwcfg.Context, clusterID, nodeType, region string, outputJSON bool, loadHealth clusterNodesHealthLoader) error {
	cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, 15*time.Second)
	defer cancel()
	resp, err := qm.ListNodes(cctx, clusterID, nodeType, region, nil)
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}

	var health map[string]*foghorncontrolpb.GetNodeHealthResponse
	if loadHealth != nil {
		health = loadHealth(resp.GetNodes())
	}

	ux.Heading(w, fmt.Sprintf("Cluster nodes (%d)", len(resp.GetNodes())))
	for _, n := range resp.GetNodes() {
		mode := "-"
		streams := "-"
		if h := health[n.GetNodeId()]; h != nil {
			mode = h.GetOperationalMode()
			streams = fmt.Sprintf("%d", h.GetActiveStreams())
		}
		versions := "-"
		if h := health[n.GetNodeId()]; h != nil {
			versions = nodeComponentVersions(h.GetComponentVersions())
		}
		lastSeen := "-"
		if n.GetLastHeartbeat() != nil {
			lastSeen = n.GetLastHeartbeat().AsTime().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(w, " - %s node=%s type=%s cluster=%s mode=%s streams=%s versions=%s last_seen=%s\n",
			n.GetNodeName(), n.GetNodeId(), n.GetNodeType(), n.GetClusterId(), mode, streams, versions, lastSeen)
	}
	return nil
}

func loadNodeHealth(cmd *cobra.Command, nodes []*quartermasterpb.InfrastructureNode) map[string]*foghorncontrolpb.GetNodeHealthResponse {
	ctxCfg, resolver, cleanup, err := clusterLifecycleAccess(cmd)
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: health unavailable: %v\n", err)
		return nil
	}
	defer cleanup()
	healthByID, dialErrs, _ := collectNodeHealth(cmd.Context(), ctxCfg, nodes, foghornNodeHealthDialer(resolver, ctxCfg))
	for _, dialErr := range dialErrs {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: health unavailable: %v\n", dialErr)
	}
	return healthByID
}

// nodeHealthClient is the Foghorn surface node health reads need.
type nodeHealthClient interface {
	GetNodeHealth(ctx context.Context, req *foghorncontrolpb.GetNodeHealthRequest) (*foghorncontrolpb.GetNodeHealthResponse, metadata.MD, error)
}

// nodeHealthDialer opens a health client on the Foghorn serving clusterID.
type nodeHealthDialer func(ctx context.Context, clusterID string) (nodeHealthClient, func(), error)

func foghornNodeHealthDialer(resolver *controlplane.Resolver, ctxCfg fwcfg.Context) nodeHealthDialer {
	return func(ctx context.Context, clusterID string) (nodeHealthClient, func(), error) {
		fh, err := clusterNodesFoghornClient(ctx, resolver, ctxCfg, clusterID)
		if err != nil {
			return nil, nil, err
		}
		return fh, func() { _ = fh.Close() }, nil
	}
}

// collectNodeHealth reads each node's health from the Foghorn serving the
// node's own cluster, dialing each cluster's Foghorn once. It returns the
// health by node ID, one error per cluster whose Foghorn could not be dialed,
// and, for every node without health, the reason it has none.
func collectNodeHealth(ctx context.Context, ctxCfg fwcfg.Context, nodes []*quartermasterpb.InfrastructureNode, dial nodeHealthDialer) (map[string]*foghorncontrolpb.GetNodeHealthResponse, []error, map[string]string) {
	healthByID := make(map[string]*foghorncontrolpb.GetNodeHealthResponse, len(nodes))
	missing := map[string]string{}
	var dialErrs []error

	var clusterOrder []string
	byCluster := map[string][]*quartermasterpb.InfrastructureNode{}
	for _, n := range nodes {
		if n == nil {
			continue
		}
		clusterID := strings.TrimSpace(n.GetClusterId())
		if _, seen := byCluster[clusterID]; !seen {
			clusterOrder = append(clusterOrder, clusterID)
		}
		byCluster[clusterID] = append(byCluster[clusterID], n)
	}
	for _, clusterID := range clusterOrder {
		group := byCluster[clusterID]
		client, closeClient, err := dial(ctx, clusterID)
		if err != nil {
			dialErr := fmt.Errorf("cluster %q: %w", clusterID, err)
			dialErrs = append(dialErrs, dialErr)
			for _, n := range group {
				missing[n.GetNodeId()] = dialErr.Error()
			}
			continue
		}
		for _, n := range group {
			cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, 5*time.Second)
			resp, _, rpcErr := client.GetNodeHealth(cctx, &foghorncontrolpb.GetNodeHealthRequest{NodeId: n.GetNodeId()})
			cancel()
			switch {
			case rpcErr != nil:
				missing[n.GetNodeId()] = fmt.Sprintf("GetNodeHealth: %v", rpcErr)
			case resp == nil:
				missing[n.GetNodeId()] = "GetNodeHealth returned no health"
			default:
				healthByID[n.GetNodeId()] = resp
			}
		}
		if closeClient != nil {
			closeClient()
		}
	}
	return healthByID, dialErrs, missing
}

func nodeComponentVersions(versions []*foghorncontrolpb.NodeComponentVersion) string {
	if len(versions) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(versions))
	for _, version := range versions {
		if version == nil || version.GetComponent() == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%s", version.GetComponent(), version.GetVersion()))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ",")
}

func resolveClusterNode(cmd *cobra.Command, clusterID, selector string) (*quartermasterpb.InfrastructureNode, string, error) {
	qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
	if err != nil {
		return nil, "", err
	}
	defer cleanup()
	defer func() { _ = qm.Close() }()

	if strings.TrimSpace(clusterID) == "" {
		clusterID, err = resolveClusterIDForLifecycle(cmd, ctxCfg, clusterID)
		if err != nil {
			return nil, "", err
		}
	}

	cctx, cancel := clusterNodesRPCContext(cmd.Context(), ctxCfg, 15*time.Second)
	defer cancel()
	selector = strings.TrimSpace(selector)
	if selector == "" {
		if !isatty.IsTerminal(os.Stdin.Fd()) {
			return nil, "", fmt.Errorf("--node is required when interactive selection is unavailable")
		}
		nodes, listErr := listClusterEdges(cctx, qm, clusterID)
		if listErr != nil {
			return nil, "", listErr
		}
		selected, selectErr := promptSelectNode(cmd, nodes)
		if selectErr != nil {
			return nil, "", selectErr
		}
		return selected, clusterID, nil
	}

	selected, err := findClusterNode(cctx, qm, clusterID, selector)
	if err != nil {
		return nil, "", err
	}
	return selected, clusterID, nil
}

// matchClusterNode resolves a node selector against a node list. A selector
// matches on node id, node name, or the registry row id; exactly one match is
// required — zero or multiple are errors (the multi-match error lists the
// candidates so the caller can disambiguate).
func matchClusterNode(nodes []*quartermasterpb.InfrastructureNode, selector, clusterID string) (*quartermasterpb.InfrastructureNode, error) {
	var matches []*quartermasterpb.InfrastructureNode
	for _, node := range nodes {
		if node == nil {
			continue
		}
		if selector == node.GetNodeId() || selector == node.GetNodeName() || selector == node.GetId() {
			matches = append(matches, node)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		names := make([]string, 0, len(matches))
		for _, node := range matches {
			names = append(names, nodeDisplayName(node))
		}
		sort.Strings(names)
		return nil, fmt.Errorf("node selector %q matched multiple nodes: %s", selector, strings.Join(names, ", "))
	}
	return nil, fmt.Errorf("node %q %w %s", selector, errClusterNodeNotFound, clusterID)
}

func resolveClusterIDForLifecycle(cmd *cobra.Command, ctxCfg fwcfg.Context, explicit string) (string, error) {
	if clusterID := strings.TrimSpace(explicit); clusterID != "" {
		return clusterID, nil
	}
	if clusterID := strings.TrimSpace(ctxCfg.ClusterID); clusterID != "" {
		ux.ContextNotice(cmd.OutOrStdout(), "cluster", clusterID)
		return clusterID, nil
	}
	selected, err := promptSelectCluster(cmd)
	if err != nil {
		return "", err
	}
	return selected.GetClusterId(), nil
}

func promptSelectNode(cmd *cobra.Command, nodes []*quartermasterpb.InfrastructureNode) (*quartermasterpb.InfrastructureNode, error) {
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no edge nodes found in the selected cluster")
	}
	sort.SliceStable(nodes, func(i, j int) bool {
		return nodeDisplayName(nodes[i]) < nodeDisplayName(nodes[j])
	})
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Select node:")
	for i, node := range nodes {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  %d. %s status=%s\n", i+1, nodeDisplayName(node), node.GetStatus())
	}
	_, _ = fmt.Fprint(cmd.OutOrStdout(), "> ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read selection: %w", err)
	}
	idx, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || idx < 1 || idx > len(nodes) {
		return nil, fmt.Errorf("invalid node selection")
	}
	return nodes[idx-1], nil
}

func nodeDisplayName(node *quartermasterpb.InfrastructureNode) string {
	if node == nil {
		return ""
	}
	if node.GetNodeName() != "" && node.GetNodeName() != node.GetNodeId() {
		return fmt.Sprintf("%s (%s)", node.GetNodeName(), node.GetNodeId())
	}
	return node.GetNodeId()
}

func newClusterNodesModeCmd(name, mode, short string) *cobra.Command {
	var clusterID string
	var nodeSelector string
	var nodeID string
	var yes bool
	cmd := &cobra.Command{
		Use:   name + " [node]",
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctxCfg, err := loadActiveContextLax()
			if err != nil {
				return err
			}
			if guardErr := requireClusterLifecycleContext(ctxCfg); guardErr != nil {
				return guardErr
			}
			if nodeSelector == "" {
				nodeSelector = nodeID
			}
			if nodeSelector == "" && len(args) > 0 {
				nodeSelector = args[0]
			}
			node, selectedClusterID, err := resolveClusterNode(cmd, clusterID, nodeSelector)
			if err != nil {
				return err
			}
			if refusal := refuseTerminalNodeMode(node, name); refusal != nil {
				return refusal
			}
			display := nodeDisplayName(node)
			if mode == "normal" && !promptConfirm(fmt.Sprintf("Return node %s to normal routing?", display), yes) {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Cancelled")
				return nil
			}
			return setClusterNodeMode(cmd, firstNonEmpty(node.GetClusterId(), selectedClusterID), node.GetNodeId(), mode)
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster to manage (defaults to active context cluster_id)")
	cmd.Flags().StringVar(&nodeSelector, "node", "", "node name or id")
	cmd.Flags().StringVar(&nodeID, "node-id", "", "node id (deprecated; use --node)")
	mustMarkDeprecatedFlag(cmd, "node-id", "use --node with a node name or id")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt")
	return cmd
}

func newClusterNodesFenceCmd(name, short string) *cobra.Command {
	var clusterID string
	var nodeSelector string
	var nodeID string
	var yes bool
	var wait time.Duration
	var uninstallSSH string
	var sshKey string
	cmd := &cobra.Command{
		Use:   name + " [node]",
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctxCfg, err := loadActiveContextLax()
			if err != nil {
				return err
			}
			if guardErr := requireClusterLifecycleContext(ctxCfg); guardErr != nil {
				return guardErr
			}
			if nodeSelector == "" {
				nodeSelector = nodeID
			}
			if nodeSelector == "" && len(args) > 0 {
				nodeSelector = args[0]
			}
			node, selectedClusterID, err := resolveClusterNode(cmd, clusterID, nodeSelector)
			if err != nil {
				return err
			}
			display := nodeDisplayName(node)
			if !promptConfirm(fmt.Sprintf("%s node %s? This fences routing and marks the registry status %s", commandVerbTitle(name), display, terminalNodeStatus(name)), yes) {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Cancelled")
				return nil
			}
			nodeClusterID := firstNonEmpty(node.GetClusterId(), selectedClusterID)
			fence := nodeFence{
				action: name, currentStatus: node.GetStatus(), wait: wait, poll: nodeDrainPollInterval,
				setMode: func(mode string) error {
					return setClusterNodeMode(cmd, nodeClusterID, node.GetNodeId(), mode)
				},
				health: func() (*foghorncontrolpb.GetNodeHealthResponse, error) {
					return readClusterNodeHealth(cmd, nodeClusterID, node.GetNodeId())
				},
				setStatus: func(next string) error {
					return updateQuartermasterNodeStatus(cmd, node.GetNodeId(), selectedClusterID, next)
				},
			}
			if err := fence.run(cmd.Context(), cmd.OutOrStdout()); err != nil {
				return err
			}
			if uninstallSSH != "" {
				return stopEdgeStack(cmd, uninstallSSH, sshKey)
			}
			ux.PrintNextSteps(cmd.OutOrStdout(), []ux.NextStep{
				{Cmd: "frameworks cluster nodes list", Why: "Confirm the node is fenced from routing."},
			})
			return nil
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster to manage (defaults to active context cluster_id)")
	cmd.Flags().StringVar(&nodeSelector, "node", "", "node name or id")
	cmd.Flags().StringVar(&nodeID, "node-id", "", "node id (deprecated; use --node)")
	mustMarkDeprecatedFlag(cmd, "node-id", "use --node with a node name or id")
	cmd.Flags().DurationVar(&wait, "wait", defaultClusterNodeDrainDeadline, "for remove: wait for active streams to reach zero before maintenance mode")
	cmd.Flags().StringVar(&uninstallSSH, "uninstall-ssh", "", "SSH target to stop local edge services after fencing")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path for --uninstall-ssh")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt")
	return cmd
}

// nodeModeClient is the narrow Foghorn-control surface runSetNodeMode needs.
type nodeModeClient interface {
	SetNodeMode(ctx context.Context, req *foghorncontrolpb.SetNodeModeRequest) (*foghorncontrolpb.SetNodeModeResponse, metadata.MD, error)
}

func setClusterNodeMode(cmd *cobra.Command, clusterID, nodeID, mode string) error {
	fh, ctxCfg, cleanup, err := clusterNodesFoghornClientFor(cmd, clusterID)
	if err != nil {
		return err
	}
	defer cleanup()
	defer func() { _ = fh.Close() }()
	return runSetNodeMode(cmd.Context(), cmd.OutOrStdout(), fh, ctxCfg, nodeID, mode)
}

func runSetNodeMode(ctx context.Context, w io.Writer, fh nodeModeClient, ctxCfg fwcfg.Context, nodeID, mode string) error {
	cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, 15*time.Second)
	defer cancel()
	resp, _, err := fh.SetNodeMode(cctx, &foghorncontrolpb.SetNodeModeRequest{
		NodeId: nodeID,
		Mode:   mode,
		SetBy:  "frameworks-cli",
	})
	if status.Code(err) == codes.NotFound || resp.GetStatus() == foghorncontrolpb.SetNodeModeStatus_SET_NODE_MODE_STATUS_NOT_FOUND {
		return errNodeNotConnected
	}
	if err != nil {
		return err
	}
	// "already in mode" is treated as success — the desired end-state holds.
	ok := resp.GetStatus() == foghorncontrolpb.SetNodeModeStatus_SET_NODE_MODE_STATUS_SUCCESS || resp.GetStatus() == foghorncontrolpb.SetNodeModeStatus_SET_NODE_MODE_STATUS_ALREADY_IN_MODE
	ux.Result(w, []ux.ResultField{{Key: "mode", OK: ok, Detail: fmt.Sprintf("%s: %s", resp.GetMode(), resp.GetMessage())}})
	if !ok {
		return fmt.Errorf("node %s was not set to %s: %s", nodeID, mode, resp.GetStatus())
	}
	return nil
}

func readClusterNodeHealth(cmd *cobra.Command, clusterID, nodeID string) (*foghorncontrolpb.GetNodeHealthResponse, error) {
	fh, ctxCfg, cleanup, err := clusterNodesFoghornClientFor(cmd, clusterID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	defer func() { _ = fh.Close() }()
	cctx, cancel := clusterNodesRPCContext(cmd.Context(), ctxCfg, 5*time.Second)
	defer cancel()
	resp, _, err := fh.GetNodeHealth(cctx, &foghorncontrolpb.GetNodeHealthRequest{NodeId: nodeID})
	if status.Code(err) == codes.NotFound {
		return nil, errNodeNotConnected
	}
	return resp, err
}

// nodeStatusClient is the narrow Quartermaster surface runUpdateNodeStatus needs.
type nodeStatusClient interface {
	UpdateNodeStatus(ctx context.Context, req *quartermasterpb.UpdateNodeStatusRequest) (*quartermasterpb.NodeResponse, error)
}

func updateQuartermasterNodeStatus(cmd *cobra.Command, nodeID, clusterID, statusValue string) error {
	qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	defer func() { _ = qm.Close() }()
	return runUpdateNodeStatus(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg, nodeID, clusterID, statusValue)
}

func runUpdateNodeStatus(ctx context.Context, w io.Writer, qm nodeStatusClient, ctxCfg fwcfg.Context, nodeID, clusterID, statusValue string) error {
	cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, 15*time.Second)
	defer cancel()
	resp, err := qm.UpdateNodeStatus(cctx, &quartermasterpb.UpdateNodeStatusRequest{
		NodeId:            nodeID,
		Status:            statusValue,
		ExpectedClusterId: &clusterID,
	})
	if err != nil {
		return err
	}
	// OK iff the registry now reflects the requested status.
	saved := resp.GetNode().GetStatus()
	ux.Result(w, []ux.ResultField{{
		Key:    "registry",
		OK:     saved == statusValue,
		Detail: fmt.Sprintf("%s status=%s", resp.GetNode().GetNodeId(), saved),
	}})
	if saved != statusValue {
		return fmt.Errorf("registry status of node %s is %q, want %q", nodeID, saved, statusValue)
	}
	return nil
}

func terminalNodeStatus(action string) string {
	if action == "evict" {
		return "evicted"
	}
	return "retired"
}

func stopEdgeStack(cmd *cobra.Command, sshTarget, sshKey string) error {
	ctx := cmd.Context()
	var failures []error
	succeeded := 0

	// Container mode: resolve the actual compose project (the CLI renders
	// docker-compose.edge.yml, Ansible renders docker-compose.yml under
	// /opt/frameworks/edge) and go through the sudo-aware docker runner —
	// a hardcoded file list would miss the Ansible layout entirely.
	if dir, compose := resolveEdgeComposeContext(ctx, "", sshTarget, sshKey); compose != "" {
		if _, errOut, runErr := runEdgeDocker(ctx, sshTarget, sshKey, []string{"compose", "-f", compose, "down"}, dir); runErr != nil {
			failures = append(failures, fmt.Errorf("docker compose -f %s down (in %s): %w: %s", compose, dir, runErr, strings.TrimSpace(errOut)))
		} else {
			succeeded++
		}
	}

	host := sshTargetToHost(sshTarget)
	pool := fwssh.NewPool(30*time.Second, sshKey)
	defer func() { _ = pool.Close() }()
	ep := provisioner.NewEdgeProvisioner(pool)
	nativeCommands := []string{
		"systemctl stop frameworks-caddy frameworks-helmsman frameworks-mistserver",
		"launchctl kill SIGTERM system/com.livepeer.frameworks.caddy",
		"launchctl kill SIGTERM system/com.livepeer.frameworks.helmsman",
		"launchctl kill SIGTERM system/com.livepeer.frameworks.mistserver",
	}
	for _, command := range nativeCommands {
		if _, runErr := ep.RunCommand(ctx, host, command); runErr != nil {
			failures = append(failures, fmt.Errorf("%s: %w", command, runErr))
			continue
		}
		succeeded++
	}
	if succeeded == 0 {
		return fmt.Errorf("stop edge stack over SSH: no stop command succeeded: %w", errors.Join(failures...))
	}
	ux.Result(cmd.OutOrStdout(), []ux.ResultField{{Key: "uninstall", OK: true, Detail: fmt.Sprintf("%d stop command(s) sent", succeeded)}})
	return nil
}

func activeClusterLifecycleContextWithAuth(ctx context.Context) (fwcfg.Context, error) {
	cfg, err := fwcfg.Load()
	if err != nil {
		return fwcfg.Context{}, err
	}
	rt := fwcfg.GetRuntimeOverrides()
	ctxCfg, err := fwcfg.ResolveActiveContext(rt, fwcfg.OSEnv{}, cfg)
	if err != nil {
		return fwcfg.Context{}, err
	}
	if guardErr := requireClusterLifecycleContext(ctxCfg); guardErr != nil {
		return fwcfg.Context{}, guardErr
	}

	if clusterNodesUseServiceAuth(ctxCfg) {
		token, tokenErr := platformauth.ResolveManifestServiceToken(ctx, ctxCfg, cfg)
		if tokenErr != nil {
			return fwcfg.Context{}, tokenErr
		}
		ctxCfg.Auth.ServiceToken = token
		ctxCfg.Auth.JWT = ""
		return ctxCfg, nil
	}

	jwt, err := fwcredentials.ResolveUserAuth(fwcfg.OSEnv{}, fwcredentials.DefaultStore())
	if err != nil {
		return fwcfg.Context{}, err
	}
	ctxCfg.Auth.JWT = jwt
	return ctxCfg, nil
}

// clusterNodesQMClient dials Quartermaster for a cluster lifecycle command,
// through the context and manifest clusterLifecycleAccess selects.
func clusterNodesQMClient(cmd *cobra.Command) (*qmclient.GRPCClient, fwcfg.Context, func(), error) {
	ctxCfg, resolver, cleanup, err := clusterLifecycleAccess(cmd)
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}
	ep, err := resolver.ResolveGRPC(cmd.Context(), "quartermaster")
	if err != nil {
		cleanup()
		return nil, fwcfg.Context{}, nil, err
	}
	qm, err := qmclient.NewGRPCClient(clusterNodesQuartermasterGRPCConfig(ep, ctxCfg))
	if err != nil {
		cleanup()
		return nil, fwcfg.Context{}, nil, fmt.Errorf("failed to connect to Quartermaster gRPC: %w", err)
	}
	return qm, ctxCfg, cleanup, nil
}

// doctorQuartermasterProbeTimeout bounds the doctor's reachability probe of
// Quartermaster. A refused or unresolvable address fails at once; this covers
// an address that accepts connections but never answers.
const doctorQuartermasterProbeTimeout = 5 * time.Second

// doctorQuartermasterClient resolves and dials Quartermaster for a doctor
// check and proves it answers before the check's first call. The client waits
// for a ready connection on every call, so without the probe an address
// nothing serves holds the check until its RPC deadline and the check reports
// a bare "context deadline exceeded" without the address it tried.
func doctorQuartermasterClient(ctx context.Context, resolver *controlplane.Resolver, ctxCfg fwcfg.Context) (*qmclient.GRPCClient, error) {
	ep, err := resolver.ResolveGRPC(ctx, "quartermaster")
	if err != nil {
		return nil, fmt.Errorf("resolve quartermaster: %w", err)
	}
	qm, err := qmclient.NewGRPCClient(clusterNodesQuartermasterGRPCConfig(ep, ctxCfg))
	if err != nil {
		return nil, fmt.Errorf("connect Quartermaster gRPC at %s: %w", ep.Address, err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, doctorQuartermasterProbeTimeout)
	defer cancel()
	if err := qm.CheckHealth(probeCtx); err != nil {
		_ = qm.Close()
		return nil, fmt.Errorf("quartermaster at %s unreachable: %w", ep.Address, err)
	}
	return qm, nil
}

func clusterNodesQuartermasterGRPCConfig(ep controlplane.Endpoint, ctxCfg fwcfg.Context) qmclient.GRPCConfig {
	return qmclient.GRPCConfig{
		GRPCAddr:      ep.Address,
		Timeout:       clusterNodesQuartermasterClientTimeout,
		Logger:        logging.NewLogger(),
		ServiceToken:  ctxCfg.Auth.ServiceToken,
		AllowInsecure: ep.AllowInsecure,
		CACertFile:    ep.CACertFile,
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
	}
}

// clusterNodesFoghornClientFor dials the Foghorn that serves clusterID, through
// the context and manifest clusterLifecycleAccess selects.
func clusterNodesFoghornClientFor(cmd *cobra.Command, clusterID string) (*fhclient.GRPCClient, fwcfg.Context, func(), error) {
	ctxCfg, resolver, cleanup, err := clusterLifecycleAccess(cmd)
	if err != nil {
		return nil, fwcfg.Context{}, nil, err
	}
	fh, err := clusterNodesFoghornClient(cmd.Context(), resolver, ctxCfg, clusterID)
	if err != nil {
		cleanup()
		return nil, fwcfg.Context{}, nil, err
	}
	return fh, ctxCfg, cleanup, nil
}

// clusterNodesFoghornClient dials, through resolver, the manifest Foghorn
// entry serving clusterID. Per-cell manifests deploy one Foghorn per media
// cluster (foghorn-eu, foghorn-us); a node's health, mode and streams live
// only in its own cluster's Foghorn. The caller closes the resolver.
func clusterNodesFoghornClient(ctx context.Context, resolver *controlplane.Resolver, ctxCfg fwcfg.Context, clusterID string) (*fhclient.GRPCClient, error) {
	ep, entry, err := clusterNodesFoghornEndpoint(ctx, resolver, clusterID)
	if err != nil {
		manifest, manifestErr := resolver.Manifest(ctx)
		if manifestErr != nil || manifest == nil || strings.TrimSpace(clusterID) == "" {
			return nil, err
		}
		// A tenant-private cluster is a resource served by a control cell,
		// rather than another statically provisioned Foghorn deployment.
		qmEndpoint, lookupErr := resolver.ResolveGRPC(ctx, "quartermaster")
		if lookupErr != nil {
			return nil, fmt.Errorf("resolve controller for cluster %q: %w", clusterID, lookupErr)
		}
		qm, lookupErr := qmclient.NewGRPCClient(clusterNodesQuartermasterGRPCConfig(qmEndpoint, ctxCfg))
		if lookupErr != nil {
			return nil, fmt.Errorf("connect to cluster controller inventory: %w", lookupErr)
		}
		defer func() { _ = qm.Close() }()
		lookupCtx, cancel := clusterNodesRPCContext(ctx, ctxCfg, 5*time.Second)
		defer cancel()
		owner, lookupErr := qm.GetCluster(lookupCtx, clusterID)
		if lookupErr != nil {
			return nil, fmt.Errorf("read controller for cluster %q: %w", clusterID, lookupErr)
		}
		cluster := owner.GetCluster()
		cell := strings.TrimSpace(cluster.GetControlCellId())
		if cluster.GetClusterId() != clusterID || cell == "" || cell == clusterID {
			return nil, fmt.Errorf("cluster %q has no resolvable assigned controller: %w", clusterID, err)
		}
		ep, entry, err = clusterNodesFoghornEndpoint(ctx, resolver, cell)
		if err != nil {
			return nil, fmt.Errorf("resolve cluster %q assigned controller %q: %w", clusterID, cell, err)
		}
	}
	fh, err := fhclient.NewGRPCClient(clusterNodesFoghornGRPCConfig(ep, ctxCfg))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Foghorn gRPC (%s): %w", foghornEntryLabel(entry), err)
	}
	return fh, nil
}

// clusterNodesFoghornEndpoint resolves the endpoint of the Foghorn entry
// serving clusterID and returns that entry's name ("" for a local-access
// context, whose single saved Foghorn endpoint serves every cluster).
func clusterNodesFoghornEndpoint(ctx context.Context, resolver *controlplane.Resolver, clusterID string) (controlplane.Endpoint, string, error) {
	manifest, err := resolver.Manifest(ctx)
	if err != nil {
		return controlplane.Endpoint{}, "", err
	}
	entry, err := foghornEntryForCluster(manifest, clusterID)
	if err != nil {
		return controlplane.Endpoint{}, "", err
	}
	ep, err := resolver.ResolveGRPCEntry(ctx, "foghorn", entry)
	if err != nil {
		return controlplane.Endpoint{}, entry, fmt.Errorf("resolve %s: %w", foghornEntryLabel(entry), err)
	}
	return ep, entry, nil
}

// foghornEntryForCluster names the enabled manifest Foghorn entry serving
// clusterID, with the placement provision renders by (serviceConfigForDeploy).
// A nil manifest (local access) returns "". Without a cluster ID only a
// manifest with exactly one enabled Foghorn entry resolves.
func foghornEntryForCluster(manifest *inventory.Manifest, clusterID string) (string, error) {
	if manifest == nil {
		return "", nil
	}
	var entries []string
	for name, svc := range manifest.Services {
		if svc.Enabled && serviceDeployMatches(name, svc, "foghorn") {
			entries = append(entries, name)
		}
	}
	sort.Strings(entries)
	if len(entries) == 0 {
		return "", fmt.Errorf("the manifest enables no Foghorn service")
	}
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		if len(entries) == 1 {
			return entries[0], nil
		}
		return "", fmt.Errorf("no cluster ID to choose among Foghorn entries %s", strings.Join(entries, ", "))
	}
	name, svc, ok := serviceConfigForDeploy(manifest.Services, "foghorn", clusterID, "")
	if !ok || !svc.Enabled {
		return "", fmt.Errorf("no enabled manifest Foghorn entry serves cluster %q (entries: %s)", clusterID, strings.Join(entries, ", "))
	}
	return name, nil
}

func clusterNodesFoghornGRPCConfig(ep controlplane.Endpoint, ctxCfg fwcfg.Context) fhclient.GRPCConfig {
	return fhclient.GRPCConfig{
		GRPCAddr:      ep.Address,
		Timeout:       clusterNodesFoghornClientTimeout,
		Logger:        logging.NewLogger(),
		ServiceToken:  ctxCfg.Auth.ServiceToken,
		UseTLS:        !ep.AllowInsecure,
		CACertFile:    ep.CACertFile,
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
		AllowInsecure: ep.AllowInsecure,
	}
}

func clusterNodesRPCContext(parent context.Context, ctxCfg fwcfg.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithTimeout(parent, timeout)
	if !clusterNodesUseServiceAuth(ctxCfg) && ctxCfg.Auth.JWT != "" {
		cctx = context.WithValue(cctx, ctxkeys.KeyJWTToken, ctxCfg.Auth.JWT)
	}
	return cctx, cancel
}

func clusterNodesUseServiceAuth(ctxCfg fwcfg.Context) bool {
	return ctxCfg.Persona == fwcfg.PersonaPlatform
}

func requireClusterLifecycleContext(ctxCfg fwcfg.Context) error {
	switch ctxCfg.Persona {
	case fwcfg.PersonaPlatform:
		return nil
	case fwcfg.PersonaSelfHosted:
		return fmt.Errorf("cluster nodes requires a platform context; selfhosted contexts deploy BYO edges through Bridge with 'frameworks edge deploy'")
	case fwcfg.PersonaUser, fwcfg.PersonaEdge:
		return fmt.Errorf("cluster nodes requires a platform context; user contexts can inspect account and cluster insights but cannot mutate node lifecycle")
	case "":
		return fmt.Errorf("cluster nodes requires an explicit platform context")
	default:
		return fmt.Errorf("cluster nodes does not support persona %q; use platform for provider operations", ctxCfg.Persona)
	}
}

func mustMarkDeprecatedFlag(cmd *cobra.Command, name, message string) {
	if err := cmd.Flags().MarkDeprecated(name, message); err != nil {
		panic(err)
	}
}

func commandVerbTitle(value string) string {
	if value == "" {
		return ""
	}
	return strings.ToUpper(value[:1]) + value[1:]
}

// manifestLifecycleContext is the platform lifecycle context for a manifest
// the active context did not supply. Endpoints resolve from that manifest and
// the service token comes from its env_files, so nothing the active context
// saved (endpoints, cluster scope, token) can point the command at another
// cluster.
func manifestLifecycleContext(rc *resolvedCluster) (fwcfg.Context, error) {
	if rc == nil || rc.Manifest == nil {
		return fwcfg.Context{}, fmt.Errorf("a resolved cluster manifest is required")
	}
	sharedEnv, err := rc.SharedEnv()
	if err != nil {
		return fwcfg.Context{}, fmt.Errorf("load manifest env_files: %w", err)
	}
	token := strings.TrimSpace(sharedEnv["SERVICE_TOKEN"])
	if token == "" {
		return fwcfg.Context{}, fmt.Errorf("SERVICE_TOKEN missing from manifest env_files (%s)", rc.ManifestPath)
	}
	ctxCfg := fwcfg.Context{
		Name:       "manifest-invocation",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeSSH,
		Endpoints:  fwcfg.DefaultEndpoints(),
	}
	if isDevProfile(rc.Manifest) {
		ctxCfg.AccessMode = fwcfg.AccessModeLocal
	}
	ctxCfg.Auth.ServiceToken = token
	return ctxCfg, nil
}

// lifecycleContextForResolved returns the lifecycle context a command working
// on rc authenticates with: the active context when it supplied rc for its own
// cluster, otherwise the manifest's own lifecycle context.
func lifecycleContextForResolved(ctx context.Context, rc *resolvedCluster) (fwcfg.Context, error) {
	if rc.manifestFromActiveContext() {
		return activeClusterLifecycleContextWithAuth(ctx)
	}
	return manifestLifecycleContext(rc)
}

// clusterManifestSelected reports whether flags or env select the manifest
// (--manifest, --gitops-dir, --github-repo, --cluster) rather than leaving it
// to the active context.
func clusterManifestSelected(cmd *cobra.Command) bool {
	for _, name := range []string{"manifest", "gitops-dir", "github-repo", "cluster"} {
		if stringFlag(cmd, name).Changed {
			return true
		}
	}
	return manifestSourceInEnv()
}

// clusterLifecycleAccess returns the context a cluster lifecycle command
// authenticates with and the resolver it dials the control plane through.
// Without a manifest selection it is the active context; with one, both follow
// the selected manifest. The caller runs the returned cleanup.
func clusterLifecycleAccess(cmd *cobra.Command) (fwcfg.Context, *controlplane.Resolver, func(), error) {
	if !clusterManifestSelected(cmd) {
		ctxCfg, err := activeClusterLifecycleContextWithAuth(cmd.Context())
		if err != nil {
			return fwcfg.Context{}, nil, nil, err
		}
		r := controlplane.NewResolver(ctxCfg)
		return ctxCfg, r, r.Close, nil
	}
	rc, err := resolveClusterManifest(cmd)
	if err != nil {
		return fwcfg.Context{}, nil, nil, err
	}
	release := func() {
		if rc.Cleanup != nil {
			rc.Cleanup()
		}
	}
	ctxCfg, err := lifecycleContextForResolved(cmd.Context(), rc)
	if err != nil {
		release()
		return fwcfg.Context{}, nil, nil, err
	}
	r := controlplane.NewResolverWithManifest(ctxCfg, rc.Manifest, rc.ManifestPath, rc.AgeKey)
	return ctxCfg, r, func() {
		r.Close()
		release()
	}, nil
}
