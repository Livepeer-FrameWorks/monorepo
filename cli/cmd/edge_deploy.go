package cmd

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	fwcredentials "frameworks/cli/internal/credentials"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/clients/bridge"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/provisioner"
	fwssh "frameworks/cli/pkg/ssh"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/spf13/cobra"
)

func newEdgeDeployCmd() *cobra.Command {
	var (
		clusterID         string
		clusterName       string
		controlClusterID  string
		nodeName          string
		enrollmentToken   string
		foghornAddr       string
		sshTarget         string
		sshKey            string
		mode              string
		email             string
		hostBaselineFlags edgeHostBaselineFlags
		skipPreflight     bool
		version           string
		onnxProfile       string
		timeout           time.Duration
		tokenTTL          string
		capabilities      []string
		bandwidthMbps     int
		maxTranscodes     int
		storageBytes      uint64
	)

	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Deploy an edge node in one command",
		Long: `Deploy an edge node end-to-end via Bridge.

Mode A — Logged-in tenant (requires 'frameworks login'):
  frameworks edge deploy --ssh ubuntu@edge-1 --email ops@example.com

  Bridge creates an edge cluster (if needed), issues an enrollment
  token, and the CLI runs the full provision pipeline. The operator
  never has to know cluster topology.

Mode B — Pre-existing token (no login needed):
  frameworks edge deploy --enrollment-token <token> --ssh ubuntu@edge-1

  The token IS the credential. Bridge resolves the cluster's Foghorn
  on the operator's behalf via bootstrapEdge.

--foghorn-addr is an explicit override for direct-Foghorn debugging.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			modeA := enrollmentToken == ""
			if bandwidthMbps < 0 {
				return fmt.Errorf("bandwidth_mbps must be non-negative")
			}
			if bandwidthMbps > 0 {
				if _, err := parseCapacityMbps(strconv.Itoa(bandwidthMbps)); err != nil {
					return fmt.Errorf("bandwidth_mbps: %w", err)
				}
			}

			if !modeA && cmd.Flags().Changed("bandwidth-mbps") {
				return fmt.Errorf("token-only deployment cannot set bandwidth; after enrollment run %s using an authenticated operator context", edgeCapacityFollowup("<node-id>", bandwidthMbps))
			}

			target := sshTarget
			if target == "" {
				target = "local"
			}
			heading := "Deploying edge node"
			if modeA {
				heading = "Deploying edge node (via Bridge — creates cluster + token)"
			}
			ux.Heading(out, fmt.Sprintf("%s on %s", heading, target))
			if spaceErr := checkLocalSpace(out); spaceErr != nil {
				return spaceErr
			}
			if strings.TrimSpace(tokenTTL) != "" {
				normalizedTTL, ttlErr := normalizeDuration(tokenTTL)
				if ttlErr != nil {
					return fmt.Errorf("--token-ttl: %w", ttlErr)
				}
				tokenTTL = normalizedTTL
			}

			var (
				err           error
				nodeID        string
				domain        string
				clusterSlug   string
				bridgeCreated bool
				provisioned   = false
			)

			deployCfg := deployConfig{
				clusterID:        clusterID,
				clusterName:      clusterName,
				controlClusterID: controlClusterID,
				nodeName:         nodeName,
				enrollmentToken:  enrollmentToken,
				foghornAddr:      foghornAddr,
				sshTarget:        sshTarget,
				sshKey:           sshKey,
				mode:             mode,
				modeExplicit:     cmd.Flags().Changed("mode"),
				email:            email,
				configureHostBaseline: func(cfg *provisioner.EdgeProvisionConfig) error {
					return hostBaselineFlags.configure(cmd, cfg, provisioner.HostPolicySelfhosted)
				},
				skipPreflight:      skipPreflight,
				version:            version,
				onnxProfile:        onnxProfile,
				timeout:            timeout,
				enrollmentTokenTTL: tokenTTL,
				capabilities:       capabilities,
				bandwidthMbps:      bandwidthMbps,
				capacitySet:        cmd.Flags().Changed("bandwidth-mbps"),
				maxTranscodes:      maxTranscodes,
				storageBytes:       storageBytes,
			}

			deployCfg.receipt = &edgeDeployReceipt{}
			if modeA {
				bridgeCreated, err = deployAutomatic(ctx, cmd, &deployCfg, &nodeID, &domain, &clusterSlug)
			} else {
				err = deployWithToken(ctx, cmd, deployCfg, &nodeID, &domain, &clusterSlug)
			}
			if err == nil {
				provisioned = true
			}

			renderEdgeDeployResult(cmd, edgeDeployResultFields{
				modeA:            modeA,
				bridgeCreated:    bridgeCreated,
				clusterID:        deployCfg.clusterID,
				enrollmentIssued: deployCfg.enrollmentToken != "",
				installed:        deployCfg.receipt.Installed,
				httpsVerified:    deployCfg.receipt.HTTPSVerified,
				nodeID:           nodeID,
				domain:           domain,
				clusterSlug:      clusterSlug,
				provisioned:      provisioned,
				failed:           err,
			})
			if err != nil {
				return err
			}
			sshSuffix := ""
			if strings.TrimSpace(sshTarget) != "" {
				sshSuffix = " --ssh " + sshTarget
			}
			ux.PrintNextSteps(out, []ux.NextStep{
				{Cmd: "frameworks edge status" + sshSuffix, Why: "Verify services are up and HTTPS is healthy."},
				{Cmd: "frameworks edge doctor", Why: "Run diagnostics and get adaptive remediation hints."},
			})
			return nil
		},
	}

	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster to deploy to (auto-detected if omitted)")
	cmd.Flags().StringVar(&clusterName, "cluster-name", "", "name for new edge cluster if one needs to be created")
	cmd.Flags().StringVar(&controlClusterID, "control-cluster-id", "", "explicit platform-official cluster/cell to control a newly-created edge cluster")
	cmd.Flags().StringVar(&nodeName, "node-name", "", "preferred node name/id for enrollment and DNS")
	cmd.Flags().StringVar(&enrollmentToken, "enrollment-token", "", "pre-existing enrollment token (skips login and cluster setup)")
	cmd.Flags().StringVar(&foghornAddr, "foghorn-addr", "", "explicit Foghorn gRPC override (debug only; normally Bridge resolves it)")
	cmd.Flags().StringVar(&sshTarget, "ssh", "", "SSH target (user@host) for remote deployment")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	cmd.Flags().StringVar(&mode, "mode", "container", "deployment mode: container (single edge image) or native; 'docker' is a deprecated alias for container. Local (no --ssh) deploys default to native unless --mode is passed explicitly")
	cmd.Flags().StringVar(&email, "email", "", "ACME email for TLS certificates")
	hostBaselineFlags.register(cmd)
	cmd.Flags().BoolVar(&skipPreflight, "skip-preflight", false, "skip preflight checks")
	cmd.Flags().StringVar(&version, "version", "", "platform version for binary resolution")
	cmd.Flags().StringVar(&onnxProfile, "onnx-profile", "auto", "MistServer ONNX profile: auto, cpu, coreml, cuda, tensorrt, or openvino")
	cmd.Flags().DurationVar(&timeout, "timeout", 3*time.Minute, "HTTPS verification timeout")
	cmd.Flags().StringVar(&tokenTTL, "token-ttl", "", "enrollment token TTL when --cluster-id mints a token")
	cmd.Flags().StringSliceVar(&capabilities, "capability", nil, "Edge capability to enable (repeatable: ingest, edge, storage, processing)")
	cmd.Flags().IntVar(&bandwidthMbps, "bandwidth-mbps", 0, "Operator-owned budget for both directions in decimal Mbit/s (logged-in deployment only)")
	cmd.Flags().IntVar(&maxTranscodes, "max-transcodes", 0, "Maximum local transcodes for Helmsman to report")
	cmd.Flags().Uint64Var(&storageBytes, "storage-capacity-bytes", 0, "Local storage capacity limit for Helmsman to report")
	return cmd
}

type deployConfig struct {
	receipt          *edgeDeployReceipt
	receiptPath      string
	clusterID        string
	clusterName      string
	controlClusterID string
	nodeName         string
	enrollmentToken  string
	foghornAddr      string
	sshTarget        string
	sshKey           string
	mode             string
	modeExplicit     bool // --mode was passed; local deploys otherwise default to native
	email            string
	// configureHostBaseline sets the host baseline fields of the provision
	// (host policy, --host-baseline, confirmation).
	configureHostBaseline func(*provisioner.EdgeProvisionConfig) error
	skipPreflight         bool
	version               string
	onnxProfile           string
	timeout               time.Duration
	enrollmentTokenTTL    string
	capabilities          []string
	bandwidthMbps         int
	capacitySet           bool
	maxTranscodes         int
	storageBytes          uint64
}

// deployWithToken runs Mode B and populates nodeID / domain /
// clusterSlug as the pipeline progresses so renderEdgeDeployResult can
// show partial state on failure.
func deployWithToken(ctx context.Context, cmd *cobra.Command, cfg deployConfig, nodeID, domain, clusterSlug *string) error {
	cliCtx, err := loadActiveContextLax()
	if err != nil {
		return err
	}
	return runEdgeDeploy(ctx, cmd, cliCtx, cfg, nodeID, domain, clusterSlug)
}

// deployAutomatic runs Mode A (Bridge auto-setup) and populates
// the result out-vars. Returns whether a cluster was freshly created (for
// the result block's "cluster" field).
func deployAutomatic(ctx context.Context, cmd *cobra.Command, cfg *deployConfig, nodeID, domain, clusterSlug *string) (bool, error) {
	cliCtx, err := loadActiveContextLax()
	if err != nil {
		return false, err
	}
	if cliCtx.Endpoints.BridgeURL == "" {
		return false, fmt.Errorf("automatic deployment requires a Bridge URL on the active context (run 'frameworks setup' first)")
	}
	ux.ContextNotice(cmd.OutOrStdout(), "bridge", cliCtx.Endpoints.BridgeURL)

	jwt, err := fwcredentials.Resolve(fwcredentials.AccountUserSession)
	if err != nil {
		return false, fmt.Errorf("resolve user session: %w", err)
	}
	if jwt == "" {
		return false, fmt.Errorf("automatic deployment requires user authentication; run 'frameworks login' first")
	}

	if cfg.receipt == nil {
		cfg.receipt = &edgeDeployReceipt{}
	}
	cfg.receipt.BridgeURL = cliCtx.Endpoints.BridgeURL
	bc := bridge.New(cliCtx.Endpoints.BridgeURL)
	token, created, err := resolveEnrollmentToken(ctx, cmd, bc, jwt, cfg)
	if err != nil {
		return created, err
	}
	cfg.enrollmentToken = token
	cfg.receipt.ClusterCreated = created
	if err := cfg.recordDeployPhase("enrollment_issued"); err != nil {
		return created, err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "  Deployment receipt: %s\n", cfg.receiptPath)

	if err := runEdgeDeploy(ctx, cmd, cliCtx, *cfg, nodeID, domain, clusterSlug); err != nil {
		return created, err
	}
	if cfg.capacitySet || cfg.bandwidthMbps > 0 {
		if err := writeDeployedBridgeCapacity(ctx, bc, jwt, *nodeID, cfg.bandwidthMbps, 2*time.Minute); err != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "Capacity was not saved: %v\nAfter the node registers, run %s\n", err, edgeCapacityFollowup(*nodeID, cfg.bandwidthMbps))
		} else {
			fmt.Fprintln(cmd.OutOrStdout(), "Capacity saved through the API")
		}
	}
	return created, nil
}

// resolveEnrollmentToken finds or creates an edge cluster via Bridge and
// returns the issued bootstrap token plus whether a NEW cluster was created
// (vs. reusing an existing one — used by the result block's "cluster" field).
func resolveEnrollmentToken(ctx context.Context, cmd *cobra.Command, bc *bridge.Client, jwt string, cfg *deployConfig) (string, bool, error) {
	if cfg.clusterID != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Creating enrollment token for cluster %s...\n", cfg.clusterID)
		var ttl *string
		if cfg.enrollmentTokenTTL != "" {
			ttl = &cfg.enrollmentTokenTTL
		}
		tok, err := bc.CreateEnrollmentToken(ctx, jwt, cfg.clusterID, nil, ttl)
		if err != nil {
			return "", false, err
		}
		return tok.Token, false, nil
	}

	name := cfg.clusterName
	if name == "" {
		name = "My Edge Network"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Creating edge cluster %q via Bridge...\n", name)
	in := bridge.CreateEdgeClusterInput{ClusterName: name}
	if cfg.controlClusterID != "" {
		in.ControlClusterID = &cfg.controlClusterID
	}
	created, err := bc.CreateEdgeCluster(ctx, jwt, in)
	if err != nil {
		return "", false, err
	}
	cfg.clusterID = created.ClusterID
	fmt.Fprintf(cmd.OutOrStdout(), "  Cluster: %s (%s)\n", created.ClusterName, created.ClusterID)
	return created.BootstrapToken, true, nil
}

// runEdgeDeploy runs the common provision pipeline and populates
// the out-vars for the result block. Pre-registration goes through Bridge
// unless --foghorn-addr is explicitly set (debug override).
func runEdgeDeploy(ctx context.Context, cmd *cobra.Command, cliCtx fwcfg.Context, cfg deployConfig, nodeID, domain, clusterSlug *string) error {
	fmt.Fprintln(cmd.OutOrStdout(), "Pre-registering edge node...")

	preferredNodeID := deriveEdgeNodeName(cfg.nodeName, "", cfg.sshTarget, cfg.sshTarget == "")
	var (
		resp *foghornpb.PreRegisterEdgeResponse
		err  error
	)
	if cfg.foghornAddr != "" {
		resp, err = preRegisterEdge(ctx, cfg.foghornAddr, cfg.enrollmentToken, cfg.sshTarget, cfg.sshKey, preferredNodeID, "")
	} else {
		resp, err = bootstrapEdgeViaBridge(ctx, cliCtx, cfg.enrollmentToken, cfg.sshTarget, cfg.sshKey, preferredNodeID, "")
	}
	if err != nil {
		return fmt.Errorf("pre-registration failed: %w", err)
	}

	if cfg.clusterID == "" {
		cfg.clusterID = resp.GetClusterId()
	}
	if cfg.receipt == nil {
		cfg.receipt = &edgeDeployReceipt{}
	}
	cfg.receipt.BridgeURL = cliCtx.Endpoints.BridgeURL
	cfg.receipt.NodeID = resp.GetNodeId()
	if err := cfg.recordDeployPhase("pre_registered"); err != nil {
		return err
	}

	if nodeID != nil {
		*nodeID = resp.GetNodeId()
	}
	if domain != nil {
		*domain = resp.GetEdgeDomain()
	}
	if clusterSlug != nil {
		*clusterSlug = resp.GetClusterSlug()
	}

	fmt.Fprintf(cmd.OutOrStdout(), "  Node ID:     %s\n", resp.GetNodeId())
	fmt.Fprintf(cmd.OutOrStdout(), "  Edge domain: %s\n", resp.GetEdgeDomain())
	fmt.Fprintf(cmd.OutOrStdout(), "  Pool domain: %s\n", resp.GetPoolDomain())
	fmt.Fprintf(cmd.OutOrStdout(), "  Cluster:     %s\n", resp.GetClusterSlug())

	foghornGRPC := cfg.foghornAddr
	if addr := resp.GetFoghornGrpcAddr(); addr != "" {
		foghornGRPC = addr
	}

	var provisionErr error
	if cfg.sshTarget != "" {
		provisionErr = deployViaSSH(ctx, cmd, cfg, resp, foghornGRPC)
	} else {
		provisionErr = deployLocal(ctx, cmd, cfg, resp, foghornGRPC)
	}
	if provisionErr != nil {
		return provisionErr
	}
	cfg.receipt.HTTPSVerified = true
	return cfg.recordDeployPhase("https_verified")
}

type edgeDeployResultFields struct {
	modeA            bool
	bridgeCreated    bool
	clusterID        string
	enrollmentIssued bool
	installed        bool
	httpsVerified    bool
	nodeID           string
	domain           string
	clusterSlug      string
	provisioned      bool
	failed           error
}

func renderEdgeDeployResult(cmd *cobra.Command, f edgeDeployResultFields) {
	out := cmd.OutOrStdout()

	clusterOK := true
	clusterDetail := "using existing cluster"
	if f.modeA {
		if f.bridgeCreated {
			clusterDetail = "created via Bridge"
		}
		clusterOK = f.bridgeCreated || f.clusterID != "" || f.clusterSlug != ""
		if !clusterOK {
			clusterDetail = "not created"
		}
	} else {
		clusterDetail = "N/A (token mode)"
	}

	enrollmentOK := f.enrollmentIssued || f.nodeID != ""
	enrollmentDetail := "issued"
	if !enrollmentOK {
		enrollmentDetail = "not issued"
	}

	stackOK := f.installed || f.provisioned
	stackDetail := "edge stack up"
	if !stackOK {
		stackDetail = "provisioning did not complete"
	}

	httpsOK := f.httpsVerified || f.provisioned
	httpsDetail := "https tls reachable"
	if !httpsOK {
		httpsDetail = "not verified"
	}

	if f.failed != nil && f.clusterID != "" {
		fmt.Fprintf(out, "Resume this cluster with --cluster-id %s\n", f.clusterID)
	}

	ux.Result(out, []ux.ResultField{
		{Key: "cluster", OK: clusterOK, Detail: clusterDetail},
		{Key: "enrollment", OK: enrollmentOK, Detail: enrollmentDetail},
		{Key: "stack", OK: stackOK, Detail: stackDetail},
		{Key: "https", OK: httpsOK, Detail: httpsDetail},
		{Key: "node", OK: f.nodeID != "", Detail: f.nodeID},
		{Key: "domain", OK: f.domain != "", Detail: f.domain},
	})
}

func loadActiveContextLax() (fwcfg.Context, error) {
	loaded, err := fwcfg.Load()
	if err != nil {
		return fwcfg.Context{}, err
	}
	rt := fwcfg.GetRuntimeOverrides()
	return fwcfg.MaybeActiveContext(rt, fwcfg.OSEnv{}, loaded)
}

func deployViaSSH(ctx context.Context, cmd *cobra.Command, cfg deployConfig, resp *foghornpb.PreRegisterEdgeResponse, foghornGRPC string) error {
	host := sshTargetToHost(cfg.sshTarget)
	pool := fwssh.NewPool(30*time.Second, cfg.sshKey)
	clusterID := cfg.clusterID
	if clusterID == "" {
		clusterID = resp.GetClusterId()
	}
	caBundlePEM := string(resp.GetInternalCaBundle())
	if !edgeFoghornUsesInternalCA(foghornGRPC) {
		caBundlePEM = ""
	}

	epConfig := provisioner.EdgeProvisionConfig{
		Mode:            cfg.mode,
		NodeName:        resp.GetNodeId(),
		NodeDomain:      resp.GetEdgeDomain(),
		PoolDomain:      resp.GetPoolDomain(),
		EnrollmentToken: cfg.enrollmentToken,
		FoghornGRPCAddr: foghornGRPC,
		NodeID:          resp.GetNodeId(),
		ClusterID:       clusterID,
		CertPEM:         resp.GetCertPem(),
		KeyPEM:          resp.GetKeyPem(),
		CABundlePEM:     caBundlePEM,
		Email:           cfg.email,
		Capabilities:    cfg.capabilities,
		MaxTranscodes:   cfg.maxTranscodes,
		StorageBytes:    cfg.storageBytes,
		SkipPreflight:   cfg.skipPreflight,
		Timeout:         cfg.timeout,
		Version:         cfg.version,
		ONNXProfile:     cfg.onnxProfile,
	}
	if err := applyEdgeDeployTelemetryConfig(&epConfig, resp); err != nil {
		return err
	}
	if cfg.configureHostBaseline != nil {
		if err := cfg.configureHostBaseline(&epConfig); err != nil {
			return err
		}
	}

	ep := provisioner.NewEdgeProvisioner(pool)
	fmt.Fprintln(cmd.OutOrStdout(), "Provisioning edge node via SSH...")
	return ep.ProvisionWithProgress(ctx, host, epConfig, func() error {
		cfg.receipt.Installed = true
		return cfg.recordDeployPhase("installed")
	})
}

func deployLocal(ctx context.Context, cmd *cobra.Command, cfg deployConfig, resp *foghornpb.PreRegisterEdgeResponse, foghornGRPC string) error {
	host := inventory.Host{
		ExternalIP: "localhost",
		User:       os.Getenv("USER"),
	}
	clusterID := cfg.clusterID
	if clusterID == "" {
		clusterID = resp.GetClusterId()
	}
	caBundlePEM := string(resp.GetInternalCaBundle())
	if !edgeFoghornUsesInternalCA(foghornGRPC) {
		caBundlePEM = ""
	}

	// Local deploys default to native launchd/systemd (no Docker
	// dependency), matching `edge provision --local`; an explicit --mode
	// container is honored. Say so — a default that differs from the flag's
	// advertised one must never be silent.
	localMode := "native"
	if cfg.modeExplicit {
		localMode = cfg.mode
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "Local deploy defaults to native mode (no Docker dependency); pass --mode container for the single edge image")
	}

	epConfig := provisioner.EdgeProvisionConfig{
		Mode:            localMode,
		NodeName:        resp.GetNodeId(),
		NodeDomain:      resp.GetEdgeDomain(),
		PoolDomain:      resp.GetPoolDomain(),
		EnrollmentToken: cfg.enrollmentToken,
		FoghornGRPCAddr: foghornGRPC,
		NodeID:          resp.GetNodeId(),
		ClusterID:       clusterID,
		CertPEM:         resp.GetCertPem(),
		KeyPEM:          resp.GetKeyPem(),
		CABundlePEM:     caBundlePEM,
		Email:           cfg.email,
		Capabilities:    cfg.capabilities,
		MaxTranscodes:   cfg.maxTranscodes,
		StorageBytes:    cfg.storageBytes,
		SkipPreflight:   cfg.skipPreflight,
		Timeout:         cfg.timeout,
		Version:         cfg.version,
		ONNXProfile:     cfg.onnxProfile,
		DarwinDomain:    provisioner.DomainUser,
	}
	if err := applyEdgeDeployTelemetryConfig(&epConfig, resp); err != nil {
		return err
	}
	if cfg.configureHostBaseline != nil {
		if err := cfg.configureHostBaseline(&epConfig); err != nil {
			return err
		}
	}

	pool := fwssh.NewPool(30*time.Second, "")
	ep := provisioner.NewEdgeProvisioner(pool)

	fmt.Fprintln(cmd.OutOrStdout(), "Provisioning edge locally (user LaunchAgent, no admin required)...")
	return ep.ProvisionWithProgress(ctx, host, epConfig, func() error {
		cfg.receipt.Installed = true
		return cfg.recordDeployPhase("installed")
	})
}

func applyEdgeDeployTelemetryConfig(cfg *provisioner.EdgeProvisionConfig, resp *foghornpb.PreRegisterEdgeResponse) error {
	if cfg == nil || resp == nil {
		return nil
	}
	if telemetry := resp.GetTelemetry(); telemetry != nil && telemetry.GetEnabled() {
		cfg.TelemetryURL = telemetry.GetWriteUrl()
		cfg.TelemetryToken = telemetry.GetBearerToken()
	}
	if strings.TrimSpace(cfg.TelemetryURL) != "" && strings.TrimSpace(cfg.TelemetryToken) == "" {
		return fmt.Errorf("edge telemetry write URL resolved but Foghorn did not issue a bearer token")
	}
	return nil
}
