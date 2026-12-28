package cmd

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/controlplane"
	"frameworks/cli/internal/hostbaseline"
	"frameworks/cli/internal/platformauth"
	"frameworks/cli/internal/preflight"
	"frameworks/cli/internal/readiness"
	"frameworks/cli/internal/templates"
	"frameworks/cli/internal/ux"
	"frameworks/cli/internal/xexec"
	"frameworks/cli/pkg/clusterderive"
	fwgitops "frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/mistdiag"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/remoteaccess"
	fwssh "frameworks/cli/pkg/ssh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/navigator"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	minDiskFreeBytes                = 10 * 1024 * 1024 * 1024
	minDiskFreePercent              = 10.0
	darwinLogDir                    = "/usr/local/var/log/frameworks"
	edgeProvisionEnrollmentTokenTTL = "2h"
	foghornExternalGRPCPort         = 18029
)

var edgeNodeIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

// edgePreRegisterClient is the narrow Foghorn surface used by the edge
// pre-registration path. *foghorn.GRPCClient satisfies it structurally.
type edgePreRegisterClient interface {
	PreRegisterEdge(ctx context.Context, req *foghornpb.PreRegisterEdgeRequest) (*foghornpb.PreRegisterEdgeResponse, error)
}

// edgeRegisterQMClient is the narrow Quartermaster surface used by manual edge
// node registration. *quartermaster.GRPCClient satisfies it structurally.
type edgeRegisterQMClient interface {
	CheckHealth(ctx context.Context) error
	GetCluster(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error)
	CreateEnrollmentToken(ctx context.Context, req *quartermasterpb.CreateEnrollmentTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error)
}

// edgeNavCertClient is the narrow Navigator surface used to fetch edge TLS
// certificates. *navigator.Client satisfies it structurally.
type edgeNavCertClient interface {
	IssueCertificate(ctx context.Context, req *dnspb.IssueCertificateRequest) (*dnspb.IssueCertificateResponse, error)
}

func newEdgeCmd() *cobra.Command {
	edge := &cobra.Command{
		Use:   "edge",
		Short: "Edge node lifecycle operations",
	}
	edge.AddCommand(newEdgePreflightCmd())
	edge.AddCommand(newEdgeTuneCmd())
	edge.AddCommand(newEdgeInitCmd())
	edge.AddCommand(newEdgeEnrollCmd())
	edge.AddCommand(newEdgeProvisionCmd())
	edge.AddCommand(newEdgeStatusCmd())
	edge.AddCommand(newEdgeUpdateCmd())
	edge.AddCommand(newEdgeCertCmd())
	edge.AddCommand(newEdgeLogsCmd())
	edge.AddCommand(newEdgeMistCmd())
	edge.AddCommand(newEdgeDoctorCmd())
	edge.AddCommand(newEdgeDriftCmd())
	edge.AddCommand(newEdgeDiagnoseCmd())
	edge.AddCommand(newEdgeModeCmd())
	edge.AddCommand(newEdgeCapacityCmd())
	edge.AddCommand(newEdgeDeployCmd())
	return edge
}

func newEdgePreflightCmd() *cobra.Command {
	var domain string
	cmd := &cobra.Command{Use: "preflight", Short: "Check host readiness (DNS/ports/sysctl/limits)", RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		out := cmd.OutOrStdout()
		ux.Heading(out, "Edge host readiness checks")

		results := []preflight.Check{}
		if domain != "" {
			results = append(results, preflight.DNSResolution(ctx, domain))
		}
		results = append(results, preflight.HasDocker(ctx)...)
		results = append(results, preflight.HasServiceManager())
		if runtime.GOOS == "linux" {
			results = append(results, preflight.LinuxSysctlChecks()...)
			results = append(results, preflight.ShmSize())
		}
		results = append(results, preflight.UlimitNoFile())
		results = append(results, preflight.PortChecks(ctx)...)
		results = append(results, preflight.DiskSpace("/", minDiskFreeBytes, minDiskFreePercent))
		if runtime.GOOS == "linux" {
			results = append(results, preflight.DiskSpace("/var/lib", minDiskFreeBytes, minDiskFreePercent))
		} else {
			results = append(results, preflight.DiskSpace("/usr/local", minDiskFreeBytes, minDiskFreePercent))
		}

		okCount := 0
		for _, r := range results {
			label := r.Name + ":"
			line := fmt.Sprintf("%-18s %s", label, r.Detail)
			if r.Error != "" {
				line = fmt.Sprintf("%-18s %-40s (%s)", label, r.Detail, r.Error)
			}
			if r.OK {
				ux.Success(out, line)
				okCount++
			} else {
				ux.Fail(out, line)
			}
		}
		fmt.Fprintf(out, "\nSummary: %d/%d checks passed\n", okCount, len(results))
		if okCount < len(results) {
			ux.PrintNextSteps(out, []ux.NextStep{
				{Cmd: "sudo frameworks edge tune --write", Why: "Apply the edge host baseline (sysctls, limits, resolver policy); no reboot needed."},
			})
			return fmt.Errorf("%d preflight check(s) failed", len(results)-okCount)
		}
		ux.PrintNextSteps(out, []ux.NextStep{
			{Cmd: "frameworks edge deploy --ssh <user>@<host>", Why: "Host is ready — deploy an edge node."},
		})
		return nil
	}}
	cmd.Flags().StringVar(&domain, "domain", "", "Edge domain to validate (DNS)")
	return cmd
}

// edgeTuneDeps are the host interactions of `edge tune`, replaced in tests.
type edgeTuneDeps struct {
	goos     string
	euid     func() int
	baseline func() (hostbaseline.Baseline, error)
	plan     func(ctx context.Context, keepLocalDiscovery bool) (provisioner.HostBaselinePlan, error)
	apply    func(ctx context.Context, keepLocalDiscovery bool) error
	confirm  func(provisioner.HostBaselinePlan) error
}

func newEdgeTuneCmd() *cobra.Command {
	var write, yes, keepLocalDiscovery bool
	cmd := &cobra.Command{
		Use:   "tune",
		Short: "Show or apply the edge host baseline on this machine (--write requires sudo)",
		Long: `Show the edge host baseline plan for this machine: node_tuning's sysctl and
limits files with their exact content, each running sysctl that changes,
obsolete files of earlier releases, the services restarted (only
systemd-resolved) and any later sysctl.d file that overrides the baseline.

With --write (as root) it applies the plan after one confirmation: the same
edge role tasks 'frameworks edge provision' runs, over a local connection.
Nothing restarts MistServer, Caddy or Helmsman. The fleet OS policy of
platform-managed hosts (apt, needrestart, snapd) never runs here.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			pool := fwssh.NewPool(30*time.Second, "")
			ep := provisioner.NewEdgeProvisioner(pool)
			local := inventory.Host{ExternalIP: "localhost", User: os.Getenv("USER")}
			return runEdgeTune(cmd, write, keepLocalDiscovery, edgeTuneDeps{
				goos:     runtime.GOOS,
				euid:     os.Geteuid,
				baseline: hostbaseline.Load,
				plan: func(ctx context.Context, keep bool) (provisioner.HostBaselinePlan, error) {
					return ep.PlanHostBaseline(ctx, local, keep)
				},
				apply:   provisioner.ApplyLocalHostBaseline,
				confirm: confirmHostBaseline(yes),
			})
		},
	}
	cmd.Flags().BoolVar(&write, "write", false, "apply the host baseline to this machine (requires sudo)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "apply without asking for confirmation")
	cmd.Flags().BoolVar(&keepLocalDiscovery, "keep-local-discovery", false, "keep systemd-resolved's LLMNR and mDNS listeners")
	return cmd
}

func runEdgeTune(cmd *cobra.Command, write, keepLocalDiscovery bool, deps edgeTuneDeps) error {
	out := cmd.OutOrStdout()
	baseline, err := deps.baseline()
	if err != nil {
		return err
	}
	if deps.goos == "darwin" {
		ux.Heading(out, "Network tuning on macOS")
		fmt.Fprintln(out, "  Container mode: the compose stack's edge-tuning oneshot applies the")
		fmt.Fprintln(out, "  Linux VM sysctls (node_tuning's rmem_max/wmem_max/somaxconn/...) on every")
		fmt.Fprintln(out, "  'compose up'; nothing to do here. Native (launchd) mode tuning is manual:")
		fmt.Fprintf(out, "  - File descriptors: launchctl limit maxfiles %s %s\n", baseline.NoFile(), baseline.NoFile())
		fmt.Fprintf(out, "  - Socket buffers: sysctl -w kern.ipc.maxsockbuf=%s\n", baseline.MustValue("net.core.rmem_max"))
		fmt.Fprintf(out, "  - Listen backlog: sysctl -w kern.ipc.somaxconn=%s\n", baseline.MustValue("net.core.somaxconn"))
		ux.Warn(out, "The native-mode commands require sudo and reset on reboot unless added to /etc/sysctl.conf.")
		return nil
	}
	if deps.goos != "linux" {
		return fmt.Errorf("edge tune supports Linux and macOS, not %s", deps.goos)
	}
	ux.Heading(out, "Edge host baseline")
	plan, err := deps.plan(cmd.Context(), keepLocalDiscovery)
	if err != nil {
		return err
	}
	plan.Render(out)
	if !write {
		if plan.Changes() {
			ux.PrintNextSteps(out, []ux.NextStep{{Cmd: "sudo frameworks edge tune --write", Why: "Apply this plan."}})
		}
		return nil
	}
	if !plan.Changes() {
		return nil
	}
	if deps.euid() != 0 {
		return fmt.Errorf("applying the host baseline writes /etc/sysctl.d and sets kernel values; re-run as root: sudo frameworks edge tune --write")
	}
	if deps.confirm != nil {
		if err := deps.confirm(plan); err != nil {
			return err
		}
	}
	if err := deps.apply(cmd.Context(), keepLocalDiscovery); err != nil {
		return fmt.Errorf("apply host baseline: %w", err)
	}
	ux.Success(out, "Host baseline applied; MistServer, Caddy and Helmsman kept running")
	return nil
}

func newEdgeInitCmd() *cobra.Command {
	var target string
	var domain string
	var email string
	var enrollmentToken string
	var foghornAddr string
	var overwrite bool
	var initMode string
	var initTargetOS string
	var telemetryURL string
	var telemetryToken string
	var initRegion string
	cmd := &cobra.Command{Use: "init", Short: ".edge.env + templates (compose, Caddyfile)", RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := fwcfg.Load()
		if err != nil {
			return err
		}
		rt := fwcfg.GetRuntimeOverrides()
		cliCtx, err := fwcfg.MaybeActiveContext(rt, fwcfg.OSEnv{}, cfg)
		if err != nil {
			return err
		}
		if target == "" {
			target = "."
		}
		ux.Heading(cmd.OutOrStdout(), fmt.Sprintf("Generating edge templates in %s", target))

		// PreRegisterEdge: if enrollment token is provided but domain is not,
		// call Foghorn to get an assigned domain.
		var preRegNodeID string
		var preRegClusterID string
		var preRegFoghornAddr string
		var preRegCABundle string
		if enrollmentToken != "" {
			fmt.Fprintln(cmd.OutOrStdout(), "Pre-registering edge via enrollment token...")
			var (
				resp      *foghornpb.PreRegisterEdgeResponse
				preRegErr error
			)
			if foghornAddr != "" {
				// Explicit override: dial Foghorn directly. For admin debug only.
				resp, preRegErr = preRegisterEdgeLocal(cmd.Context(), foghornAddr, enrollmentToken, deriveEdgeNodeName("", "", "", true))
			} else {
				resp, preRegErr = bootstrapEdgeViaBridge(cmd.Context(), cliCtx, enrollmentToken, "", "", deriveEdgeNodeName("", "", "", true), "")
			}
			if preRegErr != nil {
				return fmt.Errorf("pre-registration failed: %w", preRegErr)
			}
			if domain == "" {
				domain = resp.GetEdgeDomain()
			}
			preRegNodeID = resp.GetNodeId()
			preRegClusterID = resp.GetClusterId()
			preRegFoghornAddr = resp.GetFoghornGrpcAddr()
			preRegCABundle = string(resp.GetInternalCaBundle())
			if telemetry := resp.GetTelemetry(); telemetry != nil && telemetry.GetEnabled() {
				telemetryURL = telemetry.GetWriteUrl()
				telemetryToken = telemetry.GetBearerToken()
			}
			fmt.Fprintf(cmd.OutOrStdout(), "  Assigned domain: %s\n", domain)
			fmt.Fprintf(cmd.OutOrStdout(), "  Node ID: %s\n", preRegNodeID)
		}
		if preRegNodeID == "" {
			preRegNodeID = canonicalEdgeNodeID(deriveEdgeNodeName("", domain, "", true))
		}
		if preRegNodeID == "" {
			b := make([]byte, 6)
			if _, randErr := rand.Read(b); randErr != nil {
				return randErr
			}
			preRegNodeID = hex.EncodeToString(b)
		}

		// Pre-registration's answer wins, then the explicit flag, then the
		// active context's endpoint.
		foghornGRPC := cliCtx.Endpoints.FoghornGRPCAddr
		if foghornAddr != "" {
			foghornGRPC = foghornAddr
		}
		if preRegFoghornAddr != "" {
			foghornGRPC = preRegFoghornAddr
		}
		grpcTLSCAPath := ""
		if edgeFoghornUsesInternalCA(foghornGRPC) && strings.TrimSpace(preRegCABundle) != "" {
			grpcTLSCAPath = "/etc/frameworks/pki/ca.crt"
		} else {
			preRegCABundle = ""
		}

		mistPassword, err := generateEdgeMistPassword()
		if err != nil {
			return err
		}
		vars := templates.EdgeVars{
			NodeID:          preRegNodeID,
			EdgeDomain:      domain,
			AcmeEmail:       email,
			FoghornGRPCAddr: foghornGRPC,
			EnrollmentToken: enrollmentToken,
			GRPCTLSCAPath:   grpcTLSCAPath,
			CABundlePEM:     preRegCABundle,
			Mode:            initMode,
			EdgeOS:          normalizeEdgeTargetOS(initTargetOS),
			MistAPIPassword: mistPassword,
			TelemetryURL:    telemetryURL,
			TelemetryToken:  telemetryToken,
			ClusterID:       preRegClusterID,
			Region:          initRegion,
		}

		if err := templates.WriteEdgeTemplates(target, vars, overwrite); err != nil {
			return err
		}
		ux.Success(cmd.OutOrStdout(), fmt.Sprintf("Wrote edge templates to %s", target))
		if vars.Mode != "native" {
			// The flavor decides networking and the helmsman bind address —
			// a cross-OS render must be a visible choice, never a silent
			// default.
			fmt.Fprintf(cmd.OutOrStdout(), "  compose flavor: %s (override with --target-os when rendering for a different host)\n", vars.EdgeOS)
		}
		ux.PrintNextSteps(cmd.OutOrStdout(), []ux.NextStep{
			{Cmd: fmt.Sprintf("frameworks edge enroll --dir %s", target), Why: "Start the edge stack and verify HTTPS."},
		})
		return nil
	}}
	cmd.Flags().StringVar(&target, "dir", ".", "target directory for templates")
	cmd.Flags().StringVar(&domain, "domain", "", "EDGE_DOMAIN to configure (manual DNS)")
	cmd.Flags().StringVar(&email, "email", "", "ACME email for certificate issuance")
	cmd.Flags().StringVar(&enrollmentToken, "enrollment-token", "", "enrollment token issued by FrameWorks for node bootstrap")
	cmd.Flags().StringVar(&foghornAddr, "foghorn-addr", "", "Foghorn gRPC address (host:port, or a comma-separated list of the cell's Foghorn instances) for PreRegisterEdge and the rendered FOGHORN_CONTROL_ADDR")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "overwrite existing files")
	cmd.Flags().StringVar(&initMode, "mode", "container", "Deployment mode: container (single edge image) or native (systemd/launchd); 'docker' is a deprecated alias for container")
	cmd.Flags().StringVar(&initRegion, "region", "", "Region of this edge (e.g., eu-west); set as the region label on edge telemetry")
	cmd.Flags().StringVar(&initTargetOS, "target-os", runtime.GOOS, "Target OS for the compose flavor: linux (host networking) or darwin (published ports + VM tuning). Defaults to THIS machine's OS — set explicitly when rendering for a different host")
	return cmd
}

func newEdgeEnrollCmd() *cobra.Command {
	var dir string
	var timeout time.Duration
	var sshTarget string
	var sshKey string
	cmd := &cobra.Command{Use: "enroll", Short: "Start edge stack and enroll with control-plane", RunE: func(cmd *cobra.Command, args []string) error {
		if dir == "" {
			dir = "."
		}
		out := cmd.OutOrStdout()
		target := sshTarget
		if target == "" {
			target = "local"
		}
		ux.Heading(out, fmt.Sprintf("Enrolling edge node on %s", target))
		warnEdgeHostBaselineNotApplied(cmd.Context(), out, sshTarget, sshKey)

		var compose string
		dir, compose = resolveEdgeComposeContext(cmd.Context(), dir, sshTarget, sshKey)
		envFile := ".edge.env"
		outStr, errOut, err := runEdgeDocker(cmd.Context(), sshTarget, sshKey, []string{"compose", "-f", compose, "--env-file", envFile, "up", "-d", "--remove-orphans"}, dir)
		if err != nil {
			ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("docker compose up: %w", err), "docker daemon rejected the stack — inspect the output for the specific service error", outStr, errOut)
			return err
		}
		ux.Success(out, "Edge stack started (single edge container: caddy + mistserver + helmsman under s6)")
		domain := readRemoteEnvFileKey(cmd.Context(), sshTarget, sshKey, dir, envFile, "EDGE_DOMAIN")
		if strings.TrimSpace(domain) == "" {
			ux.Warn(out, "EDGE_DOMAIN not set in .edge.env; skipping HTTPS check")
			return nil
		}
		if err := provisioner.VerifyEdgeTLS(domain, "", timeout, nil); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "HTTPS TLS check failed: %v\n", err)
			return fmt.Errorf("edge HTTPS TLS not ready before timeout")
		}
		ux.Success(cmd.OutOrStdout(), fmt.Sprintf("HTTPS TLS ready at https://%s", domain))
		return nil
	}}
	cmd.Flags().StringVar(&dir, "dir", ".", "directory with docker-compose.edge.yml and .edge.env")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "maximum time to wait for HTTPS readiness")
	cmd.Flags().StringVar(&sshTarget, "ssh", "", "run remotely on user@host via SSH")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	return cmd
}

// warnEdgeHostBaselineNotApplied warns, before an `edge init` stack starts,
// when the Linux host it runs on lacks the edge host baseline: the stack uses
// host networking, so the host's sysctls are the edge's. It never blocks the
// enroll; a host that cannot be read is reported as unknown.
func warnEdgeHostBaselineNotApplied(ctx context.Context, out io.Writer, sshTarget, sshKey string) {
	ep := provisioner.NewEdgeProvisioner(fwssh.NewPool(30*time.Second, sshKey))
	host := inventory.Host{ExternalIP: "localhost", User: os.Getenv("USER")}
	if strings.TrimSpace(sshTarget) != "" {
		host = sshTargetToHost(sshTarget)
	}
	remoteOS, _, err := ep.DetectRemoteArch(ctx, host)
	if err != nil || remoteOS != "linux" {
		return
	}
	plan, err := ep.PlanHostBaseline(ctx, host, false)
	if err != nil {
		ux.Warn(out, fmt.Sprintf("Could not read the host baseline: %v", err))
		return
	}
	if !plan.Changes() {
		return
	}
	ux.Warn(out, "The edge host baseline is not applied on this host (sysctls, limits, resolver policy):")
	plan.Render(out)
	ux.PrintNextSteps(out, []ux.NextStep{{Cmd: "sudo frameworks edge tune --write", Why: "Apply the host baseline on the edge host; it never restarts the edge stack."}})
}

// parseEdgeServiceStatus extracts per-service up/down state from docker
// compose ps or systemctl status output. Service names returned match
// `frameworks edge logs <name>` handles. On parse uncertainty the service
// is omitted rather than reported as down. Container mode runs the whole
// stack in one "edge" container, so it yields a single check.
func parseEdgeServiceStatus(raw, mode string) []readiness.EdgeCheck {
	if mode == "container" {
		return parseEdgeContainerStatus(raw)
	}
	services := []string{"caddy", "mistserver", "helmsman"}
	out := make([]readiness.EdgeCheck, 0, len(services))
	lowered := strings.ToLower(raw)
	for _, svc := range services {
		idx := strings.Index(lowered, svc)
		if idx < 0 {
			continue
		}
		lineStart := strings.LastIndex(lowered[:idx], "\n") + 1
		lineEnd := strings.Index(lowered[idx:], "\n")
		if lineEnd < 0 {
			lineEnd = len(lowered) - idx
		}
		nameLine := lowered[lineStart : idx+lineEnd]

		// Docker ps is one line per service; systemctl status spans multiple
		// lines per block — native mode expands scope to the next block boundary.
		blockEnd := len(lowered)
		if dot := strings.Index(lowered[idx+len(svc):], "●"); dot >= 0 {
			blockEnd = idx + len(svc) + dot
		}
		if lineBreak := strings.Index(lowered[idx+len(svc):], "\n\n"); lineBreak >= 0 && idx+len(svc)+lineBreak < blockEnd {
			blockEnd = idx + len(svc) + lineBreak
		}
		scope := lowered[lineStart:blockEnd]

		healthy := strings.Contains(scope, "active (running)") || strings.Contains(scope, "com.livepeer.frameworks")
		if strings.Contains(scope, "failed") || strings.Contains(scope, "inactive") {
			healthy = false
		}
		out = append(out, readiness.EdgeCheck{
			Name:   svc,
			OK:     healthy,
			Detail: strings.TrimSpace(nameLine),
		})
	}
	return out
}

// parseEdgeContainerStatus finds the single edge compose service by exact
// column match, so sibling containers of the same project
// (frameworks-edge-vmagent, frameworks-edge-tuning) can never stand in for
// a dead edge container: an exited frameworks-edge is simply absent from
// default compose ps output and must be reported as missing, not healthy.
func parseEdgeContainerStatus(raw string) []readiness.EdgeCheck {
	for line := range strings.SplitSeq(raw, "\n") {
		lowered := strings.ToLower(line)
		matched := false
		for _, field := range strings.Fields(lowered) {
			if field == "edge" || field == "frameworks-edge" {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		healthy := strings.Contains(lowered, "up ") || strings.Contains(lowered, "running")
		// "(health: starting)" is warm-up, not health: the s6 stack may
		// still be seeding. Green means the healthcheck actually passed.
		if strings.Contains(lowered, "unhealthy") || strings.Contains(lowered, "exited") || strings.Contains(lowered, "restarting") || strings.Contains(lowered, "health: starting") {
			healthy = false
		}
		return []readiness.EdgeCheck{{Name: "edge", OK: healthy, Detail: strings.TrimSpace(line)}}
	}
	return nil
}

// detectEdgeMode determines whether the edge stack on the target runs in
// container or native mode. DEPLOY_MODE from <dir>/.edge.env wins (rendered
// by `edge init` and the container install; legacy "docker" normalizes to
// container). Without it, native deployed-state markers decide:
// Ansible-native installs configure helmsman via helmsman.env and never
// render .edge.env, so "no .edge.env" must not collapse to container.
func detectEdgeMode(ctx context.Context, dir, envFile, sshTarget, sshKey string) string {
	if raw := strings.TrimSpace(readRemoteEnvFileKey(ctx, sshTarget, sshKey, dir, envFile, "DEPLOY_MODE")); raw != "" {
		return templates.NormalizeEdgeMode(raw)
	}
	nativeMarkers := []struct{ dir, file string }{
		{"/etc/frameworks", "helmsman.env"},
		{"/usr/local/etc/frameworks", "helmsman.env"},
	}
	if strings.TrimSpace(sshTarget) == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			nativeMarkers = append(nativeMarkers, struct{ dir, file string }{filepath.Join(home, ".config/frameworks"), "helmsman.env"})
		}
	}
	for _, m := range nativeMarkers {
		if probeEdgeComposeFile(ctx, sshTarget, sshKey, m.dir, m.file) == nil {
			return "native"
		}
	}
	return "container"
}

// edgeAnsibleBaseDir is the compose project directory the Ansible edge role
// deploys into (edge_base_dir); compose_stack names the file
// docker-compose.yml there, while `edge init` renders
// docker-compose.edge.yml into the operator's directory.
const edgeAnsibleBaseDir = "/opt/frameworks/edge"

// edgeNativeEnvPaths lists where Ansible-native installs keep helmsman's env
// file (0600, frameworks-owned — it carries the Mist password).
func edgeNativeEnvPaths(local bool) []string {
	paths := []string{"/etc/frameworks/helmsman.env", "/usr/local/etc/frameworks/helmsman.env"}
	if local {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			paths = append(paths, filepath.Join(home, ".config/frameworks/helmsman.env"))
		}
	}
	return paths
}

// readEdgeMetadataKey reads node metadata (EDGE_DOMAIN, NODE_ID, ...) for
// the given deploy mode. Container nodes trust only <dir>/.edge.env (a
// migrated host may still carry stale native env files). Native nodes read
// the helmsman env files FIRST — they are the deployed truth, and a node
// migrated container→native may still carry a stale container-era
// .edge.env — falling back to .edge.env only for CLI-rendered native
// installs that never wrote helmsman.env. The native files are 0600, so
// remote reads retry with passwordless sudo.
func readEdgeMetadataKey(ctx context.Context, sshTarget, sshKey, dir, deployMode, key string) string {
	if deployMode == "native" {
		if v := readEdgeNativeEnvKey(ctx, sshTarget, sshKey, key); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(readRemoteEnvFileKey(ctx, sshTarget, sshKey, dir, ".edge.env", key)); v != "" {
		return v
	}
	return ""
}

func readEdgeNativeEnvKey(ctx context.Context, sshTarget, sshKey, key string) string {
	local := strings.TrimSpace(sshTarget) == ""
	for _, path := range edgeNativeEnvPaths(local) {
		if local {
			if v := strings.TrimSpace(readEnvFileKey(path, key)); v != "" {
				return v
			}
			continue
		}
		script := fmt.Sprintf("grep ^%s= %s 2>/dev/null || sudo -n grep ^%s= %s 2>/dev/null",
			fwssh.ShellQuote(key), fwssh.ShellQuote(path), fwssh.ShellQuote(key), fwssh.ShellQuote(path))
		_, out, _, err := xexec.RunSSHWithKey(ctx, sshTarget, sshKey, "sh", []string{"-c", script}, "")
		if err != nil {
			continue
		}
		prefix := key + "="
		for ln := range strings.SplitSeq(out, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(ln), prefix); ok {
				if v = strings.TrimSpace(v); v != "" {
					return v
				}
			}
		}
	}
	return ""
}

// resolveEdgeComposeContext returns the (dir, composeFile) container-mode
// management commands should operate on, so `edge status/update/logs/...`
// work against both an operator-local `edge init` render and an
// Ansible-provisioned node without the operator guessing --dir. A bare
// docker-compose.yml only counts when .edge.env sits next to it (it is the
// compose_stack layout marker), so unrelated compose projects are ignored.
func resolveEdgeComposeContext(ctx context.Context, dir, sshTarget, sshKey string) (string, string) {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	type candidate struct {
		dir, compose string
		needsEnv     bool
	}
	candidates := []candidate{
		{dir, "docker-compose.edge.yml", false},
		// A bare docker-compose.yml in the operator's cwd only counts when
		// .edge.env sits next to it, so unrelated compose projects are
		// ignored. Under the ansible base dir the path itself is the marker
		// (and .edge.env there may be root-owned).
		{dir, "docker-compose.yml", true},
	}
	if dir == "." {
		candidates = append(candidates,
			candidate{edgeAnsibleBaseDir, "docker-compose.edge.yml", false},
			candidate{edgeAnsibleBaseDir, "docker-compose.yml", false},
		)
	}
	for _, c := range candidates {
		if probeEdgeComposeFile(ctx, sshTarget, sshKey, c.dir, c.compose) != nil {
			continue
		}
		if c.needsEnv && probeEdgeEnvFile(ctx, sshTarget, sshKey, c.dir, ".edge.env") != nil {
			continue
		}
		return c.dir, c.compose
	}
	return dir, "docker-compose.edge.yml"
}

// probeEdgeComposeFile checks existence (not readability) so root-owned
// deployments are still discoverable by an unprivileged SSH user; the
// docker commands themselves fall back to sudo via runEdgeDocker.
func probeEdgeComposeFile(ctx context.Context, sshTarget, sshKey, dir, file string) error {
	if strings.TrimSpace(sshTarget) == "" {
		return probeEdgeEnvFile(ctx, sshTarget, sshKey, dir, file)
	}
	path := strings.TrimRight(dir, "/") + "/" + file
	if strings.TrimSpace(dir) == "" {
		path = file
	}
	script := fmt.Sprintf("test -e %s", fwssh.ShellQuote(path))
	code, _, _, err := xexec.RunSSHWithKey(ctx, sshTarget, sshKey, "sh", []string{"-c", script}, "")
	if err != nil {
		return fmt.Errorf("probe %s: %w", path, err)
	}
	if code != 0 {
		return fmt.Errorf("probe %s: missing", path)
	}
	return nil
}

// runEdgeDocker runs a docker command for container-mode management.
// Remotely it retries once with passwordless sudo when the plain invocation
// fails: Ansible-provisioned stacks are root-owned (env files, docker
// socket), while `edge init` renders belong to the operator.
func runEdgeDocker(ctx context.Context, sshTarget, sshKey string, args []string, dir string) (string, string, error) {
	if strings.TrimSpace(sshTarget) == "" {
		_, out, errOut, err := xexec.Run(ctx, "docker", args, dir)
		return out, errOut, err
	}
	_, out, errOut, err := xexec.RunSSHWithKey(ctx, sshTarget, sshKey, "docker", args, dir)
	if err == nil {
		return out, errOut, nil
	}
	_, sudoOut, sudoErrOut, sudoErr := xexec.RunSSHWithKey(ctx, sshTarget, sshKey, "sudo", append([]string{"-n", "docker"}, args...), dir)
	if sudoErr == nil {
		return sudoOut, sudoErrOut, nil
	}
	return out, errOut, err
}

// generateEdgeMistPassword mints the shared MistServer API password for
// operator-local renders (the provisioner path generates its own); Mist
// only enables controller auth when the value is non-empty.
func generateEdgeMistPassword() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate MistServer API password: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// normalizeEdgeTargetOS folds arbitrary GOOS values onto the two compose
// flavors: darwin keeps its published-ports flavor, everything else gets
// host networking.
func normalizeEdgeTargetOS(goos string) string {
	if strings.EqualFold(strings.TrimSpace(goos), "darwin") {
		return "darwin"
	}
	return "linux"
}

// detectEdgeOS returns "darwin" or "linux" for the target host.
// For remote SSH targets, runs `uname -s`. For local, uses runtime.GOOS.
func detectEdgeOS(ctx context.Context, sshTarget, sshKey string) string {
	if strings.TrimSpace(sshTarget) != "" {
		_, out, _, err := xexec.RunSSHWithKey(ctx, sshTarget, sshKey, "uname", []string{"-s"}, "")
		if err == nil && strings.TrimSpace(strings.ToLower(out)) == "darwin" {
			return "darwin"
		}
		return "linux"
	}
	return runtime.GOOS
}

func readEnvFileKey(path, key string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(string(b), "\n")
	prefix := key + "="
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if v, ok := strings.CutPrefix(ln, prefix); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// probeEdgeEnvFile reports whether the .edge.env file at <dir>/<envFile> is
// readable. Callers use it to distinguish "file missing / unreachable" from
// "key absent" before attempting per-key reads.
func probeEdgeEnvFile(ctx context.Context, sshTarget, sshKey, dir, envFile string) error {
	path := dir + string(os.PathSeparator) + envFile
	if strings.TrimSpace(sshTarget) != "" {
		path = strings.TrimRight(dir, "/") + "/" + envFile
		if strings.TrimSpace(dir) == "" {
			path = envFile
		}
		script := fmt.Sprintf("test -r %s", fwssh.ShellQuote(path))
		code, _, stderr, err := xexec.RunSSHWithKey(ctx, sshTarget, sshKey, "sh", []string{"-c", script}, "")
		if err != nil {
			return fmt.Errorf("probe %s: %w", path, err)
		}
		switch code {
		case 0:
			return nil
		case 1:
			return fmt.Errorf("probe %s: not readable", path)
		default:
			return fmt.Errorf("probe %s: test -r exited %d: %s", path, code, stderr)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("probe %s: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("probe %s: is a directory", path)
	}
	return nil
}

// readRemoteEnvFileKey reads a single key from <dir>/.edge.env, honoring --dir
// both locally and over SSH. When sshTarget is empty, delegates to
// readEnvFileKey. Returns "" on any read error or missing key — callers that
// need to distinguish the two call probeEdgeEnvFile() first.
func readRemoteEnvFileKey(ctx context.Context, sshTarget, sshKey, dir, envFile, key string) string {
	if strings.TrimSpace(sshTarget) == "" {
		return readEnvFileKey(dir+string(os.PathSeparator)+envFile, key)
	}
	remoteDir := dir
	if strings.TrimSpace(remoteDir) == "" {
		remoteDir = "."
	}
	remotePath := strings.TrimRight(remoteDir, "/") + "/" + envFile
	script := fmt.Sprintf("grep ^%s= %s 2>/dev/null", fwssh.ShellQuote(key), fwssh.ShellQuote(remotePath))
	_, out, _, err := xexec.RunSSHWithKey(ctx, sshTarget, sshKey, "sh", []string{"-c", script}, "")
	if err != nil {
		return ""
	}
	prefix := key + "="
	for ln := range strings.SplitSeq(out, "\n") {
		ln = strings.TrimSpace(ln)
		if v, ok := strings.CutPrefix(ln, prefix); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func newEdgeProvisionCmd() *cobra.Command {
	var sshTarget string
	var sshKey string
	var nodeDomain string
	var poolDomain string
	var nodeName string
	var clusterID string
	var region string
	var email string
	var enrollmentToken string
	var foghornAddr string
	var timeout time.Duration
	var skipPreflight bool
	var hostBaselineFlags edgeHostBaselineFlags
	var registerNode bool
	var forceReenroll bool
	var fetchCert bool
	var manifestPath string
	var clusterManifestPath string
	var parallel int
	var mode string
	var version string
	var onnxProfile string
	var local bool
	var ageKeyFile string
	var dryRun bool
	var noDrain bool
	var telemetryURL string
	var telemetryToken string
	var capabilities []string
	var bandwidthMbps int
	var maxTranscodes int
	var storageCapacityBytes uint64

	cmd := &cobra.Command{
		Use:   "provision",
		Short: "Provision edge node(s) via SSH or locally (preflight, tune, init, enroll)",
		Long: `Provision edge node(s) by SSHing (or locally with --local) and running the full edge setup:
  1. Run preflight checks (Docker, ports, sysctl, limits)
  2. Apply sysctl/limits tuning (optional)
  3. Register node in Quartermaster (triggers DNS sync via Navigator)
  4. Receive enrolled TLS/site config from Foghorn ConfigSeed
  5. Generate and upload edge templates (docker-compose, Caddyfile, .env)
  6. Start edge stack (docker compose up)
  7. Wait for HTTPS readiness

Re-running provision on an enrolled node is the upgrade path: it reuses the
node identity and renders this CLI's edge config. Each enrolled node is first
checked in Ansible check mode; a node without drift is skipped, and nodes
that drifted are applied one at a time (--parallel only applies to fresh
installs). A MistServer binary change goes through its rolling reload and
keeps streams up; a MistServer start-command change or a Caddy unit/env
change is installed and reported as a pending restart, and a Caddyfile change
is reloaded. A MistServer start-time environment change (env file, unit
Environment lines) restarts it, since its rolling reload keeps the old
environment. When the
apply must restart MistServer or Caddy, or recreate the edge container, the
node is set to draining through Foghorn first, the apply waits (up to 10
minutes) until its sessions end, and the prior mode is restored afterwards.
A node that is the only routable node in its cluster, whose control stream
to Foghorn is down, or whose cluster routability cannot be read is applied
in place instead, since its drain could not finish. A node counts as
provisioned only once Helmsman's control stream to Foghorn is connected after
the apply (polled for up to 90 seconds). Enrolled nodes are prechecked
concurrently. --dry-run prints each node's plan and diff, including the drain
or in-place decision, and changes nothing.

Single node example:
  frameworks edge provision --ssh ubuntu@edge-1.example.com \
    --pool-domain edge.media-eu.example.com \
    --node-domain edge-1.media-eu.example.com \
    --node-name edge-us-east-1 \
    --email ops@example.com \
    --fetch-cert

Local (user LaunchAgent, no admin required):
  frameworks edge provision --local --enrollment-token <tok>

Multi-node manifest example:
  frameworks edge provision --manifest edges.yaml --parallel 4`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if bandwidthMbps < 0 {
				return fmt.Errorf("bandwidth_mbps must be non-negative")
			}
			if bandwidthMbps > 0 {
				if _, err := parseCapacityMbps(strconv.Itoa(bandwidthMbps)); err != nil {
					return fmt.Errorf("bandwidth_mbps: %w", err)
				}
			}

			cfg, err := fwcfg.Load()
			if err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}
			rt := fwcfg.GetRuntimeOverrides()
			cliCtx, err := fwcfg.MaybeActiveContext(rt, fwcfg.OSEnv{}, cfg)
			if err != nil {
				return err
			}

			// Check if using manifest mode
			if manifestPath != "" {
				if cmd.Flags().Changed("bandwidth-mbps") {
					return fmt.Errorf("set bandwidth_mbps in the manifest instead of combining --manifest with --bandwidth-mbps")
				}
				if spaceErr := checkLocalSpace(cmd.OutOrStdout()); spaceErr != nil {
					return spaceErr
				}
				return runEdgeProvisionFromManifest(cmd, cliCtx, edgeManifestProvisionOptions{
					ManifestPath:            manifestPath,
					ClusterManifestOverride: clusterManifestPath,
					SSHKey:                  sshKey,
					EnrollmentToken:         enrollmentToken,
					Parallel:                parallel,
					Timeout:                 timeout,
					Mode:                    mode,
					ModeSet:                 cmd.Flags().Changed("mode"),
					Version:                 version,
					VersionSet:              cmd.Flags().Changed("version"),
					ONNXProfile:             onnxProfile,
					AgeKeyFile:              ageKeyFile,
					DryRun:                  dryRun,
					NoDrain:                 noDrain,
					SkipPreflight:           skipPreflight,
					ForceReenroll:           forceReenroll,
					// Manifest edges are platform-managed hosts.
					HostBaseline: func(cfg *provisioner.EdgeProvisionConfig) error {
						return hostBaselineFlags.configure(cmd, cfg, provisioner.HostPolicyManaged)
					},
				})
			}

			if cmd.Flags().Changed("bandwidth-mbps") && cliCtx.Persona != fwcfg.PersonaPlatform {
				return fmt.Errorf("token-only provisioning cannot set bandwidth; after enrollment run %s using an authenticated operator context", edgeCapacityFollowup("<node-id>", bandwidthMbps))
			}
			// Default --cluster-id from context. --foghorn-addr is intentionally
			// NOT defaulted here; the bootstrap branch below must distinguish
			// "operator explicitly passed --foghorn-addr" (debug override → direct
			// dial) from "context happens to have a Foghorn addr" (still → Bridge).
			if clusterID == "" {
				clusterID = cliCtx.ClusterID
			}
			foghornAddrExplicit := cmd.Flags().Changed("foghorn-addr")

			// Single node mode - require ssh target or --local
			isLocal := local || sshTarget == "localhost" || sshTarget == "127.0.0.1"
			if sshTarget == "" && !isLocal {
				return fmt.Errorf("--ssh is required (user@host), --local for this machine, or --manifest for multi-node")
			}
			if spaceErr := checkLocalSpace(cmd.OutOrStdout()); spaceErr != nil {
				return spaceErr
			}

			// Already-enrolled detection: a completed install leaves the
			// rendered env file with the node identity. Reuse it instead of
			// re-running PreRegisterEdge — Foghorn resolves enrolled nodes by
			// fingerprint, so re-presenting a token only churns config files
			// and risks a new node identity. Runs before the flag guards
			// below: an enrolled node neutralizes --register and the token,
			// so contradictory-but-ignorable flag combos must not error.
			var enrollment *provisioner.EdgeEnrollment
			if !forceReenroll {
				var detectErr error
				enrollment, detectErr = detectExistingEdgeEnrollment(cmd.Context(), sshTarget, sshKey, isLocal)
				if detectErr != nil {
					return detectErr
				}
			}
			if enrollment != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Node already enrolled as %s; reusing identity (use --force-reenroll to re-enroll)\n", enrollment.NodeID)
				if enrollmentToken != "" {
					fmt.Fprintln(cmd.OutOrStdout(), "  enrollment token ignored for already-enrolled node")
					enrollmentToken = ""
				}
				if registerNode {
					fmt.Fprintln(cmd.OutOrStdout(), "  --register skipped: node is already registered")
					registerNode = false
				}
				if enrollment.Mode != "" && !cmd.Flags().Changed("mode") {
					mode = enrollment.Mode
				}
			}

			// --register belongs to the manual/admin path. The token path
			// already registers the node via Foghorn's PreRegisterEdge.
			if registerNode && enrollmentToken != "" {
				return fmt.Errorf("--register is for the manual provisioning path; the token path already registers the node via Foghorn")
			}
			if registerNode && cliCtx.Persona != fwcfg.PersonaPlatform {
				return fmt.Errorf("--register requires Quartermaster access; use a platform context for manual node registration")
			}
			if forceReenroll && enrollmentToken == "" && !registerNode {
				return fmt.Errorf("--force-reenroll requires --enrollment-token (or --register to mint one)")
			}

			// PreRegisterEdge: if enrollment token is provided but domain is not,
			// call Foghorn to validate the token and get an assigned domain.
			var preRegNodeID string
			var preRegFoghornAddr string
			var preRegCABundle string
			if enrollment != nil {
				preRegNodeID = enrollment.NodeID
				preRegFoghornAddr = enrollment.FoghornAddr
				if nodeDomain == "" {
					nodeDomain = enrollment.EdgeDomain
				}
				if clusterID == "" {
					clusterID = enrollment.ClusterID
				}
			}
			if enrollmentToken != "" && dryRun {
				fmt.Fprintln(cmd.OutOrStdout(), "Dry-run: skipping pre-registration with the enrollment token")
			}
			if enrollmentToken != "" && !dryRun {
				fmt.Fprintln(cmd.OutOrStdout(), "Pre-registering edge via enrollment token...")
				preRegTarget := sshTarget
				if isLocal {
					preRegTarget = "localhost"
				}
				preferredNodeID := deriveEdgeNodeName(nodeName, "", sshTarget, isLocal)
				var (
					preRegResp *foghornpb.PreRegisterEdgeResponse
					preRegErr  error
				)
				if foghornAddrExplicit && foghornAddr != "" {
					preRegResp, preRegErr = preRegisterEdge(cmd.Context(), foghornAddr, enrollmentToken, preRegTarget, sshKey, preferredNodeID, "")
				} else {
					preRegResp, preRegErr = bootstrapEdgeViaBridge(cmd.Context(), cliCtx, enrollmentToken, preRegTarget, sshKey, preferredNodeID, "")
				}
				if preRegErr != nil {
					return fmt.Errorf("pre-registration failed: %w", preRegErr)
				}
				if nodeDomain == "" {
					nodeDomain = preRegResp.GetEdgeDomain()
				}
				if poolDomain == "" {
					poolDomain = preRegResp.GetPoolDomain()
				}
				preRegNodeID = preRegResp.GetNodeId()
				preRegFoghornAddr = preRegResp.GetFoghornGrpcAddr()
				preRegCABundle = string(preRegResp.GetInternalCaBundle())
				if telemetry := preRegResp.GetTelemetry(); telemetry != nil && telemetry.GetEnabled() {
					telemetryURL = telemetry.GetWriteUrl()
					telemetryToken = telemetry.GetBearerToken()
				}
				if nodeName == "" {
					nodeName = preRegNodeID
				}
				if clusterID == "" {
					clusterID = preRegResp.GetClusterId()
				}
				if clusterID == "" {
					clusterID = preRegResp.GetClusterSlug()
				}
				fmt.Fprintf(cmd.OutOrStdout(), "  Assigned domain: %s\n", nodeDomain)
				fmt.Fprintf(cmd.OutOrStdout(), "  Pool domain: %s\n", poolDomain)
				fmt.Fprintf(cmd.OutOrStdout(), "  Node ID: %s\n", preRegNodeID)
				fmt.Fprintf(cmd.OutOrStdout(), "  Cluster: %s\n", preRegResp.GetClusterSlug())
			}

			// Generate a node ID if pre-registration didn't provide one
			if preRegNodeID == "" {
				b := make([]byte, 6)
				_, _ = rand.Read(b)
				preRegNodeID = hex.EncodeToString(b)
			}

			if poolDomain == "" && nodeDomain == "" {
				return fmt.Errorf("at least one of --pool-domain or --node-domain is required (or use --enrollment-token for auto-assignment)")
			}

			primaryDomain := firstNonEmpty(nodeDomain, poolDomain)

			// Default node name from SSH target, domain, or hostname
			if nodeName == "" {
				nodeName = deriveEdgeNodeName("", nodeDomain, sshTarget, isLocal)
				if nodeName == "" {
					nodeName = preRegNodeID
				}
			}

			targetLabel := sshTarget
			if isLocal {
				targetLabel = "localhost"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Provisioning edge node: %s (%s mode)\n", targetLabel, mode)
			fmt.Fprintf(cmd.OutOrStdout(), "  Node name: %s\n", nodeName)
			fmt.Fprintf(cmd.OutOrStdout(), "  Pool domain: %s\n", poolDomain)
			fmt.Fprintf(cmd.OutOrStdout(), "  Node domain: %s\n", nodeDomain)

			// Build EdgeProvisionConfig and delegate to EdgeProvisioner.
			// Order: pre-reg response (authoritative when token bootstrap ran) →
			// explicit --foghorn-addr → context default. The provisioner needs an
			// addr to plant in FOGHORN_CONTROL_ADDR for Helmsman's first dial.
			foghornGRPC := preRegFoghornAddr
			if foghornGRPC == "" {
				foghornGRPC = foghornAddr
			}
			if foghornGRPC == "" {
				foghornGRPC = cliCtx.Endpoints.FoghornGRPCAddr
			}
			if !edgeFoghornUsesInternalCA(foghornGRPC) {
				preRegCABundle = ""
			}

			var host inventory.Host
			var darwinDomain provisioner.DarwinDomain
			if isLocal {
				host = inventory.Host{
					ExternalIP: "localhost",
					User:       os.Getenv("USER"),
				}
				darwinDomain = provisioner.DomainUser
				if !cmd.Flags().Changed("mode") {
					// Local installs default to native launchd (no Docker
					// Desktop dependency); an explicit --mode container is
					// honored.
					mode = "native"
					fmt.Fprintln(cmd.OutOrStdout(), "  local install defaults to native mode; pass --mode container for the single edge image")
				}
				fmt.Fprintln(cmd.OutOrStdout(), "  launchd domain: user (no admin required)")
			} else {
				host = sshTargetToHost(sshTarget)
				darwinDomain = provisioner.DomainSystem
			}

			epConfig := provisioner.EdgeProvisionConfig{
				Mode:            mode,
				NodeName:        nodeName,
				NodeDomain:      nodeDomain,
				PoolDomain:      poolDomain,
				ClusterID:       clusterID,
				Region:          region,
				Email:           email,
				EnrollmentToken: enrollmentToken,
				FoghornGRPCAddr: foghornGRPC,
				NodeID:          preRegNodeID,
				CABundlePEM:     preRegCABundle,
				TelemetryURL:    telemetryURL,
				TelemetryToken:  telemetryToken,
				Capabilities:    capabilities,
				MaxTranscodes:   maxTranscodes,
				StorageBytes:    storageCapacityBytes,
				SkipPreflight:   skipPreflight,
				Timeout:         timeout,
				Version:         version,
				ONNXProfile:     onnxProfile,
				DarwinDomain:    darwinDomain,
				AlreadyEnrolled: enrollment != nil,
				ForceReenroll:   forceReenroll,
			}
			// A platform operator's edge is a managed host; a token-based
			// provision by anyone else installs on the operator's own machine.
			hostPolicy := provisioner.HostPolicySelfhosted
			if cliCtx.Persona == fwcfg.PersonaPlatform {
				hostPolicy = provisioner.HostPolicyManaged
			}
			if err := hostBaselineFlags.configure(cmd, &epConfig, hostPolicy); err != nil {
				return err
			}
			if dryRun && (registerNode || fetchCert) {
				fmt.Fprintln(cmd.OutOrStdout(), "  dry-run: Quartermaster registration and certificate fetch are skipped")
			}
			if (registerNode || fetchCert) && !dryRun {
				epConfig.BeforeInstall = func(ctx context.Context, cfg *provisioner.EdgeProvisionConfig) error {
					if registerNode {
						fmt.Fprintln(cmd.OutOrStdout(), "  - Preparing Quartermaster enrollment")
						externalIP := resolveEdgeExternalIP(ctx, sshTarget, sshKey, "")
						mintedToken, errRegister := registerEdgeNode(cmd, cliCtx, sshKey, nodeName, clusterID, externalIP, region)
						if errRegister != nil {
							return fmt.Errorf("node registration failed: %w", errRegister)
						}
						if strings.TrimSpace(cfg.EnrollmentToken) == "" {
							cfg.EnrollmentToken = mintedToken
						}
						if err := populateEdgePreRegistration(ctx, cmd, cliCtx, cfg, sshTarget, sshKey, externalIP); err != nil {
							return err
						}
					}
					if fetchCert {
						fmt.Fprintln(cmd.OutOrStdout(), "  - Fetching TLS certificate from Navigator")
						if email == "" {
							return fmt.Errorf("--email is required when using --fetch-cert")
						}
						certPEM, keyPEM, certErr := fetchCertFromNavigator(cmd, cliCtx, primaryDomain, email)
						if certErr != nil {
							return fmt.Errorf("certificate fetch failed: %w", certErr)
						}
						cfg.CertPEM = certPEM
						cfg.KeyPEM = keyPEM
					}
					return nil
				}
			}

			runningMode := mode
			if enrollment != nil && enrollment.Mode != "" {
				runningMode = enrollment.Mode
			}
			node := newProvisionedEdgeNode(cmd.OutOrStdout(), nodeName, host, epConfig, sshTarget, sshKey, runningMode, enrollment != nil, edgeControlAccessFor(cliCtx))
			if cmd.Flags().Changed("bandwidth-mbps") && cliCtx.Persona == fwcfg.PersonaPlatform {
				selector := epConfig.NodeID
				if selector == "" {
					selector = epConfig.NodeName
				}
				node.CommitCapacity = provisionedCapacityCommit(cmd.OutOrStdout(), edgeControlAccessFor(cliCtx), epConfig.ClusterID, selector, bandwidthMbps)
			}

			results := runEdgeRolloutWith(cmd.Context(), cmd.OutOrStdout(), []edgeRolloutNode{node}, 1, dryRun, noDrain)
			if err := summarizeEdgeRollout(cmd.OutOrStdout(), results, dryRun); err != nil {
				return err
			}
			if dryRun || results[0].Action == edgeActionSkip {
				return nil
			}

			ux.Success(cmd.OutOrStdout(), fmt.Sprintf("Edge node provisioned at https://%s", primaryDomain))
			sshSuffix := ""
			if strings.TrimSpace(sshTarget) != "" {
				sshSuffix = " --ssh " + sshTarget
			}
			ux.PrintNextSteps(cmd.OutOrStdout(), []ux.NextStep{
				{Cmd: "frameworks edge status" + sshSuffix, Why: "Confirm services are running and HTTPS is healthy."},
				{Cmd: "frameworks edge doctor", Why: "Run diagnostics on the node if anything looks off."},
			})
			return nil
		},
	}

	cmd.Flags().StringVar(&sshTarget, "ssh", "", "SSH target (user@host, required)")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	cmd.Flags().StringVar(&poolDomain, "pool-domain", "", "Edge pool domain (e.g., edge.media-eu.example.com)")
	cmd.Flags().StringVar(&nodeDomain, "node-domain", "", "Individual node domain (e.g., edge-1.media-eu.example.com)")
	cmd.Flags().StringVar(&nodeName, "node-name", "", "Node name for registration (default: derived from domain/ssh)")
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "Cluster ID for node registration")
	cmd.Flags().StringVar(&region, "region", "", "Region for node registration (e.g., us-east-1)")
	cmd.Flags().StringVar(&email, "email", "", "ACME email for certificate issuance")
	cmd.Flags().StringVar(&enrollmentToken, "enrollment-token", "", "enrollment token issued by FrameWorks for node bootstrap")
	cmd.Flags().StringVar(&foghornAddr, "foghorn-addr", "", "Foghorn gRPC address (host:port, or a comma-separated list of the cell's Foghorn instances) for PreRegisterEdge and the rendered FOGHORN_CONTROL_ADDR")
	cmd.Flags().DurationVar(&timeout, "timeout", 3*time.Minute, "Timeout for HTTPS readiness")
	cmd.Flags().BoolVar(&skipPreflight, "skip-preflight", false, "Skip preflight checks")
	hostBaselineFlags.register(cmd)
	cmd.Flags().BoolVar(&registerNode, "register", false, "Register node in Quartermaster (DNS synced by Navigator reconciler)")
	cmd.Flags().BoolVar(&forceReenroll, "force-reenroll", false, "Re-enroll an already-provisioned node (requires --enrollment-token; re-renders write-once bootstrap files)")
	cmd.Flags().BoolVar(&fetchCert, "fetch-cert", false, "Fetch TLS certificate from Navigator (DNS-01 challenge)")
	cmd.Flags().StringVar(&manifestPath, "manifest", "", "Path to edge manifest file (edges.yaml) for multi-node provisioning")
	cmd.Flags().StringVar(&clusterManifestPath, "cluster-manifest", "", "Path to cluster manifest used for platform SERVICE_TOKEN in edge manifest mode")
	cmd.Flags().IntVar(&parallel, "parallel", 1, "Number of fresh nodes to install in parallel (manifest mode); enrolled nodes are always applied one at a time")
	cmd.Flags().StringVar(&mode, "mode", "container", "Deployment mode: container (single edge image) or native (systemd/launchd); 'docker' is a deprecated alias for container")
	cmd.Flags().StringVar(&version, "version", "", "Platform version for binary resolution (e.g., stable, v1.2.3)")
	cmd.Flags().StringVar(&onnxProfile, "onnx-profile", "auto", "MistServer ONNX profile: auto, cpu, coreml, cuda, tensorrt, or openvino")
	cmd.Flags().BoolVar(&local, "local", false, "Provision this machine as a user LaunchAgent (no admin required, macOS only)")
	cmd.Flags().StringVar(&ageKeyFile, "age-key", "", "Path to age private key for SOPS-encrypted host files (default: $SOPS_AGE_KEY_FILE)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Check every node in Ansible check mode and print its plan and diff; change nothing")
	cmd.Flags().BoolVar(&noDrain, "no-drain", false, "Apply a change that restarts media services without draining the node first, even when another node could take its sessions; its live sessions reconnect")
	cmd.Flags().StringSliceVar(&capabilities, "capability", nil, "Edge capability to enable (repeatable: ingest, edge, storage, processing)")
	cmd.Flags().IntVar(&bandwidthMbps, "bandwidth-mbps", 0, "Operator-owned budget for both directions in decimal Mbit/s (0 restores defaults; written through the API)")
	cmd.Flags().IntVar(&maxTranscodes, "max-transcodes", 0, "Maximum local transcodes for Helmsman to report")
	cmd.Flags().Uint64Var(&storageCapacityBytes, "storage-capacity-bytes", 0, "Local storage capacity limit for Helmsman to report")

	return cmd
}

// edgeManifestProvisionOptions are the inputs of a manifest-mode edge
// provision. ModeSet and VersionSet say whether Mode and Version override the
// manifest's mode and channel.
type edgeManifestProvisionOptions struct {
	ManifestPath            string
	ClusterManifestOverride string
	SSHKey                  string
	EnrollmentToken         string
	Parallel                int
	Timeout                 time.Duration
	Mode                    string
	ModeSet                 bool
	Version                 string
	VersionSet              bool
	ONNXProfile             string
	AgeKeyFile              string
	DryRun                  bool
	NoDrain                 bool
	SkipPreflight           bool
	ForceReenroll           bool
	// HostBaseline sets each node's host baseline fields.
	HostBaseline func(*provisioner.EdgeProvisionConfig) error
}

// runEdgeProvisionFromManifest provisions multiple edge nodes from a manifest file
func runEdgeProvisionFromManifest(cmd *cobra.Command, cliCtx fwcfg.Context, opts edgeManifestProvisionOptions) error {
	manifestPath, ageKeyFile, dryRun, parallel := opts.ManifestPath, opts.AgeKeyFile, opts.DryRun, opts.Parallel
	// Load manifest (with host inventory merge if hosts_file is set)
	manifest, err := inventory.LoadEdgeWithHosts(manifestPath, ageKeyFile)
	if err != nil {
		return fmt.Errorf("failed to load manifest: %w", err)
	}
	effectiveVersion := manifest.Channel
	if opts.VersionSet {
		effectiveVersion = opts.Version
	}
	modeFor := func(node inventory.EdgeNode) string {
		if opts.ModeSet {
			return opts.Mode
		}
		return node.ResolvedMode(manifest.Mode)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Loaded edge manifest with %d nodes\n", len(manifest.Nodes))
	fmt.Fprintf(cmd.OutOrStdout(), "  Pool domain: %s\n", manifest.PoolDomain)
	fmt.Fprintf(cmd.OutOrStdout(), "  Root domain: %s\n", manifest.RootDomain)
	fmt.Fprintf(cmd.OutOrStdout(), "  Parallelism: %d\n", parallel)

	// Dry-run: show plan and exit without provisioning
	if dryRun {
		fmt.Fprintf(cmd.OutOrStdout(), "\nDry-run mode — no changes will be made.\n")
		if effectiveVersion == "" {
			fmt.Fprintf(cmd.OutOrStdout(), "  Release selector: (none — native mode will fail without --version or channel)\n")
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "  Release selector: %s\n", effectiveVersion)
		}
		for _, node := range manifest.Nodes {
			nodeMode := modeFor(node)
			clusterID := node.ResolvedCluster(manifest.ClusterID)
			nodeDomain := edgeManifestNodeDomain(manifest.RootDomain, clusterID, node.Subdomain)
			fmt.Fprintf(cmd.OutOrStdout(), "  Node: %-20s SSH: %-30s Region: %-12s Mode: %s\n",
				node.Name, node.SSH, node.Region, nodeMode)
			if nodeDomain != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "    Domain: %s\n", nodeDomain)
			}
			caps := node.ResolvedCapabilities(manifest.Capabilities)
			if bw := node.ResolvedBandwidthMbps(manifest.BandwidthMbps); bw != nil || len(caps) > 0 {
				budget := "unchanged"
				if bw != nil {
					budget = strconv.Itoa(*bw)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "    Capacity: bandwidth_mbps=%s capabilities=%s\n", budget, strings.Join(caps, ","))
			}
		}
		fmt.Fprintln(cmd.OutOrStdout(), "\nRunning remote dry-run checks...")
	}
	if manifest.FetchCert {
		fmt.Fprintln(cmd.OutOrStdout(), "Note: fetch_cert is ignored for edge manifests; enrolled edge TLS is delivered by Foghorn ConfigSeed.")
	}

	if parallel < 1 {
		parallel = 1
	}
	if parallel > len(manifest.Nodes) {
		parallel = len(manifest.Nodes)
	}

	controlCtx := cliCtx
	controlCABundlePEM := ""
	clusterManifestPath := ""
	var clusterManifest *inventory.Manifest
	needsControlPlane := edgeManifestNeedsControlPlane(manifest)
	hasExplicitClusterManifest := strings.TrimSpace(opts.ClusterManifestOverride) != "" || strings.TrimSpace(manifest.ClusterManifest) != ""
	if needsControlPlane || hasExplicitClusterManifest {
		var ctxErr error
		clusterManifestPath, ctxErr = resolveEdgeClusterManifestPath(manifestPath, manifest, opts.ClusterManifestOverride)
		if ctxErr != nil {
			return ctxErr
		}
		if needsControlPlane {
			var resolvedCtx fwcfg.Context
			var caBundlePEM string
			resolvedCtx, caBundlePEM, ctxErr = edgeManifestControlPlaneContext(cmd.Context(), cliCtx, clusterManifestPath, ageKeyFile)
			if ctxErr != nil {
				return ctxErr
			}
			controlCtx = resolvedCtx
			controlCABundlePEM = caBundlePEM
		}
		clusterManifest, ctxErr = inventory.LoadWithHosts(clusterManifestPath, ageKeyFile)
		if ctxErr != nil {
			return fmt.Errorf("load cluster manifest for edge telemetry: %w", ctxErr)
		}
	}
	if !dryRun && needsControlPlane && clusterManifestPath != "" {
		if err := syncEdgeManifestReleaseTarget(cmd, clusterManifestPath, ageKeyFile, effectiveVersion, opts.VersionSet); err != nil {
			return err
		}
	}

	// Every node is resolved (enrollment detection, pre-registration of fresh
	// nodes) before anything is applied, so the rollout can precheck all live
	// nodes first and order the applies.
	var nodes []edgeRolloutNode
	var prepareFailures []edgeRolloutResult
	for _, n := range manifest.Nodes {
		poolDomain := manifest.PoolDomain
		clusterID := n.ResolvedCluster(manifest.ClusterID)
		nodeDomain := edgeManifestNodeDomain(manifest.RootDomain, clusterID, n.Subdomain)
		fmt.Fprintf(cmd.OutOrStdout(), "\n[%s] Resolving node...\n", n.Name)

		token := opts.EnrollmentToken
		if token == "" {
			token = manifest.EnrollmentToken
		}
		nodeMode := modeFor(n)
		nodeTelemetryURL := edgeManifestTelemetryWriteURL(manifest, clusterManifest, clusterID)
		pinnedFoghornAddr := edgeManifestNodePinnedFoghornAddr(n)
		cellFoghornAddr := edgeManifestFoghornGRPCAddr(manifest.RootDomain, clusterID)
		node, err := prepareManifestEdgeNode(cmd, controlCtx, n.SSH, opts.SSHKey, n.Name, nodeDomain, poolDomain, clusterID, n.Region, manifest.Email, token, n.ExternalIP, false, n.RegisterQM, opts.SkipPreflight, opts.Timeout, nodeMode, effectiveVersion, opts.ONNXProfile, pinnedFoghornAddr, cellFoghornAddr, n.FoghornTLSServerName, controlCABundlePEM, nodeTelemetryURL, "", n.TelemetryAddress, n.ResolvedCapabilities(manifest.Capabilities), n.ResolvedMaxTranscodes(manifest.MaxTranscodes), n.ResolvedStorageBytes(manifest.StorageBytes), dryRun, opts.ForceReenroll, func(cfg *provisioner.EdgeProvisionConfig) error {
			cfg.DNS = n.DNS
			cfg.HostPins = n.HostPins
			if opts.HostBaseline != nil {
				return opts.HostBaseline(cfg)
			}
			return nil
		})
		if err != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "[%s] FAILED: %v\n", n.Name, err)
			prepareFailures = append(prepareFailures, edgeRolloutResult{Name: n.Name, Err: err})
			continue
		}
		node.CommitCapacity = manifestCapacityCommit(cmd.OutOrStdout(), edgeControlAccessFor(controlCtx), clusterID, n, manifest)

		nodes = append(nodes, node)
	}

	results := runEdgeRolloutWith(cmd.Context(), cmd.OutOrStdout(), nodes, parallel, dryRun, opts.NoDrain)
	summaryErr := summarizeEdgeRollout(cmd.OutOrStdout(), append(results, prepareFailures...), dryRun)
	return summaryErr
}

func edgeManifestNeedsControlPlane(manifest *inventory.EdgeManifest) bool {
	if manifest == nil {
		return false
	}
	for _, node := range manifest.Nodes {
		if node.RegisterQM {
			return true
		}
	}
	return false
}

func syncEdgeManifestReleaseTarget(cmd *cobra.Command, clusterManifestPath, ageKeyFile, selector string, explicitVersion bool) error {
	clusterManifestPath = strings.TrimSpace(clusterManifestPath)
	if clusterManifestPath == "" {
		return nil
	}
	manifest, err := inventory.LoadWithHosts(clusterManifestPath, ageKeyFile)
	if err != nil {
		return fmt.Errorf("load cluster manifest for edge release target sync: %w", err)
	}
	rc := &resolvedCluster{
		Manifest:     manifest,
		ManifestPath: clusterManifestPath,
		AgeKey:       ageKeyFile,
		Source:       inventory.SourceManifestFlag,
		ReleaseRepos: edgeManifestReleaseRepositories(clusterManifestPath),
	}
	syncTarget := syncClusterEdgeReleaseTargetFollowing
	if explicitVersion {
		syncTarget = syncClusterEdgeReleaseTargetFromGitOps
	}
	if err := syncTarget(cmd, rc, selector, nil); err != nil {
		return fmt.Errorf("sync edge release target before edge install: %w", err)
	}
	return nil
}

func edgeManifestReleaseRepositories(clusterManifestPath string) []string {
	var repos []string
	if root := findGitopsRootFromManifest(clusterManifestPath); root != "" {
		repos = append(repos, root)
	}
	repos = append(repos, fwgitops.DefaultRepository)
	return repos
}

func resolveEdgeClusterManifestPath(edgeManifestPath string, manifest *inventory.EdgeManifest, override string) (string, error) {
	raw := strings.TrimSpace(override)
	if raw == "" && manifest != nil {
		raw = strings.TrimSpace(manifest.ClusterManifest)
	}
	if raw != "" {
		if !filepath.IsAbs(raw) {
			raw = filepath.Join(filepath.Dir(edgeManifestPath), raw)
		}
		if _, err := os.Stat(raw); err != nil {
			return "", fmt.Errorf("edge cluster manifest %s is unavailable: %w", raw, err)
		}
		return raw, nil
	}

	fallback := filepath.Join(filepath.Dir(edgeManifestPath), "cluster.yaml")
	if _, err := os.Stat(fallback); err != nil {
		return "", fmt.Errorf("edge manifest needs control-plane access; set --cluster-manifest or cluster_manifest because fallback %s is unavailable: %w", fallback, err)
	}
	return fallback, nil
}

func edgeManifestControlPlaneContext(ctx context.Context, base fwcfg.Context, clusterManifestPath, ageKeyFile string) (fwcfg.Context, string, error) {
	if base.Persona == fwcfg.PersonaPlatform && base.Gitops != nil && strings.TrimSpace(clusterManifestPath) == "" {
		cfg, err := fwcfg.Load()
		if err != nil {
			return fwcfg.Context{}, "", err
		}
		token, err := platformauth.ResolveManifestServiceToken(ctx, base, cfg)
		if err != nil {
			return fwcfg.Context{}, "", err
		}
		base.Auth = fwcfg.Auth{ServiceToken: token}
		caBundlePEM, err := edgeManifestControlPlaneCABundle(ctx, base)
		return base, caBundlePEM, err
	}

	// The cluster manifest may belong to another platform than base, so
	// nothing base saved (endpoints, cluster scope, system tenant) carries over.
	derived := fwcfg.Context{
		Name:       firstNonEmpty(base.Name, "edge-manifest"),
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeSSH,
		Endpoints:  fwcfg.DefaultEndpoints(),
		Gitops: &fwcfg.Gitops{
			Source:       fwcfg.GitopsManifest,
			ManifestPath: clusterManifestPath,
			AgeKeyPath:   ageKeyFile,
		},
	}
	cfg, err := fwcfg.Load()
	if err != nil {
		return fwcfg.Context{}, "", err
	}
	token, err := platformauth.ResolveManifestServiceToken(ctx, derived, cfg)
	if err != nil {
		return fwcfg.Context{}, "", err
	}
	derived.Auth = fwcfg.Auth{ServiceToken: token}
	caBundlePEM, err := edgeManifestControlPlaneCABundle(ctx, derived)
	return derived, caBundlePEM, err
}

func edgeManifestControlPlaneCABundle(ctx context.Context, ctxCfg fwcfg.Context) (string, error) {
	cfg, err := fwcfg.Load()
	if err != nil {
		return "", err
	}
	rm, err := inventory.ResolveManifestSource(inventory.ResolveInput{
		Env:         fwcfg.MapEnv{},
		Context:     ctxCfg,
		GitHubCfg:   cfg.GitHub,
		GithubFetch: fwgitops.NewGithubAppFetcher(),
		Stdout:      io.Discard,
		Ctx:         ctx,
	})
	if err != nil {
		return "", fmt.Errorf("resolve cluster manifest for edge control-plane CA: %w", err)
	}
	defer func() {
		if rm.Cleanup != nil {
			rm.Cleanup()
		}
	}()
	manifest, err := inventory.LoadWithHosts(rm.Path, rm.AgeKey)
	if err != nil {
		return "", fmt.Errorf("load cluster manifest for edge control-plane CA: %w", err)
	}
	if !internalPKIBootstrapRequired(manifest) {
		return "", nil
	}
	sharedEnv, err := inventory.LoadSharedEnv(manifest, filepath.Dir(rm.Path), rm.AgeKey)
	if err != nil {
		return "", fmt.Errorf("load cluster env_files for edge control-plane CA: %w", err)
	}
	pki, err := loadInternalPKIBootstrap(sharedEnv, filepath.Dir(rm.Path))
	if err != nil {
		return "", fmt.Errorf("load internal PKI bootstrap material for edge control-plane CA: %w", err)
	}
	return pki.CABundlePEM, nil
}

// edgeManifestNodeFoghornAddr is the FOGHORN_CONTROL_ADDR rendered for a
// manifest node: its pinned foghorn_addr list, or else the cell's public
// Foghorn name, which resolves to every Foghorn instance of the cell.
// Helmsman fails over between the entries and between the addresses a name
// resolves to.
func edgeManifestNodeFoghornAddr(node inventory.EdgeNode, rootDomain, clusterID string) string {
	return firstNonEmpty(edgeManifestNodePinnedFoghornAddr(node), edgeManifestFoghornGRPCAddr(rootDomain, clusterID))
}

// edgeManifestNodePinnedFoghornAddr is the node's foghorn_addr list, or empty
// when the manifest pins none.
func edgeManifestNodePinnedFoghornAddr(node inventory.EdgeNode) string {
	if addrs, err := inventory.ParseFoghornAddrs(node.FoghornAddr); err == nil {
		return strings.Join(addrs, ",")
	}
	return ""
}

// manifestEdgeFoghornAddr picks FOGHORN_CONTROL_ADDR for a manifest node. A
// pinned foghorn_addr wins: it exists for networks where the cell's public
// Foghorn name does not resolve, which is the name pre-registration answers
// with. Then pre-registration's answer, the derived cell name, the address
// the node was enrolled with, and the context's endpoint.
func manifestEdgeFoghornAddr(pinned, preRegistered, cellName, enrolled, contextAddr string) string {
	return firstNonEmpty(pinned, preRegistered, cellName, enrolled, contextAddr)
}

func edgeManifestFoghornGRPCAddr(rootDomain, clusterID string) string {
	rootDomain = strings.Trim(strings.TrimSpace(rootDomain), ".")
	clusterID = pkgdns.SanitizeLabel(strings.TrimSpace(clusterID))
	if rootDomain == "" || clusterID == "" {
		return ""
	}
	return fmt.Sprintf("foghorn.%s.%s:%d", clusterID, rootDomain, foghornExternalGRPCPort)
}

func edgeManifestTelemetryWriteURL(manifest *inventory.EdgeManifest, clusterManifest *inventory.Manifest, clusterID string) string {
	if manifest == nil || clusterManifest == nil {
		return ""
	}
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return ""
	}
	vmauth, ok := clusterManifest.Observability["vmauth"]
	if !ok || !vmauth.Enabled {
		return ""
	}
	covered := false
	for _, telemetryCluster := range clusterderive.LogicalServiceClusterIDs("vmauth", vmauth, clusterManifest) {
		if strings.TrimSpace(telemetryCluster) == clusterID {
			covered = true
			break
		}
	}
	if !covered {
		return ""
	}
	rootDomain := strings.Trim(strings.TrimSpace(manifest.RootDomain), ".")
	if rootDomain == "" {
		return ""
	}
	clusterScope := pkgdns.SanitizeLabel(clusterID) + "." + rootDomain
	fqdn, ok := pkgdns.ServiceFQDN("telemetry", clusterScope)
	if !ok || fqdn == "" {
		return ""
	}
	return "https://" + fqdn + "/api/v1/write"
}

// edgeFoghornUsesInternalCA reports whether any entry of a Foghorn control
// address is verified against the internal CA, which decides whether the
// edge gets the CA bundle.
func edgeFoghornUsesInternalCA(addr string) bool {
	for entry := range strings.SplitSeq(addr, ",") {
		if edgeFoghornEntryUsesInternalCA(entry) {
			return true
		}
	}
	return false
}

func edgeFoghornEntryUsesInternalCA(addr string) bool {
	host := strings.TrimSpace(addr)
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if net.ParseIP(host) != nil {
		return true
	}
	if host == "foghorn.internal" || strings.HasSuffix(host, ".internal") || host == "foghorn" {
		return true
	}
	return false
}

func edgeFoghornEndpointUsesInternalCA(addr, tlsServerName string) bool {
	if strings.TrimSpace(tlsServerName) != "" {
		return edgeFoghornUsesInternalCA(tlsServerName)
	}
	return edgeFoghornUsesInternalCA(addr)
}

func edgeManifestNodeDomain(rootDomain, clusterID, subdomain string) string {
	rootDomain = strings.Trim(strings.TrimSpace(rootDomain), ".")
	clusterID = strings.TrimSpace(clusterID)
	if clusterID != "" {
		clusterID = pkgdns.SanitizeLabel(clusterID)
	}
	label := strings.Trim(strings.TrimSpace(subdomain), ".")
	if label == "" || rootDomain == "" {
		return ""
	}
	if strings.Contains(label, ".") {
		return label
	}
	if clusterID == "" {
		return label + "." + rootDomain
	}
	return label + "." + clusterID + "." + rootDomain
}

func applyEdgePreRegistrationConfig(cfg *provisioner.EdgeProvisionConfig, resp *foghornpb.PreRegisterEdgeResponse) {
	if cfg == nil || resp == nil {
		return
	}
	if cfg.NodeID == "" {
		cfg.NodeID = resp.GetNodeId()
	}
	if cfg.NodeName == "" {
		cfg.NodeName = resp.GetNodeId()
	}
	if cfg.NodeDomain == "" {
		cfg.NodeDomain = resp.GetEdgeDomain()
	}
	if cfg.PoolDomain == "" {
		cfg.PoolDomain = resp.GetPoolDomain()
	}
	if cfg.ClusterID == "" {
		cfg.ClusterID = firstNonEmpty(resp.GetClusterId(), resp.GetClusterSlug())
	}
	if cfg.FoghornGRPCAddr == "" {
		cfg.FoghornGRPCAddr = resp.GetFoghornGrpcAddr()
	}
	if cfg.CABundlePEM == "" && edgeFoghornEndpointUsesInternalCA(cfg.FoghornGRPCAddr, cfg.FoghornGRPCTLSServerName) {
		cfg.CABundlePEM = string(resp.GetInternalCaBundle())
	}
	if telemetry := resp.GetTelemetry(); telemetry != nil && telemetry.GetEnabled() {
		if cfg.TelemetryURL == "" {
			cfg.TelemetryURL = telemetry.GetWriteUrl()
		}
		cfg.TelemetryToken = telemetry.GetBearerToken()
	}
}

func populateEdgePreRegistration(ctx context.Context, cmd *cobra.Command, cliCtx fwcfg.Context, cfg *provisioner.EdgeProvisionConfig, sshTarget, sshKey, knownExternalIP string) error {
	if cfg == nil || strings.TrimSpace(cfg.EnrollmentToken) == "" {
		return nil
	}
	if strings.TrimSpace(cfg.TelemetryURL) != "" && strings.TrimSpace(cfg.TelemetryToken) != "" {
		return nil
	}

	preferredNodeID := firstNonEmpty(cfg.NodeID, canonicalEdgeNodeID(cfg.NodeName), cfg.NodeName)
	var (
		resp *foghornpb.PreRegisterEdgeResponse
		err  error
	)
	if strings.TrimSpace(cliCtx.Endpoints.BridgeURL) != "" {
		fmt.Fprintln(cmd.OutOrStdout(), "    Pre-registering edge via Bridge bootstrap")
		bridgeCtx, bridgeCancel := context.WithTimeout(ctx, 75*time.Second)
		resp, err = bootstrapEdgeViaBridge(bridgeCtx, cliCtx, cfg.EnrollmentToken, sshTarget, sshKey, preferredNodeID, knownExternalIP)
		bridgeCancel()
	}
	if resp == nil && err != nil && strings.TrimSpace(cfg.FoghornGRPCAddr) == "" {
		return fmt.Errorf("pre-registration failed: %w", err)
	}
	if resp == nil && strings.TrimSpace(cfg.FoghornGRPCAddr) != "" {
		if err != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "    Bridge pre-registration failed, trying Foghorn directly: %v\n", err)
		} else {
			fmt.Fprintln(cmd.OutOrStdout(), "    Pre-registering edge via Foghorn")
		}
		resp, err = preRegisterEdgeWithCA(ctx, cfg.FoghornGRPCAddr, cfg.EnrollmentToken, sshTarget, sshKey, preferredNodeID, knownExternalIP, cfg.CABundlePEM, cfg.FoghornGRPCTLSServerName)
	}
	if err != nil {
		return fmt.Errorf("pre-registration failed: %w", err)
	}
	applyEdgePreRegistrationConfig(cfg, resp)
	if strings.TrimSpace(cfg.TelemetryURL) != "" && strings.TrimSpace(cfg.TelemetryToken) == "" {
		return fmt.Errorf("edge telemetry write URL resolved but Foghorn did not issue a bearer token")
	}
	return nil
}

// prepareManifestEdgeNode resolves one manifest node for the rollout:
// enrollment detection, pre-registration of a fresh node, and the
// EdgeProvisionConfig its apply uses. knownExternalIP, when non-empty, is the
// canonical IP from the manifest's hosts inventory; it bypasses the remote
// ifconfig.me probe in both the preregistration and Quartermaster
// registration paths.
func prepareManifestEdgeNode(cmd *cobra.Command, cliCtx fwcfg.Context, sshTarget, sshKey, nodeName, nodeDomain, poolDomain, clusterID, region, email, enrollmentToken, knownExternalIP string, fetchCert, registerNode, skipPreflight bool, timeout time.Duration, mode, version, onnxProfile, pinnedFoghornAddr, cellFoghornAddr, foghornGRPCTLSServerName, caBundlePEM, telemetryURL, telemetryToken, telemetryAddress string, capabilities []string, maxTranscodes int, storageCapacityBytes uint64, dryRun, forceReenroll bool, hostBaseline func(*provisioner.EdgeProvisionConfig) error) (edgeRolloutNode, error) {
	// Already-enrolled detection: reuse the identity a completed install
	// left on the host instead of re-running PreRegisterEdge (Foghorn
	// resolves enrolled nodes by fingerprint; a re-presented token only
	// churns config files and risks a new node identity). Runs before the
	// register_qm guards below: an enrolled node neutralizes register_qm and
	// the token, so contradictory-but-ignorable combos must not error. The
	// probe is read-only, so dry-runs use it too and check against the
	// node's real identity.
	var enrollment *provisioner.EdgeEnrollment
	if !forceReenroll {
		var detectErr error
		enrollment, detectErr = detectExistingEdgeEnrollment(cmd.Context(), sshTarget, sshKey, false)
		if detectErr != nil {
			return edgeRolloutNode{}, detectErr
		}
	}
	var enrolledNodeID string
	var enrolledFoghornAddr string
	if enrollment != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  - Node already enrolled as %s; reusing identity (use --force-reenroll to re-enroll)\n", enrollment.NodeID)
		enrolledNodeID = enrollment.NodeID
		enrollmentToken = ""
		if registerNode {
			fmt.Fprintln(cmd.OutOrStdout(), "  - register_qm skipped: node is already registered")
			registerNode = false
		}
		if nodeDomain == "" {
			nodeDomain = enrollment.EdgeDomain
		}
		if clusterID == "" {
			clusterID = enrollment.ClusterID
		}
		enrolledFoghornAddr = enrollment.FoghornAddr
	}

	// Same --register guards the single-node provision RunE applies. Manifest
	// mode reaches this helper without going through that RunE, so duplicate
	// the contract here to keep the rule single-source.
	if registerNode && enrollmentToken != "" && !dryRun {
		return edgeRolloutNode{}, fmt.Errorf("register_qm is for the manual provisioning path; the token path already registers the node via Foghorn")
	}
	if registerNode && cliCtx.Persona != fwcfg.PersonaPlatform && !dryRun {
		return edgeRolloutNode{}, fmt.Errorf("register_qm requires Quartermaster access; use a platform context for manual node registration")
	}

	var preRegFoghornAddr string
	var preRegCABundle string
	if enrollmentToken != "" && !dryRun {
		preferredNodeID := deriveEdgeNodeName(nodeName, nodeDomain, sshTarget, false)
		fmt.Fprintf(cmd.OutOrStdout(), "  - Pre-registering edge node %s via Bridge bootstrap\n", firstNonEmpty(preferredNodeID, nodeName, sshTarget))
		preRegCtx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
		preRegResp, err := bootstrapEdgeViaBridge(preRegCtx, cliCtx, enrollmentToken, sshTarget, sshKey, preferredNodeID, knownExternalIP)
		cancel()
		if err != nil {
			return edgeRolloutNode{}, fmt.Errorf("pre-registration failed: %w", err)
		}
		preRegFoghornAddr = preRegResp.GetFoghornGrpcAddr()
		preRegCABundle = string(preRegResp.GetInternalCaBundle())
		if nodeDomain == "" {
			nodeDomain = preRegResp.GetEdgeDomain()
		}
		if poolDomain == "" {
			poolDomain = preRegResp.GetPoolDomain()
		}
		if clusterID == "" {
			clusterID = preRegResp.GetClusterId()
		}
		if telemetry := preRegResp.GetTelemetry(); telemetry != nil && telemetry.GetEnabled() {
			telemetryURL = telemetry.GetWriteUrl()
			telemetryToken = telemetry.GetBearerToken()
		}
		if strings.TrimSpace(telemetryURL) != "" && strings.TrimSpace(telemetryToken) == "" {
			return edgeRolloutNode{}, fmt.Errorf("edge telemetry write URL resolved but Foghorn did not issue a bearer token")
		}
	}
	primaryDomain := firstNonEmpty(nodeDomain, poolDomain)

	if fetchCert && email == "" {
		return edgeRolloutNode{}, fmt.Errorf("--email is required when using --fetch-cert")
	}

	// Parse SSH target (user@host) into inventory.Host
	host := sshTargetToHost(sshTarget)
	if host.Name == "" {
		host.Name = firstNonEmpty(canonicalEdgeNodeID(nodeName), nodeName)
	}

	foghornAddr := manifestEdgeFoghornAddr(pinnedFoghornAddr, preRegFoghornAddr, cellFoghornAddr, enrolledFoghornAddr, cliCtx.Endpoints.FoghornGRPCAddr)
	edgeCABundlePEM := firstNonEmpty(preRegCABundle, caBundlePEM)
	if !edgeFoghornEndpointUsesInternalCA(foghornAddr, foghornGRPCTLSServerName) {
		edgeCABundlePEM = ""
	}

	// Build EdgeProvisionConfig
	config := provisioner.EdgeProvisionConfig{
		Mode:                     mode,
		NodeName:                 nodeName,
		NodeDomain:               nodeDomain,
		PoolDomain:               poolDomain,
		ClusterID:                clusterID,
		Region:                   region,
		Email:                    email,
		EnrollmentToken:          enrollmentToken,
		FoghornGRPCAddr:          foghornAddr,
		FoghornGRPCTLSServerName: foghornGRPCTLSServerName,
		NodeID:                   firstNonEmpty(enrolledNodeID, canonicalEdgeNodeID(nodeName), nodeName),
		CABundlePEM:              edgeCABundlePEM,
		TelemetryURL:             telemetryURL,
		TelemetryToken:           telemetryToken,
		TelemetryAddress:         telemetryAddress,
		Capabilities:             capabilities,
		MaxTranscodes:            maxTranscodes,
		StorageBytes:             storageCapacityBytes,
		SkipPreflight:            skipPreflight,
		Timeout:                  timeout,
		Version:                  version,
		ONNXProfile:              onnxProfile,
		DryRun:                   dryRun,
		AlreadyEnrolled:          enrollment != nil,
		ForceReenroll:            forceReenroll,
		HostPolicy:               provisioner.HostPolicyManaged,
	}
	if hostBaseline != nil {
		if err := hostBaseline(&config); err != nil {
			return edgeRolloutNode{}, err
		}
	}
	if registerNode || fetchCert {
		config.BeforeInstall = func(ctx context.Context, cfg *provisioner.EdgeProvisionConfig) error {
			if registerNode {
				if dryRun {
					fmt.Fprintf(cmd.OutOrStdout(), "  - Would register node %s in cluster %s\n", nodeName, clusterID)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "  - Preparing Quartermaster enrollment for node %s in cluster %s\n", nodeName, clusterID)
					externalIP := resolveEdgeExternalIP(ctx, sshTarget, sshKey, knownExternalIP)
					mintedToken, err := registerEdgeNode(cmd, cliCtx, sshKey, nodeName, clusterID, externalIP, region)
					if err != nil {
						return fmt.Errorf("node registration failed: %w", err)
					}
					if strings.TrimSpace(cfg.EnrollmentToken) == "" {
						cfg.EnrollmentToken = mintedToken
					}
					if err := populateEdgePreRegistration(ctx, cmd, cliCtx, cfg, sshTarget, sshKey, knownExternalIP); err != nil {
						return err
					}
				}
			}
			if fetchCert {
				if dryRun {
					fmt.Fprintf(cmd.OutOrStdout(), "  - Would request certificate for %s\n", primaryDomain)
				} else {
					certPEM, keyPEM, err := fetchCertFromNavigator(cmd, cliCtx, primaryDomain, email)
					if err != nil {
						return fmt.Errorf("certificate fetch failed: %w", err)
					}
					cfg.CertPEM = certPEM
					cfg.KeyPEM = keyPEM
				}
			}
			return nil
		}
	}

	runningMode := mode
	if enrollment != nil && enrollment.Mode != "" {
		runningMode = enrollment.Mode
	}
	return newProvisionedEdgeNode(cmd.OutOrStdout(), nodeName, host, config, sshTarget, sshKey, runningMode, enrollment != nil, edgeControlAccessFor(cliCtx)), nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// detectExistingEdgeEnrollment probes the target for a completed edge
// install and returns its identity, or nil when the host is fresh. Probe
// failures (unreachable host, identity file present but unreadable) abort
// provisioning: proceeding as fresh on an enrolled node causes the identity
// churn this detection exists to prevent.
func detectExistingEdgeEnrollment(ctx context.Context, sshTarget, sshKey string, isLocal bool) (*provisioner.EdgeEnrollment, error) {
	var host inventory.Host
	if isLocal {
		host = inventory.Host{ExternalIP: "localhost", User: os.Getenv("USER")}
	} else {
		host = sshTargetToHost(sshTarget)
	}
	pool := fwssh.NewPool(30*time.Second, sshKey)
	ep := provisioner.NewEdgeProvisioner(pool)
	enrollment, err := ep.DetectEnrollment(ctx, host)
	if err != nil {
		return nil, err
	}
	if !enrollment.Enrolled() {
		return nil, nil
	}
	return enrollment, nil
}

// sshTargetToHost converts a "user@host" string into an inventory.Host.
func sshTargetToHost(sshTarget string) inventory.Host {
	parts := strings.SplitN(sshTarget, "@", 2)
	user := "root"
	address := sshTarget
	if len(parts) == 2 {
		user = parts[0]
		address = parts[1]
	}
	return inventory.Host{
		ExternalIP: address,
		User:       user,
	}
}

// getRemoteExternalIP detects the external IP of the remote host
func preRegisterEdgeLocal(ctx context.Context, foghornAddr, enrollmentToken, preferredNodeID string) (*foghornpb.PreRegisterEdgeResponse, error) {
	return preRegisterEdge(ctx, foghornAddr, enrollmentToken, "", "", preferredNodeID, "")
}

const (
	edgeExternalIPDiscoveryTimeout = 15 * time.Second
	edgePreRegisterClientTimeout   = 45 * time.Second
)

func edgePreRegisterGRPCConfig(foghornAddr string, logger *logrus.Logger) foghorn.GRPCConfig {
	return foghorn.GRPCConfig{
		GRPCAddr: foghornAddr,
		Timeout:  edgePreRegisterClientTimeout,
		Logger:   logger,
		UseTLS:   true,
	}
}

func preRegisterEdge(ctx context.Context, foghornAddr, enrollmentToken, sshTarget, sshKey, preferredNodeID, knownExternalIP string) (*foghornpb.PreRegisterEdgeResponse, error) {
	return preRegisterEdgeWithCA(ctx, foghornAddr, enrollmentToken, sshTarget, sshKey, preferredNodeID, knownExternalIP, "", "")
}

func preRegisterEdgeWithCA(ctx context.Context, foghornAddr, enrollmentToken, sshTarget, sshKey, preferredNodeID, knownExternalIP, caBundlePEM, tlsServerName string) (*foghornpb.PreRegisterEdgeResponse, error) {
	discoveryCtx, discoveryCancel := context.WithTimeout(ctx, edgeExternalIPDiscoveryTimeout)
	externalIP := resolveEdgeExternalIP(discoveryCtx, sshTarget, sshKey, knownExternalIP)
	discoveryCancel()

	req := &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: enrollmentToken,
		ExternalIp:      externalIP,
		PreferredNodeId: preferredNodeID,
	}
	// A list names every Foghorn instance of the cell; an instance that cannot
	// be reached hands the request to the next one. An answer, including a
	// refusal of the token, ends the attempt.
	addrs, parseErr := inventory.ParseFoghornAddrs(foghornAddr)
	if parseErr != nil {
		addrs = []string{foghornAddr}
	}
	var errs []error
	for _, addr := range addrs {
		resp, err := preRegisterEdgeAt(ctx, addr, caBundlePEM, tlsServerName, req)
		if err == nil || !edgeFoghornUnreachable(err) {
			return resp, err
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

func preRegisterEdgeAt(ctx context.Context, foghornAddr, caBundlePEM, tlsServerName string, req *foghornpb.PreRegisterEdgeRequest) (*foghornpb.PreRegisterEdgeResponse, error) {
	logger := logrus.New()
	logger.SetLevel(logrus.WarnLevel)
	grpcConfig := edgePreRegisterGRPCConfig(foghornAddr, logger)
	if strings.TrimSpace(tlsServerName) != "" {
		grpcConfig.ServerName = strings.TrimSpace(tlsServerName)
	}
	if edgeFoghornEndpointUsesInternalCA(foghornAddr, tlsServerName) {
		grpcConfig.CACertPEM = caBundlePEM
		if grpcConfig.ServerName == "" {
			grpcConfig.ServerName = foghorn.InternalServerName
		}
	}
	client, err := foghorn.NewGRPCClient(grpcConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Foghorn at %s: %w", foghornAddr, err)
	}
	defer client.Close()

	rpcCtx, rpcCancel := context.WithTimeout(ctx, edgePreRegisterClientTimeout)
	defer rpcCancel()
	resp, err := runEdgePreRegister(rpcCtx, client, req)
	if err != nil {
		return nil, fmt.Errorf("pre-register at Foghorn %s: %w", foghornAddr, err)
	}
	return resp, nil
}

// edgeFoghornUnreachable reports whether a pre-registration failed before any
// Foghorn answered it.
func edgeFoghornUnreachable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	return false
}

// runEdgePreRegister performs the Foghorn PreRegisterEdge call against an
// already-dialed client. The thin caller owns dial, IP resolution and Close.
func runEdgePreRegister(ctx context.Context, cli edgePreRegisterClient, req *foghornpb.PreRegisterEdgeRequest) (*foghornpb.PreRegisterEdgeResponse, error) {
	return cli.PreRegisterEdge(ctx, req)
}

func resolveEdgeExternalIP(ctx context.Context, sshTarget, sshKey, knownExternalIP string) string {
	if knownExternalIP != "" {
		return knownExternalIP
	}
	externalIP, err := getRemoteExternalIP(ctx, sshTarget, sshKey)
	if err != nil {
		return ""
	}
	return externalIP
}

func deriveEdgeNodeName(nodeName, nodeDomain, sshTarget string, isLocal bool) string {
	if trimmed := strings.TrimSpace(nodeName); trimmed != "" {
		return trimmed
	}
	if host := strings.TrimSpace(nodeDomain); host != "" {
		if idx := strings.Index(host, "."); idx > 0 {
			return host[:idx]
		}
		return host
	}
	if isLocal {
		hostname, hostErr := os.Hostname()
		if hostErr != nil {
			return ""
		}
		return strings.TrimSpace(hostname)
	}

	target := strings.TrimSpace(sshTarget)
	if target == "" {
		return ""
	}
	if at := strings.LastIndex(target, "@"); at >= 0 {
		target = target[at+1:]
	}
	if host, port, err := net.SplitHostPort(target); err == nil && host != "" && port != "" {
		target = host
	}
	target = strings.Trim(target, "[]")
	if net.ParseIP(target) != nil {
		return ""
	}
	return target
}

func canonicalEdgeNodeID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if net.ParseIP(strings.Trim(trimmed, "[]")) != nil {
		return ""
	}
	candidate := strings.ToLower(trimmed)
	if idx := strings.Index(candidate, "."); idx > 0 {
		candidate = candidate[:idx]
	}
	candidate = pkgdns.SanitizeLabel(candidate)
	if candidate == "default" && !strings.EqualFold(trimmed, "default") {
		return ""
	}
	if !edgeNodeIDPattern.MatchString(candidate) {
		return ""
	}
	return candidate
}

func getRemoteExternalIP(ctx context.Context, sshTarget, sshKey string) (string, error) {
	// Try multiple methods to detect external IP
	methods := []struct {
		cmd  string
		args []string
	}{
		{"curl", []string{"-s", "-4", "ifconfig.me"}},
		{"curl", []string{"-s", "-4", "icanhazip.com"}},
		{"curl", []string{"-s", "-4", "api.ipify.org"}},
	}

	for _, m := range methods {
		_, out, _, err := xexec.RunSSHWithKey(ctx, sshTarget, sshKey, m.cmd, m.args, "")
		if err == nil {
			ip := strings.TrimSpace(out)
			if ip != "" && !strings.Contains(ip, "<") { // Basic sanity check
				return ip, nil
			}
		}
	}

	return "", fmt.Errorf("could not detect external IP via any method")
}

// registerEdgeNode mints the enrollment token that lets Helmsman register the
// edge node atomically in Quartermaster. It deliberately does not call
// CreateNode: a pre-created row has no identity binding and BootstrapEdgeNode
// must reject attaching an unproven identity to it.
func registerEdgeNode(cmd *cobra.Command, cliCtx fwcfg.Context, sshKey, nodeName, clusterID, externalIP, region string) (string, error) {
	ctx, cancel := context.WithTimeout(cmd.Context(), 90*time.Second)
	defer cancel()

	fmt.Fprintln(cmd.OutOrStdout(), "    Resolving platform service token")
	if err := ensureContextServiceToken(ctx, &cliCtx); err != nil {
		return "", err
	}

	fmt.Fprintln(cmd.OutOrStdout(), "    Resolving Quartermaster gRPC endpoint")
	qmClient, qmAddr, cleanup, err := edgeQuartermasterRegistrationClient(ctx, cliCtx, sshKey)
	if err != nil {
		return "", err
	}
	defer cleanup()
	fmt.Fprintf(cmd.OutOrStdout(), "    Connecting to Quartermaster at %s\n", qmAddr)
	defer func() { _ = qmClient.Close() }()

	return runEdgeRegisterNode(ctx, cmd.OutOrStdout(), qmClient, qmAddr, nodeName, clusterID, externalIP, region)
}

// runEdgeRegisterNode runs the Quartermaster bootstrap-token sequence against
// an already-dialed client. The thin caller owns token resolution, dial, and
// Close. Helmsman's first authenticated control connection creates the node.
func runEdgeRegisterNode(ctx context.Context, w io.Writer, cli edgeRegisterQMClient, qmAddr, nodeName, clusterID, _externalIP, _region string) (string, error) {
	fmt.Fprintln(w, "    Checking Quartermaster gRPC health")
	healthCtx, healthCancel := context.WithTimeout(ctx, 10*time.Second)
	if healthErr := cli.CheckHealth(healthCtx); healthErr != nil {
		healthCancel()
		return "", fmt.Errorf("quartermaster gRPC health check failed at %s: %w", qmAddr, healthErr)
	}
	healthCancel()

	fmt.Fprintf(w, "    Resolving owner for cluster %s\n", clusterID)
	clusterCtx, clusterCancel := context.WithTimeout(ctx, 15*time.Second)
	resp, err := cli.GetCluster(clusterCtx, clusterID)
	clusterCancel()
	if err != nil {
		return "", fmt.Errorf("failed to resolve cluster %s via Quartermaster at %s: %w", clusterID, qmAddr, err)
	}
	tokenTenantID := strings.TrimSpace(resp.GetCluster().GetOwnerTenantId())
	if tokenTenantID == "" {
		return "", fmt.Errorf("cluster %s has no owner_tenant_id for enrollment token binding", clusterID)
	}
	enrollmentReq := edgeEnrollmentTokenRequest(clusterID, nodeName, tokenTenantID)
	fmt.Fprintf(w, "    Minting short-lived enrollment token for %s\n", firstNonEmpty(nodeName, "edge node"))
	tokenCtx, tokenCancel := context.WithTimeout(ctx, 15*time.Second)
	tokenResp, err := cli.CreateEnrollmentToken(tokenCtx, enrollmentReq)
	tokenCancel()
	if err != nil {
		return "", fmt.Errorf("failed to create enrollment token via Quartermaster at %s: %w", qmAddr, err)
	}
	token := tokenResp.GetToken().GetToken()
	if token == "" {
		return "", fmt.Errorf("quartermaster returned an empty enrollment token")
	}

	return token, nil
}

func edgeEnrollmentTokenRequest(clusterID, nodeName, tenantID string) *quartermasterpb.CreateEnrollmentTokenRequest {
	tokenName := "edge provision"
	if trimmed := strings.TrimSpace(nodeName); trimmed != "" {
		tokenName = "edge provision: " + trimmed
	}
	tokenTTL := edgeProvisionEnrollmentTokenTTL
	tenantID = strings.TrimSpace(tenantID)
	return &quartermasterpb.CreateEnrollmentTokenRequest{
		ClusterId: clusterID,
		TenantId:  &tenantID,
		Name:      &tokenName,
		Ttl:       &tokenTTL,
	}
}

func edgeQuartermasterRegistrationClient(ctx context.Context, cliCtx fwcfg.Context, sshKey string) (*quartermaster.GRPCClient, string, func(), error) {
	if cliCtx.Gitops != nil && strings.TrimSpace(string(cliCtx.Gitops.Source)) != "" {
		return edgeQuartermasterRegistrationClientFromManifest(ctx, cliCtx, sshKey)
	}

	ep, err := controlplane.ResolveGRPC(ctx, cliCtx, "quartermaster")
	if err != nil {
		return nil, "", nil, err
	}
	client, err := quartermaster.NewGRPCClient(quartermaster.GRPCConfig{
		GRPCAddr:           ep.Address,
		Timeout:            30 * time.Second,
		ServiceToken:       cliCtx.Auth.ServiceToken,
		PreferServiceToken: true,
		AllowInsecure:      ep.AllowInsecure,
		CACertFile:         ep.CACertFile,
		CACertPEM:          ep.CACertPEM,
		ServerName:         ep.ServerName,
	})
	if err != nil {
		ep.Cleanup()
		return nil, "", nil, fmt.Errorf("failed to connect to Quartermaster: %w", err)
	}
	return client, ep.Address, ep.Cleanup, nil
}

func edgeQuartermasterRegistrationClientFromManifest(ctx context.Context, cliCtx fwcfg.Context, sshKey string) (*quartermaster.GRPCClient, string, func(), error) {
	cfg, err := fwcfg.Load()
	if err != nil {
		return nil, "", nil, err
	}
	rm, err := inventory.ResolveManifestSource(inventory.ResolveInput{
		Env:         fwcfg.MapEnv{},
		Context:     cliCtx,
		GitHubCfg:   cfg.GitHub,
		GithubFetch: fwgitops.NewGithubAppFetcher(),
		Stdout:      io.Discard,
		Ctx:         ctx,
	})
	if err != nil {
		return nil, "", nil, fmt.Errorf("resolve cluster manifest for Quartermaster: %w", err)
	}

	cleanup := func() {
		if rm.Cleanup != nil {
			rm.Cleanup()
		}
	}
	manifest, err := inventory.LoadWithHosts(rm.Path, rm.AgeKey)
	if err != nil {
		cleanup()
		return nil, "", nil, fmt.Errorf("load cluster manifest for Quartermaster: %w", err)
	}
	manifestDir := filepath.Dir(rm.Path)
	sharedEnv, err := inventory.LoadSharedEnv(manifest, manifestDir, rm.AgeKey)
	if err != nil {
		cleanup()
		return nil, "", nil, fmt.Errorf("load cluster env_files for Quartermaster: %w", err)
	}
	runtimeData := map[string]any{
		"service_token": firstNonEmpty(cliCtx.Auth.ServiceToken, sharedEnv["SERVICE_TOKEN"]),
	}
	if internalPKIBootstrapRequired(manifest) {
		pki, pkiErr := loadInternalPKIBootstrap(sharedEnv, manifestDir)
		if pkiErr != nil {
			cleanup()
			return nil, "", nil, fmt.Errorf("load internal PKI bootstrap material for Quartermaster: %w", pkiErr)
		}
		runtimeData["internal_pki_bootstrap"] = pki
	}

	sess, err := remoteaccess.OpenSession(remoteaccess.Options{
		Manifest:      manifest,
		SSHKeyPath:    sshKey,
		AllowInsecure: isDevProfile(manifest),
	})
	if err != nil {
		cleanup()
		return nil, "", nil, fmt.Errorf("open Quartermaster remote-access session: %w", err)
	}
	cleanupWithSession := func() {
		_ = sess.Close()
		cleanup()
	}

	serviceToken, grpcAddr, serverName, insecure, err := quartermasterDialEndpoint(ctx, manifest, runtimeData, sess)
	if err != nil {
		cleanupWithSession()
		return nil, "", nil, err
	}
	client, err := quartermaster.NewGRPCClient(quartermaster.GRPCConfig{
		GRPCAddr:           grpcAddr,
		Timeout:            30 * time.Second,
		ServiceToken:       serviceToken,
		PreferServiceToken: true,
		AllowInsecure:      insecure,
		ServerName:         serverName,
		CACertPEM:          internalCAFromRuntime(runtimeData),
	})
	if err != nil {
		cleanupWithSession()
		return nil, "", nil, fmt.Errorf("failed to connect to Quartermaster: %w", err)
	}
	return client, grpcAddr, cleanupWithSession, nil
}

func ensureContextServiceToken(ctx context.Context, ctxCfg *fwcfg.Context) error {
	if ctxCfg == nil {
		return fmt.Errorf("nil context")
	}
	if strings.TrimSpace(ctxCfg.Auth.ServiceToken) != "" {
		ctxCfg.Auth.JWT = ""
		return nil
	}
	cfg, err := fwcfg.Load()
	if err != nil {
		return err
	}
	token, err := platformauth.ResolveManifestServiceToken(ctx, *ctxCfg, cfg)
	if err != nil {
		return err
	}
	ctxCfg.Auth = fwcfg.Auth{ServiceToken: token}
	return nil
}

// fetchCertFromNavigator fetches a TLS certificate from Navigator service
func fetchCertFromNavigator(cmd *cobra.Command, cliCtx fwcfg.Context, domain, email string) (certPEM, keyPEM string, err error) {
	if serviceTokenErr := ensureContextServiceToken(cmd.Context(), &cliCtx); serviceTokenErr != nil {
		return "", "", serviceTokenErr
	}
	ep, err := controlplane.ResolveGRPC(cmd.Context(), cliCtx, "navigator")
	if err != nil {
		return "", "", err
	}
	defer ep.Cleanup()

	// Create Navigator gRPC client
	navClient, err := navigator.NewClient(navigator.Config{
		Addr:          ep.Address,
		Timeout:       120 * time.Second, // ACME can take a while
		ServiceToken:  cliCtx.Auth.ServiceToken,
		AllowInsecure: ep.AllowInsecure,
		CACertFile:    firstNonEmpty(ep.CACertFile, os.Getenv("GRPC_TLS_CA_PATH")),
		CACertPEM:     ep.CACertPEM,
		ServerName:    ep.ServerName,
	})
	if err != nil {
		return "", "", fmt.Errorf("failed to connect to Navigator: %w", err)
	}
	defer navClient.Close()

	// Create context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	return runEdgeFetchCert(ctx, cmd.OutOrStdout(), navClient, &dnspb.IssueCertificateRequest{
		Domain: domain,
		Email:  email,
	})
}

// runEdgeFetchCert performs the Navigator IssueCertificate call against an
// already-dialed client and unpacks the success/error envelope. The thin
// caller owns dial, token resolution, and Close.
func runEdgeFetchCert(ctx context.Context, w io.Writer, cli edgeNavCertClient, req *dnspb.IssueCertificateRequest) (certPEM, keyPEM string, err error) {
	fmt.Fprintf(w, "  - Requesting certificate for %s (this may take a minute)...\n", req.GetDomain())
	resp, err := cli.IssueCertificate(ctx, req)
	if err != nil {
		return "", "", fmt.Errorf("certificate issuance failed: %w", err)
	}

	if !resp.GetSuccess() {
		errMsg := resp.GetError()
		if errMsg == "" {
			errMsg = resp.GetMessage()
		}
		return "", "", fmt.Errorf("certificate issuance failed: %s", errMsg)
	}

	ux.Success(w, fmt.Sprintf("Certificate issued for %s", req.GetDomain()))
	return resp.GetCertPem(), resp.GetKeyPem(), nil
}

func newEdgeStatusCmd() *cobra.Command {
	var dir string
	var domain string
	var sshTarget string
	var sshKey string
	cmd := &cobra.Command{Use: "status", Short: "Show local and registry health", RunE: func(cmd *cobra.Command, args []string) error {
		if dir == "" {
			dir = "."
		}
		envFile := ".edge.env"
		// Ansible-provisioned nodes keep .edge.env + compose under
		// /opt/frameworks/edge; resolve before env reads.
		dir, _ = resolveEdgeComposeContext(cmd.Context(), dir, sshTarget, sshKey)
		deployMode := detectEdgeMode(cmd.Context(), dir, envFile, sshTarget, sshKey)

		// Multi-line state summary sourced from .edge.env (container) or
		// the native helmsman env + runtime probes.
		if envDomain := readEdgeMetadataKey(cmd.Context(), sshTarget, sshKey, dir, deployMode, "EDGE_DOMAIN"); envDomain != "" && domain == "" {
			domain = envDomain
		}
		nodeID := readEdgeMetadataKey(cmd.Context(), sshTarget, sshKey, dir, deployMode, "NODE_ID")
		telemetryURL := readEdgeMetadataKey(cmd.Context(), sshTarget, sshKey, dir, deployMode, "TELEMETRY_URL")
		ux.Subheading(cmd.OutOrStdout(), "Edge node state:")
		fmt.Fprintf(cmd.OutOrStdout(), "  mode:      %s\n", deployMode)
		if nodeID != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "  node id:   %s\n", nodeID)
		}
		if domain != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "  domain:    %s\n", domain)
		}
		if telemetryURL != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "  telemetry: %s\n", telemetryURL)
		}
		fmt.Fprintln(cmd.OutOrStdout(), "")

		var out, errOut string
		var err error
		if deployMode == "native" {
			edgeOS := detectEdgeOS(cmd.Context(), sshTarget, sshKey)
			var statusCmd string
			if edgeOS == "darwin" {
				statusCmd = "launchctl print system/com.livepeer.frameworks.caddy system/com.livepeer.frameworks.helmsman system/com.livepeer.frameworks.mistserver 2>&1 || launchctl list | grep com.livepeer.frameworks"
			} else {
				statusCmd = "systemctl status frameworks-caddy frameworks-helmsman frameworks-mistserver --no-pager"
			}
			if strings.TrimSpace(sshTarget) != "" {
				_, out, errOut, err = xexec.RunSSHWithKey(cmd.Context(), sshTarget, sshKey, "sh", []string{"-c", statusCmd}, "")
			} else {
				_, out, errOut, err = xexec.Run(cmd.Context(), "sh", []string{"-c", statusCmd}, "")
			}
			if err != nil {
				tool := "systemctl"
				if edgeOS == "darwin" {
					tool = "launchctl"
				}
				ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("%s status: %w", tool, err), "confirm unit names match the deployed stack (frameworks-caddy / frameworks-helmsman / frameworks-mistserver)", out, errOut)
			} else {
				fmt.Fprint(cmd.OutOrStdout(), out)
			}
		} else {
			// Container: compose ps against the resolved project dir
			composeDir, compose := resolveEdgeComposeContext(cmd.Context(), dir, sshTarget, sshKey)
			out, errOut, err = runEdgeDocker(cmd.Context(), sshTarget, sshKey, []string{"compose", "-f", compose, "--env-file", envFile, "ps"}, composeDir)
			if err != nil {
				ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("docker compose ps: %w", err), "run 'docker info' to confirm the daemon is reachable, or re-run with --dir pointing at the deployment directory", out, errOut)
			} else {
				fmt.Fprint(cmd.OutOrStdout(), out)
			}
		}
		// HTTPS TLS
		if strings.TrimSpace(domain) != "" {
			if err := provisioner.VerifyEdgeTLS(domain, "", 3*time.Second, nil); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("HTTPS TLS https://%s: %v", domain, err))
			} else {
				ux.Success(cmd.OutOrStdout(), fmt.Sprintf("HTTPS TLS https://%s", domain))
			}
		}
		return nil
	}}
	cmd.Flags().StringVar(&dir, "dir", ".", "directory with docker-compose.edge.yml and .edge.env")
	cmd.Flags().StringVar(&domain, "domain", "", "override EDGE_DOMAIN for HTTPS check")
	cmd.Flags().StringVar(&sshTarget, "ssh", "", "run remotely on user@host via SSH")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	return cmd
}

func newEdgeUpdateCmd() *cobra.Command {
	var dir string
	var sshTarget string
	var sshKey string
	cmd := &cobra.Command{Use: "update", Short: "Refresh edge services", Long: `Refresh the edge services on this node.

Container stacks rendered by 'frameworks edge init' get their compose file and
.edge.env re-rendered from this CLI's templates first (node identity, pinned
image, endpoints, telemetry and operator-edited restream settings are kept;
the write-once enrollment and secrets files are untouched), then the images
are pulled and the stack is brought up. Stacks provisioned by
'frameworks edge provision' are re-rendered by re-running provision.

Native stacks reload MistServer (rolling), restart Helmsman and reload Caddy.`, RunE: func(cmd *cobra.Command, args []string) error {
		if dir == "" {
			dir = "."
		}
		out := cmd.OutOrStdout()
		target := sshTarget
		if target == "" {
			target = "local"
		}
		ux.Heading(out, fmt.Sprintf("Updating edge services on %s", target))
		envFile := ".edge.env"
		// Resolve the deployed project dir before reading DEPLOY_MODE so
		// Ansible-provisioned nodes (/opt/frameworks/edge) classify right.
		dir, _ = resolveEdgeComposeContext(cmd.Context(), dir, sshTarget, sshKey)
		deployMode := detectEdgeMode(cmd.Context(), dir, envFile, sshTarget, sshKey)

		if deployMode == "native" {
			edgeOS := detectEdgeOS(cmd.Context(), sshTarget, sshKey)
			restartCmd := nativeEdgeRefreshCommand(edgeOS)
			if strings.TrimSpace(sshTarget) != "" {
				if _, out, errOut, err := xexec.RunSSHWithKey(cmd.Context(), sshTarget, sshKey, "sh", []string{"-c", restartCmd}, ""); err != nil {
					ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("restart: %w", err), "check service state with 'frameworks edge status' and unit/compose file permissions", out, errOut)
					return err
				}
			} else if _, out, errOut, err := xexec.Run(cmd.Context(), "sh", []string{"-c", restartCmd}, ""); err != nil {
				ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("restart: %w", err), "check service state with 'frameworks edge status' and unit/compose file permissions", out, errOut)
				return err
			}
			ux.Success(out, "Edge services refreshed (native)")
		} else {
			composeDir, compose := resolveEdgeComposeContext(cmd.Context(), dir, sshTarget, sshKey)
			if compose != edgeOperatorComposeFile {
				// The frameworks.infra.edge role renders docker-compose.yml
				// from the manifest's inputs; only a role run re-renders it.
				return fmt.Errorf("%s/%s is rendered by the edge role; re-render it with `frameworks edge provision` using the manifest or flags this node was provisioned with (add --dry-run to see the drift first)", composeDir, compose)
			}
			files := edgeStackFiles{ctx: cmd.Context(), sshTarget: sshTarget, sshKey: sshKey, dir: composeDir}
			changed, err := rerenderEdgeStackFiles(files)
			if err != nil {
				ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("re-render: %w", err), "the stack's .edge.env and compose file must come from `frameworks edge init`", "", "")
				return err
			}
			if len(changed) == 0 {
				fmt.Fprintln(out, "  compose file and .edge.env already match this CLI's templates")
			} else {
				fmt.Fprintf(out, "  re-rendered from this CLI's templates: %s\n", strings.Join(changed, ", "))
			}
			steps := dockerEdgeUpdateSteps(compose, envFile)
			if out, errOut, err := runEdgeDocker(cmd.Context(), sshTarget, sshKey, steps[0], composeDir); err != nil {
				ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("compose pull: %w", err), "confirm the registry is reachable from this host and the image tags in "+compose+" are valid", out, errOut)
				return err
			}
			if out, errOut, err := runEdgeDocker(cmd.Context(), sshTarget, sshKey, steps[1], composeDir); err != nil {
				ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("compose up: %w", err), "docker daemon rejected the stack — inspect the output for a specific service error", out, errOut)
				return err
			}
			ux.Success(out, "Edge containers updated")
		}
		return nil
	}}
	cmd.Flags().StringVar(&dir, "dir", ".", "directory with docker-compose.edge.yml and .edge.env")
	cmd.Flags().StringVar(&sshTarget, "ssh", "", "run remotely on user@host via SSH")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	return cmd
}

func nativeEdgeRefreshCommand(edgeOS string) string {
	if edgeOS == "darwin" {
		return "launchctl kill USR1 system/com.livepeer.frameworks.mistserver || pkill -USR1 -o -x MistController; launchctl kickstart -k system/com.livepeer.frameworks.helmsman; launchctl kickstart -k system/com.livepeer.frameworks.caddy"
	}
	return "systemctl is-active --quiet frameworks-mistserver && systemctl reload frameworks-mistserver || systemctl start frameworks-mistserver; systemctl try-restart frameworks-helmsman; systemctl reload-or-restart frameworks-caddy"
}

func dockerEdgeUpdateSteps(compose, envFile string) [][]string {
	return [][]string{
		{"compose", "-f", compose, "--env-file", envFile, "pull"},
		// --remove-orphans retires leftover services from the old
		// 3-container layout in the same project dir (edge-proxy etc.),
		// which would otherwise keep squatting 80/443.
		{"compose", "-f", compose, "--env-file", envFile, "up", "-d", "--remove-orphans"},
	}
}

func newEdgeCertCmd() *cobra.Command {
	var dir string
	var domain string
	var sshTarget string
	var sshKey string
	var reload bool
	cmd := &cobra.Command{Use: "cert", Short: "Show TLS expiry and optionally reload Caddy", RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		if dir == "" {
			dir = "."
		}
		dir, _ = resolveEdgeComposeContext(cmd.Context(), dir, sshTarget, sshKey)
		certDeployMode := detectEdgeMode(cmd.Context(), dir, ".edge.env", sshTarget, sshKey)
		if strings.TrimSpace(domain) == "" {
			domain = readEdgeMetadataKey(cmd.Context(), sshTarget, sshKey, dir, certDeployMode, "EDGE_DOMAIN")
		}
		if strings.TrimSpace(domain) == "" {
			ux.Warn(out, "No domain provided and EDGE_DOMAIN not set in .edge.env")
		} else {
			ux.Heading(out, fmt.Sprintf("TLS certificate for %s", domain))
			exp, issuer, err := tlsExpiry(domain)
			if err != nil {
				ux.FormatError(out, fmt.Errorf("TLS check %s: %w", domain, err), "ensure ports 443 is reachable and DNS resolves")
			} else {
				days := int(time.Until(exp).Hours() / 24)
				detail := fmt.Sprintf("expires %s (%d days); issuer=%s", exp.Format(time.RFC3339), days, issuer)
				if days < 30 {
					ux.Warn(out, detail+" — expiring within 30 days")
				} else {
					ux.Success(out, detail)
				}
			}
		}
		if reload {
			deployMode := certDeployMode
			var outStr, errOut string
			var err error
			if deployMode == "native" {
				edgeOS := detectEdgeOS(cmd.Context(), sshTarget, sshKey)
				if edgeOS == "darwin" {
					reloadCmd := "launchctl kickstart -k system/com.livepeer.frameworks.caddy"
					if strings.TrimSpace(sshTarget) != "" {
						_, outStr, errOut, err = xexec.RunSSHWithKey(cmd.Context(), sshTarget, sshKey, "sh", []string{"-c", reloadCmd}, "")
					} else {
						_, outStr, errOut, err = xexec.Run(cmd.Context(), "sh", []string{"-c", reloadCmd}, "")
					}
				} else if strings.TrimSpace(sshTarget) != "" {
					_, outStr, errOut, err = xexec.RunSSHWithKey(cmd.Context(), sshTarget, sshKey, "systemctl", []string{"reload", "frameworks-caddy"}, "")
				} else {
					_, outStr, errOut, err = xexec.Run(cmd.Context(), "systemctl", []string{"reload", "frameworks-caddy"}, "")
				}
			} else {
				reloadArgs := []string{"exec", "frameworks-edge", "/opt/frameworks/caddy/caddy", "reload", "--config", "/etc/caddy/Caddyfile"}
				outStr, errOut, err = runEdgeDocker(cmd.Context(), sshTarget, sshKey, reloadArgs, dir)
			}
			if err != nil {
				ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("caddy reload: %w", err), "confirm the frameworks-edge container is running and /etc/caddy/Caddyfile is valid", outStr, errOut)
				return err
			}
			ux.Success(out, "Caddy reloaded")
		}
		return nil
	}}
	cmd.Flags().StringVar(&dir, "dir", ".", "directory with .edge.env")
	cmd.Flags().StringVar(&domain, "domain", "", "edge domain to check")
	cmd.Flags().StringVar(&sshTarget, "ssh", "", "run remotely on user@host via SSH for reload")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	cmd.Flags().BoolVar(&reload, "reload", false, "reload Caddy inside the frameworks-edge container")
	return cmd
}

func newEdgeLogsCmd() *cobra.Command {
	var dir string
	var follow bool
	var tail int
	var sshTarget string
	var sshKey string
	cmd := &cobra.Command{Use: "logs [service]", Short: "Tail logs for proxy/mist/helmsman", Args: cobra.RangeArgs(0, 1), RunE: func(cmd *cobra.Command, args []string) error {
		if dir == "" {
			dir = "."
		}
		envFile := ".edge.env"
		dir, _ = resolveEdgeComposeContext(cmd.Context(), dir, sshTarget, sshKey)
		deployMode := detectEdgeMode(cmd.Context(), dir, envFile, sshTarget, sshKey)
		svc := ""
		if len(args) == 1 {
			svc = args[0]
		}

		var out, errOut string
		var err error

		if deployMode == "native" {
			edgeOS := detectEdgeOS(cmd.Context(), sshTarget, sshKey)
			var logArgs []string

			if edgeOS == "darwin" {
				// macOS: read from launchd log files
				var logFiles []string
				if svc != "" {
					label := "com.livepeer.frameworks." + svc
					logFiles = append(logFiles, darwinLogDir+"/"+label+".log", darwinLogDir+"/"+label+".err")
				} else {
					for _, s := range []string{"caddy", "helmsman", "mistserver"} {
						label := "com.livepeer.frameworks." + s
						logFiles = append(logFiles, darwinLogDir+"/"+label+".log")
					}
				}
				tailFlag := fmt.Sprintf("-n %d", tail)
				if follow {
					logArgs = []string{"-c", fmt.Sprintf("tail %s -f %s", tailFlag, strings.Join(logFiles, " "))}
				} else {
					logArgs = []string{"-c", fmt.Sprintf("tail %s %s", tailFlag, strings.Join(logFiles, " "))}
				}
			} else {
				// Linux: use journalctl
				unit := ""
				if svc != "" {
					unit = "frameworks-" + svc
				} else {
					unit = "frameworks-caddy frameworks-helmsman frameworks-mistserver"
				}
				followFlag := ""
				if follow {
					followFlag = "-f"
				}
				logArgs = []string{"-c", fmt.Sprintf("journalctl --no-pager -n %d %s -u %s", tail, followFlag, unit)}
			}

			if strings.TrimSpace(sshTarget) != "" {
				_, out, errOut, err = xexec.RunSSHWithKey(cmd.Context(), sshTarget, sshKey, "sh", logArgs, "")
			} else {
				_, out, errOut, err = xexec.Run(cmd.Context(), "sh", logArgs, "")
			}
		} else {
			composeDir, compose := resolveEdgeComposeContext(cmd.Context(), dir, sshTarget, sshKey)
			arg := []string{"compose", "-f", compose, "--env-file", envFile, "logs"}
			if follow {
				arg = append(arg, "-f")
			}
			if tail > 0 {
				arg = append(arg, "--tail", fmt.Sprintf("%d", tail))
			}
			if svc != "" {
				// caddy/mistserver/helmsman all live in the single edge
				// container; their lines are interleaved on its stdout.
				switch svc {
				case "caddy", "mistserver", "helmsman":
					svc = "edge"
				}
				arg = append(arg, svc)
			}
			out, errOut, err = runEdgeDocker(cmd.Context(), sshTarget, sshKey, arg, composeDir)
		}

		if err != nil {
			ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("fetch logs: %w", err), "confirm the service is running via 'frameworks edge status'", out, errOut)
			return err
		}
		fmt.Fprint(cmd.OutOrStdout(), out)
		return nil
	}}
	cmd.Flags().StringVar(&dir, "dir", ".", "directory with docker-compose.edge.yml and .edge.env")
	cmd.Flags().BoolVar(&follow, "follow", false, "follow logs (tail)")
	cmd.Flags().IntVar(&tail, "tail", 200, "number of lines to show")
	cmd.Flags().StringVar(&sshTarget, "ssh", "", "run remotely on user@host via SSH")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	return cmd
}

// edgeDoctorHTTPS carries the HTTPS TLS probe result. Status == 0 with
// Error == "" means the probe was not attempted (no EDGE_DOMAIN).
type edgeDoctorHTTPS struct {
	URL    string `json:"url,omitempty"`
	Status int    `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

// edgeDoctorJSONReport is the --output json shape for `edge doctor`.
type edgeDoctorJSONReport struct {
	Capacity         *edgeCapacitySnapshot `json:"capacity"`
	CapacityProbeErr string                `json:"capacity_probe_error,omitempty"`
	Mode             string                `json:"mode"`
	Domain           string                `json:"domain,omitempty"`
	HostChecks       []preflight.Check     `json:"host_checks"`
	ServiceChecks    []readiness.EdgeCheck `json:"service_checks"`
	ServiceProbeErr  string                `json:"service_probe_error,omitempty"`
	HTTPS            edgeDoctorHTTPS       `json:"https"`
	StreamChecks     []readiness.EdgeCheck `json:"stream_checks"`
	ConfigVersion    edgeConfigMarker      `json:"config_version"`
	Warnings         []readiness.Warning   `json:"warnings"`
	NextSteps        []ux.NextStep         `json:"next_steps"`
	OK               bool                  `json:"ok"`
}

func newEdgeDoctorCmd() *cobra.Command {
	var domain string
	var dir string
	cmd := &cobra.Command{Use: "doctor", Short: "Run diagnostics and remediation hints", RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		jsonMode := output == "json"
		// JSON mode discards section output and encodes the full payload
		// at the end — the diagnostic pipeline must stay identical.
		var textOut = cmd.OutOrStdout()
		if jsonMode {
			textOut = io.Discard
		}

		results := []preflight.Check{}
		if domain != "" {
			results = append(results, preflight.DNSResolution(ctx, domain))
		}
		results = append(results, preflight.HasDocker(ctx)...)
		results = append(results, preflight.HasServiceManager())
		if runtime.GOOS == "linux" {
			results = append(results, preflight.LinuxSysctlChecks()...)
			results = append(results, preflight.ShmSize())
		}
		results = append(results, preflight.UlimitNoFile())
		results = append(results, preflight.PortChecks(ctx)...)

		okCount := 0
		ux.Subheading(textOut, "Host Checks:")
		for _, r := range results {
			label := r.Name + ":"
			line := fmt.Sprintf("%-18s %s", label, r.Detail)
			if r.Error != "" {
				line = fmt.Sprintf("%-18s %-40s (%s)", label, r.Detail, r.Error)
			}
			if r.OK {
				ux.Success(textOut, line)
				okCount++
			} else {
				ux.Fail(textOut, line)
			}
		}
		fmt.Fprintf(textOut, "Summary: %d/%d checks passed\n\n", okCount, len(results))

		// Service status
		if dir == "" {
			dir = "."
		}
		envFile := ".edge.env"
		dir, _ = resolveEdgeComposeContext(ctx, dir, "", "")
		deployMode := detectEdgeMode(ctx, dir, envFile, "", "")
		var (
			serviceChecks []readiness.EdgeCheck
			probeErr      string
		)
		if deployMode == "native" {
			fmt.Fprintln(textOut, "Native Services:")
			var statusCmd string
			if runtime.GOOS == "darwin" {
				statusCmd = "launchctl list | grep com.livepeer.frameworks"
			} else {
				statusCmd = "systemctl status frameworks-caddy frameworks-helmsman frameworks-mistserver --no-pager 2>&1 | head -30"
			}
			_, out, _, err := xexec.Run(ctx, "sh", []string{"-c", statusCmd}, "")
			if err != nil {
				fmt.Fprintf(textOut, " service status error: %v\n", err)
				probeErr = err.Error()
			} else {
				fmt.Fprint(textOut, out)
				serviceChecks = parseEdgeServiceStatus(out, "native")
			}
		} else {
			composeDir, compose := resolveEdgeComposeContext(ctx, dir, "", "")
			_, out, errOut, err := xexec.Run(ctx, "docker", []string{"compose", "-f", compose, "--env-file", envFile, "ps"}, composeDir)
			fmt.Fprintln(textOut, "Compose Services:")
			if err != nil {
				fmt.Fprintf(textOut, " compose ps error: %v\n%s\n", err, errOut)
				probeErr = err.Error()
			} else {
				fmt.Fprint(textOut, out)
				serviceChecks = parseEdgeServiceStatus(out, "container")
			}
		}

		// HTTPS TLS
		if domain == "" {
			domain = readEdgeMetadataKey(ctx, "", "", dir, deployMode, "EDGE_DOMAIN")
		}
		httpsStatus := 0
		httpsError := ""
		httpsURL := ""
		if domain != "" {
			httpsURL = "https://" + domain
			err := provisioner.VerifyEdgeTLS(domain, "", 3*time.Second, nil)
			fmt.Fprintln(textOut, "HTTPS TLS:")
			if err != nil {
				httpsError = err.Error()
				fmt.Fprintf(textOut, " %s error: %v\n", httpsURL, err)
			} else {
				fmt.Fprintf(textOut, " %s tls ok\n", httpsURL)
			}
		}
		// Stream health quick-check via MistServer analyzers
		fmt.Fprintln(textOut, "\nStream Health:")
		var streamChecks []readiness.EdgeCheck
		func() {
			diagCtx, diagCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer diagCancel()
			deployMode := detectEdgeMode(diagCtx, dir, ".edge.env", "", "")
			localRunner := fwssh.NewLocalRunner("")
			ar := mistdiag.NewAnalyzerRunner(localRunner, deployMode)

			streams, err := mistdiag.DiscoverStreams(diagCtx, localRunner, deployMode)
			if err != nil {
				fmt.Fprintf(textOut, " - Could not query MistServer: %v\n", err)
				return
			}
			if len(streams) == 0 {
				fmt.Fprintln(textOut, " - No active streams (skipped)")
				return
			}
			for _, s := range streams {
				result, err := ar.Validate(diagCtx, "HLS", s.HLSURL, 5)
				label := fmt.Sprintf("%-24s", s.Name+":")
				if err != nil {
					ux.Warn(textOut, fmt.Sprintf("%s error: %v", label, err))
					streamChecks = append(streamChecks, readiness.EdgeCheck{Name: s.Name, OK: false, Detail: err.Error()})
					continue
				}
				if result.OK {
					ux.Success(textOut, fmt.Sprintf("%s HLS OK", label))
					streamChecks = append(streamChecks, readiness.EdgeCheck{Name: s.Name, OK: true, Detail: "HLS OK"})
				} else {
					msg := result.Summary()
					ux.Fail(textOut, fmt.Sprintf("%s HLS FAIL (%s)", label, msg))
					streamChecks = append(streamChecks, readiness.EdgeCheck{Name: s.Name, OK: false, Detail: msg})
				}
			}
		}()

		// Without a home dir only the user-domain launchd state dir is
		// skipped; the system-wide dirs are still probed.
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			home = ""
		}
		configVersion := localEdgeConfigMarker(os.ReadFile, sudoReadEdgeConfigMarker(cmd), home)
		renderEdgeConfigMarker(textOut, configVersion)

		// Adaptive hints from readiness — only the remediations relevant to
		// what actually failed, replacing the previous four static hints.
		hostChecks := make([]readiness.EdgeCheck, 0, len(results))
		for _, r := range results {
			detail := r.Detail
			if r.Error != "" {
				detail = r.Detail + " (" + r.Error + ")"
			}
			hostChecks = append(hostChecks, readiness.EdgeCheck{Name: r.Name, OK: r.OK, Detail: detail})
		}
		hasEnv := true
		if _, statErr := os.Stat(dir + string(os.PathSeparator) + envFile); statErr != nil {
			hasEnv = false
		}
		nodeCapacity, capacityErr := readLocalEdgeCapacity(ctx, dir, deployMode)
		capacityProbeErr := ""
		if capacityErr != nil {
			capacityProbeErr = capacityErr.Error()
		} else {
			if renderErr := renderEdgeCapacity(textOut, nodeCapacity, false); renderErr != nil {
				return renderErr
			}
		}

		report := readiness.EdgeReadiness(readiness.EdgeInputs{
			Capacity: edgeReadinessCapacity(nodeCapacity), CapacityError: capacityProbeErr,
			HasEnv:          hasEnv,
			Domain:          domain,
			Mode:            deployMode,
			HostChecks:      hostChecks,
			ServiceChecks:   serviceChecks,
			StreamChecks:    streamChecks,
			ServiceProbeErr: probeErr,
			HTTPSStatus:     httpsStatus,
			HTTPSError:      httpsError,
		})
		var steps []ux.NextStep
		for _, w := range report.Warnings {
			if w.Remediation.Cmd == "" && w.Remediation.Why == "" {
				continue
			}
			steps = append(steps, ux.NextStep{Cmd: w.Remediation.Cmd, Why: w.Remediation.Why})
		}
		steps = append(steps, edgeConfigMarkerNextSteps(configVersion)...)

		if jsonMode {
			payload := edgeDoctorJSONReport{
				Capacity: nodeCapacity, CapacityProbeErr: capacityProbeErr,
				ConfigVersion: configVersion,
				Mode:          deployMode,
				Domain:        domain,
				HostChecks:    results,
				ServiceChecks: serviceChecks,
				StreamChecks:  streamChecks,
				HTTPS: edgeDoctorHTTPS{
					URL:    httpsURL,
					Status: httpsStatus,
					Error:  httpsError,
				},
				ServiceProbeErr: probeErr,
				Warnings:        report.Warnings,
				NextSteps:       steps,
				OK:              report.OK(),
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(payload)
		}

		out := cmd.OutOrStdout()
		if report.OK() && len(steps) == 0 {
			ux.Success(out, "Edge node healthy — all checks passed")
			return nil
		}
		ux.PrintNextSteps(out, steps)
		return nil
	}}
	cmd.Flags().StringVar(&domain, "domain", "", "edge domain to validate (DNS and HTTPS)")
	cmd.Flags().StringVar(&dir, "dir", ".", "directory with edge templates")
	return cmd
}

func newEdgeModeCmd() *cobra.Command {
	var sshTarget string
	var sshKey string
	var reason string
	cmd := &cobra.Command{Use: "mode [normal|draining|maintenance]", Short: "Get or set node operational mode", Long: `Query or change the edge node's operational mode via Helmsman.

Without arguments, prints the current mode. With an argument, requests a mode change:
  normal      - accept new viewers and ingest
  draining    - finish existing sessions, reject new ones
  maintenance - fully isolated, no traffic

The mode change is sent upstream to Foghorn for validation. Foghorn applies
the change and pushes an updated ConfigSeed back to the node.`, Args: cobra.RangeArgs(0, 1), RunE: func(cmd *cobra.Command, args []string) error {
		helmsmanBase := "http://localhost:18017"

		// Container mode reaches the loopback-bound /node/mode endpoint by
		// exec'ing curl inside the edge container (works on the darwin
		// bridge flavor too, where 18007 is never published).
		envDir, _ := resolveEdgeComposeContext(cmd.Context(), ".", sshTarget, sshKey)
		deployMode := detectEdgeMode(cmd.Context(), envDir, ".edge.env", sshTarget, sshKey)
		runModeCurl := func(curlArgs []string) (string, string, error) {
			program, programArgs := edgeManagementCurl(curlArgs)
			if deployMode == "container" {
				return runEdgeDocker(cmd.Context(), sshTarget, sshKey, append([]string{"exec", "frameworks-edge", program}, programArgs...), "")
			}
			if strings.TrimSpace(sshTarget) != "" {
				_, outStr, errOut, err := xexec.RunSSHWithKey(cmd.Context(), sshTarget, sshKey, program, programArgs, "")
				return outStr, errOut, err
			}
			_, outStr, errOut, err := xexec.Run(cmd.Context(), program, programArgs, "")
			return outStr, errOut, err
		}

		if len(args) == 0 {
			outStr, errOut, err := runModeCurl([]string{"-s", "-f", helmsmanBase + "/node/mode"})
			if err != nil {
				ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("get node mode: %w", err), "helmsman at "+helmsmanBase+" unreachable — run 'frameworks edge status' to confirm the node is up", "", errOut)
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), outStr+"\n")
			return nil
		}

		mode := strings.ToLower(args[0])
		switch mode {
		case "normal", "draining", "maintenance":
		default:
			return fmt.Errorf("invalid mode %q: must be normal, draining, or maintenance", mode)
		}

		ux.Heading(cmd.OutOrStdout(), fmt.Sprintf("Setting node mode to %s", mode))
		body := fmt.Sprintf(`{"mode":%q,"reason":%q}`, mode, reason)
		outStr, errOut, err := runModeCurl([]string{"-s", "-f", "-X", "POST", "-H", "Content-Type: application/json", "-d", body, helmsmanBase + "/node/mode"})
		if err != nil {
			ux.ErrorWithOutput(cmd.ErrOrStderr(), fmt.Errorf("set node mode: %w", err), "helmsman at "+helmsmanBase+" refused the mode change — check 'frameworks edge logs helmsman'", "", errOut)
			return err
		}
		fmt.Fprint(cmd.OutOrStdout(), outStr+"\n")
		ux.Success(cmd.OutOrStdout(), fmt.Sprintf("Node mode set to %s", mode))
		return nil
	}}
	cmd.Flags().StringVar(&reason, "reason", "cli_request", "reason for mode change (for audit)")
	cmd.Flags().StringVar(&sshTarget, "ssh", "", "run on remote edge node via SSH (user@host)")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	return cmd
}

// tlsExpiry fetches TLS certificate NotAfter for a domain.
func tlsExpiry(domain string) (time.Time, string, error) {
	dialer := &tls.Dialer{Config: &tls.Config{ServerName: domain}}
	conn, err := dialer.Dial("tcp", domain+":443")
	if err != nil {
		return time.Time{}, "", err
	}
	defer conn.Close()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return time.Time{}, "", fmt.Errorf("not a TLS connection")
	}
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return time.Time{}, "", fmt.Errorf("no peer certificates")
	}
	cert := state.PeerCertificates[0]
	issuer := ""
	if cert.Issuer.CommonName != "" {
		issuer = cert.Issuer.CommonName
	} else {
		issuer = cert.Issuer.String()
	}
	return cert.NotAfter, issuer, nil
}
