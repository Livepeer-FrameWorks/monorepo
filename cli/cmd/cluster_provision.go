package cmd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/cli/internal/configschema"
	"frameworks/cli/internal/internalpki"
	meshutil "frameworks/cli/internal/mesh"
	"frameworks/cli/internal/readiness"
	"frameworks/cli/internal/releases"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	fwsops "frameworks/cli/pkg/sops"

	"frameworks/cli/pkg/clusterderive"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/remoteaccess"
	"frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/watchdog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/countries"
	pkgdatabase "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingress"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"

	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newClusterProvisionCmd() *cobra.Command {
	var only string
	var version string
	var dryRun bool
	var force bool
	var ignoreValidation bool
	var skipDataMigrationCheck bool

	cmd := &cobra.Command{
		Use:   "provision",
		Short: "Provision cluster infrastructure and services",
		Args:  cobra.NoArgs,
		Long: `Provision cluster infrastructure and services from manifest:

Phase Options (--only):
  infrastructure  - Provision Postgres, Redis, Kafka, ClickHouse
  applications    - Provision FrameWorks services
  interfaces      - Provision Nginx/Caddy, Chartroom, Foredeck, Logbook
  all             - Provision everything (default)

Provisioning is idempotent - safe to run multiple times.
Existing services will be detected and skipped unless --force is used.

For application/all phases, provisioning also initializes databases and
applies static SQL-owned reference seeds. Service-owned bootstrap state
such as tenants, clusters, billing tiers, and operator users is reconciled
during the service bootstrap step. Demo data is never loaded by provision;
use 'frameworks cluster seed --demo' explicitly for local development.

The manifest source (single file, local gitops repo, or GitHub repo) is
chosen by the persistent cluster-group flags. Run 'frameworks setup' to
save a default, or pass them explicitly.`,
		Example: `  # Provision and make the platform usable in one shot
  frameworks cluster provision --bootstrap-admin-email you@co --bootstrap-admin-password-env PW

  # Dry-run against a local manifest
  frameworks cluster provision --manifest ./cluster.yaml --dry-run

  # Provision from a GitHub repo (requires github-app-id/installation-id/private-key)
  frameworks cluster provision --github-repo org/infra-repo --cluster production

  # Provision a specific release instead of the one the manifest channel resolves to
  frameworks cluster provision --version v1.2.3 --only interfaces

  # Force re-provision even if services exist
  frameworks cluster provision --force`,
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			if err := requirePlatformIfImplicitManifest(rc, cmd.OutOrStdout()); err != nil {
				return err
			}
			return runProvision(cmd, rc, only, version, dryRun, force, ignoreValidation, skipDataMigrationCheck)
		},
	}

	cmd.Flags().StringVar(&only, "only", "all", "Phase to provision (infrastructure|applications|interfaces|all)")
	cmd.Flags().StringSlice("only-services", nil, "limit provisioning to these service names or deploy types (comma-separated; dependencies must already be running)")
	cmd.Flags().StringVar(&version, "version", "", "Target release (stable, candidate, rc, v1.2.3); defaults to the cluster channel")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show plan without executing")
	cmd.Flags().BoolVar(&force, "force", false, "Force re-provision even if exists")
	cmd.Flags().BoolVar(&ignoreValidation, "ignore-validation", false, "Continue even if health validation fails (DANGEROUS)")
	cmd.Flags().BoolVar(&skipDataMigrationCheck, "skip-data-migration-check", false, "DANGEROUS: skip the pre-deploy data migration gate (greenfield runner bootstrap only)")
	cmd.Flags().Bool(unsafeCLIFloorFlag, false, "UNSAFE: let a non-concrete (dev/unversioned) CLI bypass the release's min_cli_version floor")

	cmd.Flags().String("bootstrap-admin-email", "", "Create an initial operator user with this email")
	cmd.Flags().String("bootstrap-admin-password", "", "Plaintext password for bootstrap admin (prefer --bootstrap-admin-password-env or --bootstrap-admin-password-file)")
	cmd.Flags().String("bootstrap-admin-password-env", "", "Read bootstrap admin password from this environment variable")
	cmd.Flags().String("bootstrap-admin-password-file", "", "Read bootstrap admin password from this file")
	cmd.Flags().String("bootstrap-admin-first-name", "FrameWorks", "First name for bootstrap admin")
	cmd.Flags().String("bootstrap-admin-last-name", "Operator", "Last name for bootstrap admin")
	cmd.Flags().Bool("bootstrap-reset-credentials", false, "Allow bootstrap account entries with reset_credentials=true to update existing password hashes")

	cmd.Flags().Bool("strict-control-plane", false, "Fail (exit 1) if post-provision control-plane validation has warnings")

	return cmd
}

func runProvision(cmd *cobra.Command, rc *resolvedCluster, only, version string, dryRun, force, ignoreValidation, skipDataMigrationCheck bool) error {
	manifest := rc.Manifest
	manifestPath := rc.ManifestPath
	out := cmd.OutOrStdout()

	ux.Heading(out, fmt.Sprintf("Provisioning cluster from manifest: %s", manifestPath))
	fmt.Fprintf(out, "Cluster type: %s, Profile: %s\n", manifest.Type, manifest.Profile)
	fmt.Fprintf(out, "Phase: %s\n\n", only)

	if dryRun {
		fmt.Fprintln(out, "[DRY-RUN MODE - No changes will be made]")
	}

	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	var phase orchestrator.Phase
	switch only {
	case "infrastructure":
		phase = orchestrator.PhaseInfrastructure
	case "applications":
		phase = orchestrator.PhaseApplications
	case "interfaces":
		phase = orchestrator.PhaseInterfaces
	case "all":
		phase = orchestrator.PhaseAll
	default:
		return fmt.Errorf("invalid phase: %s (must be infrastructure, applications, interfaces, or all)", only)
	}

	if err := checkLocalSpace(out); err != nil {
		return err
	}

	if err := validateProvisionMeshIdentity(manifest, meshIdentityRemediation(rc)); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}

	if err := validateIngressBundleIDs(manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}

	if err := validateClusteredFoghornDatabases(manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}

	if err := validateRequiredServiceDependencies(manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}

	if phaseRequiresGatewayMeshValidation(phase) {
		if err := validateGatewayMeshCoverage(manifest); err != nil {
			return fmt.Errorf("invalid manifest: %w", err)
		}
		if err := validateInternalGRPCTLSCoverage(manifest); err != nil {
			return fmt.Errorf("invalid manifest: %w", err)
		}
	}

	frozenManifest, releaseSelector, releaseVersion, err := freezeProvisionReleaseManifestWithFetchOptions(manifest, resolveUpgradeVersion(cmd, manifest, version), rc.ReleaseRepos, provisionReleaseFetchOptions())
	if err != nil {
		return err
	}
	manifest = frozenManifest
	rc.Manifest = frozenManifest
	if releaseSelector != releaseVersion {
		fmt.Fprintf(out, "Platform release: %s -> %s\n\n", releaseSelector, releaseVersion)
	} else {
		fmt.Fprintf(out, "Platform release: %s\n\n", releaseVersion)
	}

	// Clean install is the from-scratch path, so it must honor the SAME fetched-release compatibility gate as
	// `release apply` / `cluster upgrade`: fetch the concrete release manifest and fail closed if this CLI is below the
	// release's min_cli_version or is missing a required reconciliation transition, BEFORE planning or mutating
	// anything. Without this a too-old CLI could greenfield-install a release whose transitions it cannot run. The
	// Remote fetches are cached; local release metadata is read through so errors and edited pins stay visible.
	provChannel, provResolved := gitops.ResolveVersion(releaseVersion)
	provGitops, provErr := gitops.FetchFromRepositories(gitops.FetchOptions{}, rc.ReleaseRepos, provChannel, provResolved)
	if provErr != nil {
		return fmt.Errorf("fetch release metadata for provision compatibility check: %w", provErr)
	}
	if compatErr := validateFetchedReleaseCompatibility(cmd.ErrOrStderr(), provGitops, unsafeCLIFloor(cmd)); compatErr != nil {
		return compatErr
	}

	// Load and validate shared env_files up front. SERVICE_TOKEN and other
	// shared platform secrets live in gitops (SOPS-encrypted); this is the
	// single source of truth for the entire provision run — bootstrap auth,
	// infrastructure credentials, and per-service env merges all read from
	// here. Running before the dry-run exit also catches missing age keys
	// and missing secrets before the operator commits to a live run.
	manifestDir := filepath.Dir(manifestPath)
	sharedEnv, err := rc.PreparedSharedEnv()
	if err != nil {
		return fmt.Errorf("load manifest env_files: %w", err)
	}
	clusterEnvs, err := rc.ClusterEnvs()
	if err != nil {
		return fmt.Errorf("load cluster env_files: %w", err)
	}
	if topologyErr := validateEdgeTelemetryTopology(manifest, sharedEnv); topologyErr != nil {
		return fmt.Errorf("invalid manifest: %w", topologyErr)
	}
	// Every Kafka authentication stage a provision run can render past open
	// derives the brokers' and clients' SASL passwords from this root, and a
	// new cluster starts enforced. The required-env preflight renders the open
	// stage, so it cannot see a missing root.
	if len(allKafkaClusters(manifest)) > 0 {
		if _, kafkaErr := kafkaAuthSecret(sharedEnv); kafkaErr != nil {
			return fmt.Errorf("load manifest env_files: %w", kafkaErr)
		}
	}

	planner := orchestrator.NewPlanner(manifest)
	plan, err := planner.Plan(ctx, orchestrator.ProvisionOptions{
		Phase:    phase,
		DryRun:   dryRun,
		Force:    force,
		Parallel: true,
	})
	if err != nil {
		return fmt.Errorf("failed to create execution plan: %w", err)
	}
	fullPlan := plan

	// A clean provision does NOT run the reconciliation-transition DAG (Check→Apply→Verify) — Quartermaster's
	// desired-state bootstrap establishes the relevant invariants (e.g. the storage descriptor) as part of install,
	// before the in-cell downstream services deploy. Assert every REQUIRED transition for this release is satisfiable by
	// a clean provision: one that must be EXECUTED fails closed and is routed to `release apply`, and a bootstrap-
	// established one must name its establishing service(s) AND have them SCHEDULED in this plan (checked against the
	// planned deploy set, not merely manifest enablement) — so a future required transition can never be silently
	// omitted on install. Runs after planning so the planned-phase membership is known; still before any mutation.
	provTransitions, tErr := selectReleaseTransitions(provGitops.PlatformVersion)
	if tErr != nil {
		return tErr
	}
	if satErr := assertProvisionSatisfiesTransitions(provGitops.PlatformVersion, plannedDeployNames(fullPlan, manifest), provTransitions); satErr != nil {
		return satErr
	}

	onlyServices := stringSliceFlag(cmd, "only-services")
	targetedProvision := len(onlyServices) > 0 || manifest.DatabaseDeployment != ""
	if len(onlyServices) > 0 {
		plan, err = filterProvisionPlan(plan, onlyServices)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Target services: %s\n\n", strings.Join(onlyServices, ", "))
	}

	// Artifact preflight for the FrameWorks SERVICE tier: every planned service artifact must RESOLVE (mode-aware —
	// image digest for docker, url+checksum per detected host arch for native) in the fetched release manifest before
	// the dry-run summary or any node/database mutation. Provision-only roles (nginx, observability, …) are dropped by
	// the classifier. INFRASTRUCTURE artifacts (Yugabyte/Kafka tarballs, ClickHouse/Postgres) are NOT preflighted here:
	// each infra role owns its own resolution contract (native tarball with a version↔URL drift check, package version,
	// or image), and each role resolves and validates its artifact when it runs.
	provServices, provClassifyErr := classifyUpgradeableServices(cmd, manifest, collectUpgradeableServices(plan))
	if provClassifyErr != nil {
		return provClassifyErr
	}
	preflightPool := ssh.NewPool(30*time.Second, stringFlag(cmd, "ssh-key").Value)
	preflightArchResolver := progressArchResolver(cmd.OutOrStdout(), provisioner.NewBaseProvisioner("preflight", preflightPool).DetectRemoteArch)
	if resolveErr := ensurePlannedArtifactsResolvable(ctx, provGitops, manifest, provServices, preflightArchResolver); resolveErr != nil {
		preflightPool.Close()
		return resolveErr
	}
	if rollbackErr := enforceRollbackBoundaries(ctx, out, preflightPool, manifest, provisionServiceMoves(manifest, plan)); rollbackErr != nil {
		preflightPool.Close()
		return rollbackErr
	}
	preflightPool.Close()

	if envErr := preflightProvisionRequiredEnv(out, plan, manifest, manifestDir, sharedEnv, clusterEnvs, rc.ReleaseRepos, ignoreValidation); envErr != nil {
		return envErr
	}

	// Show plan. In dry-run mode, annotate each task with a desired-vs-observed
	// config diff summary so operators see the real change surface before applying.
	annotateTask := func(task *orchestrator.Task) string { return "" }
	dryRunContractErr := func() error { return nil }
	if dryRun {
		compareFn, contractFn, cleanup := buildDryRunTaskCompare(ctx, cmd, rc, manifest, manifestDir, sharedEnv)
		if cleanup != nil {
			defer cleanup()
		}
		annotateTask = compareFn
		dryRunContractErr = contractFn
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Execution Plan:")
	for i, batch := range plan.Batches {
		fmt.Fprintf(cmd.OutOrStdout(), "  Batch %d (parallel):\n", i+1)
		for _, task := range batch {
			suffix := annotateTask(task)
			if task.ClusterID != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "    - %s (%s) on %s [cluster: %s]%s\n", task.Name, task.Type, task.Host, task.ClusterID, suffix)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "    - %s (%s) on %s%s\n", task.Name, task.Type, task.Host, suffix)
			}
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "\nTotal tasks: %d\n\n", len(plan.AllTasks))

	if dryRun {
		if err := dryRunContractErr(); err != nil {
			return fmt.Errorf("service env contract: %w", err)
		}
		if !targetedProvision {
			printDryRunRemovedServicePlacementPlan(ctx, cmd, manifest, phase, sharedEnv)
		}
		if !targetedProvision && phaseConvergesInfrastructure(phase) {
			mmPool := ssh.NewPool(30*time.Second, stringFlag(cmd, "ssh-key").Value)
			if mmErr := reconcileStaleKafkaMirrorMakerWorkersOverSSH(ctx, out, manifest, mmPool, true); mmErr != nil {
				fmt.Fprintf(out, "Removed kafka-mirrormaker worker plan: inconclusive: %v\n\n", mmErr)
			}
			mmPool.Close()
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Dry-run complete. Use without --dry-run to execute.")
		return nil
	}

	// A full `--only applications` phase runs against already-live infrastructure, so its plan contains NO infrastructure tasks —
	// which means the inline database barriers inside executeProvision never fire. Initialize the (already-running)
	// databases/Kafka/ClickHouse BEFORE the application plan executes, so an application never starts or validates
	// against an uninitialized or stale schema. For PhaseAll the inline barriers already do this during executeProvision;
	// postdeploy migrations and seeds still run after executeProvision below for full, non-service-targeted phases.
	// `--only-services` is intentionally surgical: its documented contract requires dependencies to already be ready.
	preInitRan := false
	if phase == orchestrator.PhaseApplications && !targetedProvision {
		ux.Heading(out, "Initializing infrastructure before applications")
		if err := runInit(cmd, rc, "all"); err != nil {
			return fmt.Errorf("pre-application infrastructure init: %w", err)
		}
		preInitRan = true
	}

	// Release-level data-migration gate for the full APPLICATIONS-only phase: the pre-init above has already initialized the
	// (already-live) databases, so it runs here — after DB init, before the application plan. For PhaseAll the gate runs
	// INSIDE executeProvision, at the first application batch (after the in-cell DB-init barriers), so a greenfield
	// install reaches it only once the database and its `_schema_baseline` provenance exist. No-op when the catalog
	// declares no data migrations.
	if phase == orchestrator.PhaseApplications && !targetedProvision {
		if skipDataMigrationCheck {
			fmt.Fprintln(out, "[provision] WARNING: --skip-data-migration-check active; deploy runners, complete and verify every required migration, then rerun without this flag.")
		} else {
			meteringSources, msErr := plannedMeteringSources(plan, provisionTaskEnvRenderer(manifest, manifestDir, sharedEnv, clusterEnvs, rc.ReleaseRepos))
			if msErr != nil {
				return fmt.Errorf("[provision] %w", msErr)
			}
			dmPool := ssh.NewPool(30*time.Second, stringFlag(cmd, "ssh-key").Value)
			// PhaseApplications: the pre-init above already initialized the (already-live) infrastructure, so no database
			// task is pending — dbInfraPending is false.
			dmErr := runProvisionDataMigrationPreflight(ctx, cmd, rc, dmPool, manifest, releaseVersion, false, meteringSources)
			dmPool.Close()
			if dmErr != nil {
				return dmErr
			}
		}
	}

	if err := executeProvision(ctx, cmd, rc, manifest, plan, phase, targetedProvision, force, ignoreValidation, skipDataMigrationCheck, manifestDir, sharedEnv, clusterEnvs, rc.ReleaseRepos, releaseVersion); err != nil {
		return fmt.Errorf("provisioning failed: %w", err)
	}

	if rc.Source == inventory.SourceManifestFlag {
		rememberLastManifest(cmd, rc.ManifestPath)
	}

	initRan, seedsRan := preInitRan, false
	if phaseRunsPostProvisionInit(phase) && !targetedProvision {
		// Skip the post-provision init pass when it already ran BEFORE the application plan (PhaseApplications, above) —
		// re-running would be a redundant idempotent pass. PhaseAll still reconciles here as the catch-up after the
		// inline infra-batch barriers. Postdeploy migrations and seeds run for both full phases.
		if !preInitRan {
			ux.Heading(out, "Reconciling platform data")
			if err := runInit(cmd, rc, "all"); err != nil {
				return fmt.Errorf("cluster init: %w", err)
			}
			initRan = true
		}
		// Postdeploy migrations converge the target release's backfills/constraints. init applies only EXPAND, so on a
		// clean redeploy onto PRESERVED databases the release's postdeploy work (e.g. backfills, added constraints) would
		// otherwise stay unapplied. Run it here — after services are deployed (executeProvision) and expand is applied
		// (init), before the edge target sync and success — mirroring release apply's postdeploy phase. Pinned to the
		// frozen concrete releaseVersion; a no-op when the target declares no postdeploy migrations. Its gate requires the
		// data migrations the pre-deploy gate let through on databases created at or after their release, so those run
		// first, through the services just deployed.
		dmPool := ssh.NewPool(30*time.Second, stringFlag(cmd, "ssh-key").Value)
		dmErr := runCreatedDatabaseDataMigrations(ctx, cmd, rc, dmPool, releaseVersion)
		dmPool.Close()
		if dmErr != nil {
			return dmErr
		}
		if err := runMigrate(cmd, rc, false, "postdeploy", true, releaseVersion, false, false); err != nil {
			return fmt.Errorf("postdeploy migrations: %w", err)
		}
		if err := runSeed(cmd, rc, false, true); err != nil {
			return fmt.Errorf("cluster seed: %w", err)
		}
		seedsRan = true
	}

	if err := syncProvisionedEdgeReleaseTarget(cmd, rc, manifest, phase, targetedProvision, sharedEnv); err != nil {
		return err
	}

	renderProvisionSummary(ctx, cmd, rc, only, initRan, seedsRan)
	return nil
}

// syncProvisionedEdgeReleaseTarget points the edge targets at the provisioned
// release. A targeted provision (such as --only-services) leaves them alone.
func syncProvisionedEdgeReleaseTarget(cmd *cobra.Command, rc *resolvedCluster, manifest *inventory.Manifest, phase orchestrator.Phase, targeted bool, sharedEnv map[string]string) error {
	if !phaseSyncsEdgeReleaseTarget(phase) || targeted {
		return nil
	}
	ux.Heading(cmd.OutOrStdout(), "Syncing edge release target")
	if err := syncClusterEdgeReleaseTargetFollowing(cmd, rc, manifest.ResolvedChannel(), sharedEnv); err != nil {
		return fmt.Errorf("the services were already provisioned, but the edge release target sync stopped: %w", err)
	}
	return nil
}

func filterProvisionPlan(plan *orchestrator.ExecutionPlan, selectors []string) (*orchestrator.ExecutionPlan, error) {
	if plan == nil {
		return nil, fmt.Errorf("provision plan is required")
	}
	wanted := make(map[string]struct{}, len(selectors))
	for _, selector := range selectors {
		selector = strings.TrimSpace(selector)
		if selector != "" {
			wanted[selector] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return plan, nil
	}

	matched := make(map[string]struct{}, len(wanted))
	filtered := &orchestrator.ExecutionPlan{Manifest: plan.Manifest}
	for _, batch := range plan.Batches {
		selectedBatch := make([]*orchestrator.Task, 0, len(batch))
		for _, task := range batch {
			selected := false
			for _, key := range []string{task.ServiceID, task.Type, task.Name} {
				if _, ok := wanted[key]; ok {
					matched[key] = struct{}{}
					selected = true
				}
			}
			if selected {
				selectedBatch = append(selectedBatch, task)
				filtered.AllTasks = append(filtered.AllTasks, task)
			}
		}
		if len(selectedBatch) > 0 {
			filtered.Batches = append(filtered.Batches, selectedBatch)
		}
	}

	missing := make([]string, 0)
	for selector := range wanted {
		if _, ok := matched[selector]; !ok {
			missing = append(missing, selector)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("requested service(s) are not enabled in the selected phase: %s", strings.Join(missing, ", "))
	}
	return filtered, nil
}

func phaseRunsPostProvisionInit(phase orchestrator.Phase) bool {
	switch phase {
	case orchestrator.PhaseApplications, orchestrator.PhaseAll:
		return true
	default:
		return false
	}
}

// phaseConvergesInfrastructure reports whether a provision phase owns host
// infrastructure placement, including removal of MirrorMaker2 workers the
// manifest no longer declares.
func phaseConvergesInfrastructure(phase orchestrator.Phase) bool {
	return phase == orchestrator.PhaseInfrastructure || phase == orchestrator.PhaseAll
}

func phaseSyncsEdgeReleaseTarget(phase orchestrator.Phase) bool {
	switch phase {
	case orchestrator.PhaseApplications, orchestrator.PhaseAll:
		return true
	default:
		return false
	}
}

// freezeProvisionReleaseManifest pins the manifest to the concrete release its
// channel resolves to.
func freezeProvisionReleaseManifest(manifest *inventory.Manifest, releaseRepos []string) (*inventory.Manifest, string, string, error) {
	if manifest == nil {
		return nil, "", "", fmt.Errorf("manifest is required")
	}
	return freezeProvisionReleaseManifestWithFetchOptions(manifest, manifest.ResolvedChannel(), releaseRepos, provisionReleaseFetchOptions())
}

// provisionReleaseFetchOptions bypasses the channel cache so a provision run
// resolves the channel's current release, not a cached earlier one.
func provisionReleaseFetchOptions() gitops.FetchOptions {
	return gitops.FetchOptions{
		LatestTTL:      -time.Nanosecond,
		LatestMaxStale: -time.Nanosecond,
	}
}

// freezeProvisionReleaseManifestWithFetchOptions resolves selector (a channel or
// a concrete vX.Y.Z) once and returns a manifest copy whose channel is that
// concrete release, so every task in the run renders the same release.
func freezeProvisionReleaseManifestWithFetchOptions(manifest *inventory.Manifest, selector string, releaseRepos []string, opts gitops.FetchOptions) (*inventory.Manifest, string, string, error) {
	if manifest == nil {
		return nil, "", "", fmt.Errorf("manifest is required")
	}
	version, err := resolveConcretePlatformVersion(releaseRepos, selector, opts)
	if err != nil {
		return nil, selector, "", err
	}
	frozen := *manifest
	frozen.Channel = version
	return &frozen, selector, version, nil
}

// validateIngressBundleIDs rejects manifests with unsafe TLS bundle ids.
// Must run before tasks: the post-task ingress registration hook downgrades
// errors to warnings, which would silently half-apply a poisoned id.
func validateIngressBundleIDs(manifest *inventory.Manifest) error {
	if manifest == nil {
		return nil
	}
	for bundleID := range manifest.TLSBundles {
		if !ingress.IsValidBundleID(bundleID) {
			return fmt.Errorf("tls_bundles[%q]: bundle id must match lowercase alphanumeric+hyphen (max 128, no leading hyphen)", bundleID)
		}
		if bundleID == ingress.TenantAliasDirName {
			return fmt.Errorf("tls_bundles[%q]: bundle id is reserved (Privateer materializes tenant-alias certs under that directory)", bundleID)
		}
	}
	for siteID, cfg := range manifest.IngressSites {
		if cfg.TLSBundleID == "" {
			continue
		}
		if !ingress.IsValidBundleID(cfg.TLSBundleID) {
			return fmt.Errorf("ingress_sites[%q].tls_bundle_id %q is not a valid bundle id", siteID, cfg.TLSBundleID)
		}
		if cfg.TLSBundleID == ingress.TenantAliasDirName {
			return fmt.Errorf("ingress_sites[%q].tls_bundle_id %q is reserved (Privateer materializes tenant-alias certs under that directory)", siteID, cfg.TLSBundleID)
		}
	}
	return nil
}

func validateProvisionMeshIdentity(manifest *inventory.Manifest, remediation string) error {
	if manifest == nil {
		return fmt.Errorf("manifest is required")
	}
	svc, ok := manifest.Services["privateer"]
	if !ok || !svc.Enabled {
		// Every platform listener binds loopback and the host's WireGuard
		// address, and hosts reach each other only over the mesh, so a
		// cluster without Privateer runs on a single host.
		if len(manifest.Hosts) > 1 {
			return fmt.Errorf("a cluster of %d hosts needs the WireGuard mesh: enable the privateer service and give every host a wireguard_ip. Services listen only on loopback and the WireGuard address, so hosts without the mesh cannot reach each other\n\n%s", len(manifest.Hosts), remediation)
		}
		return nil
	}
	hosts := orchestrator.EffectivePrivateerHostsForManifest(svc, manifest)
	if err := meshutil.ValidateIdentity(manifest, hosts); err != nil {
		return fmt.Errorf("%w\n\n%s\nThen commit cluster.yaml and hosts inventory changes before provisioning", err, remediation)
	}
	return nil
}

func meshIdentityRemediation(rc *resolvedCluster) string {
	if rc == nil {
		return "Run: frameworks mesh wg generate --manifest <cluster.yaml>"
	}
	switch rc.Source {
	case inventory.SourceGithubRepoFlag, inventory.SourceGithubRepoEnv:
		cluster := rc.Cluster
		if cluster == "" {
			cluster = "<cluster>"
		}
		return fmt.Sprintf("Run against a local checkout: frameworks mesh wg generate --gitops-dir <checkout> --cluster %s", cluster)
	default:
		return fmt.Sprintf("Run: frameworks mesh wg generate --manifest %s", rc.ManifestPath)
	}
}

// renderProvisionSummary prints the multi-line Result block and the Next:
// block for a successful provision. Both degrade cleanly in CI / JSON modes
// via the ux helpers.
func renderProvisionSummary(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, only string, initRan, seedsRan bool) {
	out := cmd.OutOrStdout()
	manifest := rc.Manifest

	// Build a fresh readiness report after post-provision init/seed work.
	// The earlier validateControlPlane call inside postProvisionFinalize may
	// have seen pre-init state.
	adminBootstrapped, _ := cmd.Flags().GetString("bootstrap-admin-email") //nolint:errcheck // flag always exists
	report := buildControlPlaneReport(ctx, manifest, collectRuntimeForReadinessOnly(rc), nil)

	// If the readiness check couldn't run (no service token), we don't know
	// whether an admin account exists — report state honestly as "unknown"
	// rather than inferring from a no-warnings-means-healthy heuristic.
	adminField := ux.ResultField{
		Key: "operator account",
	}
	switch {
	case !report.Checked && adminBootstrapped == "":
		adminField.OK = false
		adminField.Detail = "unknown (no service token to re-check)"
	case adminBootstrapped != "":
		adminField.OK = true
		adminField.Detail = adminBootstrapped
	default:
		// Report was checked: derive existence from the operator-account warning.
		adminExists := true
		for _, w := range report.Warnings {
			if w.Subject == "control-plane.operator-account" {
				adminExists = false
			}
		}
		adminField.OK = adminExists
		adminField.Detail = adminDetail(adminExists, "")
	}

	fields := []ux.ResultField{
		{Key: "infrastructure", OK: true, Detail: "all batches succeeded"},
		{Key: "control-plane", OK: report.OK(), Detail: controlPlaneDetail(report)},
		adminField,
	}
	if initRan || seedsRan {
		fields = append(fields,
			ux.ResultField{Key: "init", OK: initRan, Detail: "postgres/kafka/clickhouse"},
			ux.ResultField{Key: "seeds", OK: seedsRan, Detail: "static SQL-owned data"},
		)
	}
	fields = append(fields, ux.ResultField{
		Key:    "phase",
		OK:     true,
		Detail: only,
	})
	ux.Result(out, fields)

	// Compose next-steps from readiness remediations + workflow defaults.
	var steps []ux.NextStep
	for _, w := range report.Warnings {
		if w.Remediation.Cmd == "" && w.Remediation.Why == "" {
			continue
		}
		steps = append(steps, ux.NextStep{Cmd: w.Remediation.Cmd, Why: w.Remediation.Why})
	}
	// Point at cluster doctor either way — after success to verify, or
	// after a no-check run so the operator can re-verify with SOPS access.
	switch {
	case report.OK():
		steps = append(steps, ux.NextStep{
			Cmd: "frameworks cluster doctor",
			Why: "Verify the control plane and run a final health check.",
		})
	case !report.Checked:
		steps = append(steps, ux.NextStep{
			Cmd: "frameworks cluster doctor",
			Why: "The post-run summary couldn't re-verify the control plane — doctor can, given SOPS access to the manifest env_files.",
		})
	}
	ux.PrintNextSteps(out, steps)
}

func collectRuntimeForReadinessOnly(rc *resolvedCluster) map[string]any {
	// Re-resolve what we need from manifest + shared env just for the final
	// readiness recheck. Keep this separate from the provision runtimeData
	// map so changes to one don't leak into the other.
	data := map[string]any{}
	if qmAddr, err := resolveServiceGRPCAddr(rc.Manifest, "quartermaster", defaultGRPCPort("quartermaster")); err == nil {
		data["quartermaster_grpc_addr"] = qmAddr
	}
	if id := contextSystemTenantID(rc); id != "" {
		data["system_tenant_id"] = id
	}
	// service_token comes from manifest shared env; we can't read that here
	// without triggering SOPS decryption. If it's missing, readiness
	// downgrades to no-check, which is fine for the summary case.
	return data
}

func controlPlaneDetail(r readiness.Report) string {
	if !r.Checked {
		return "not re-verified (no service token available to post-run summary)"
	}
	if len(r.Warnings) == 0 {
		return "healthy"
	}
	if len(r.Warnings) == 1 {
		return "1 warning — see Next"
	}
	return fmt.Sprintf("%d warnings — see Next", len(r.Warnings))
}

func defaultPort(serviceID string) int {
	port, ok := servicedefs.DefaultPort(serviceID)
	if !ok {
		panic(fmt.Sprintf("missing default port for service %q", serviceID))
	}
	return port
}

func defaultGRPCPort(serviceID string) int {
	port, ok := servicedefs.DefaultGRPCPort(serviceID)
	if !ok {
		panic(fmt.Sprintf("missing default gRPC port for service %q", serviceID))
	}
	return port
}

func redisURLWithOptionalPassword(addr string, password string) string {
	if password == "" {
		return fmt.Sprintf("redis://%s", addr)
	}
	return fmt.Sprintf("redis://:%s@%s", url.QueryEscape(password), addr)
}

func adminDetail(exists bool, bootstrapEmail string) string {
	if exists {
		if bootstrapEmail != "" {
			return bootstrapEmail
		}
		return "present"
	}
	return "missing"
}

// provisionedTask tracks a successfully provisioned task for rollback
type provisionedTask struct {
	task   *orchestrator.Task
	host   inventory.Host
	config provisioner.ServiceConfig
}

type taskProvisionOutcome struct {
	config      provisioner.ServiceConfig
	preexisting bool
	running     bool
	deferred    bool
	// changed is true when the role's provision or initialize ran; a step
	// its prechecks found converged leaves it false.
	changed bool
}

// plannedDeployNames returns the set of DEPLOY names scheduled in this provision plan (the application-tier services
// collectUpgradeableServices surfaces, resolved to deploy names). Used to hold a bootstrap-established transition's
// AfterServices to a service that is actually being deployed THIS run — not merely enabled in the manifest.
func plannedDeployNames(plan *orchestrator.ExecutionPlan, manifest *inventory.Manifest) map[string]bool {
	out := map[string]bool{}
	if plan == nil || manifest == nil {
		return out
	}
	for _, id := range collectUpgradeableServices(plan) {
		cfg, ok := manifest.Services[id]
		if !ok {
			continue
		}
		if dn, err := resolveDeployName(id, cfg); err == nil {
			out[dn] = true
		}
	}
	return out
}

// executeProvision runs the provisioning tasks
func executeProvision(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, manifest *inventory.Manifest, plan *orchestrator.ExecutionPlan, phase orchestrator.Phase, targetedProvision, force, ignoreValidation, skipDataMigrationCheck bool, manifestDir string, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, releaseRepos []string, releaseVersion string) error {
	sshKey := stringFlag(cmd, "ssh-key").Value
	sshPool := ssh.NewPool(30*time.Second, sshKey)
	defer sshPool.Close()

	if err := ensureNodeHosts(ctx, cmd, manifest, plan, sshPool, force); err != nil {
		return err
	}

	// Bootstrap and finalization helpers dial Quartermaster / Purser /
	// Commodore from the operator host. When the operator is off-mesh those
	// gRPC endpoints are unreachable directly, so route every operator-
	// originated call through SSH local-forwards. The session is closed when
	// executeProvision returns, releasing all tunnels. It is passed
	// explicitly to the helpers that need it — keeping it out of runtimeData
	// avoids leaking a live control object into provisioner metadata.
	raSession, raErr := remoteaccess.OpenSession(remoteaccess.Options{
		Manifest:      manifest,
		SSHKeyPath:    sshKey,
		AllowInsecure: isDevProfile(manifest),
	})
	if raErr != nil {
		return fmt.Errorf("open remote-access session: %w", raErr)
	}
	defer raSession.Close()

	if err := ensureProvisionGeoIP(ctx, cmd.OutOrStdout(), manifest, manifestDir, sharedEnv, sshPool); err != nil {
		return err
	}

	runtimeData, err := provisionRuntimeData(manifest, manifestDir, sharedEnv)
	if err != nil {
		return err
	}
	if err := refreshInternalCABundle(cmd.OutOrStdout(), manifest, rc.ManifestPath, rc.SourcePersistsManifest, runtimeData); err != nil {
		return fmt.Errorf("refresh the internal CA bundle: %w", err)
	}
	// Each provision run moves a Kafka cluster's authentication one stage.
	if err := resolveKafkaAuthStages(ctx, sshPool, manifest, runtimeData, true); err != nil {
		return fmt.Errorf("kafka authentication stage: %w", err)
	}
	if provisionNeedsExistingClusterOwners(plan) {
		resolveErr := runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "resolve cluster owner tenants", func(resolveCtx context.Context) error {
			return resolveExistingClusterOwners(resolveCtx, manifest, runtimeData, raSession)
		})
		if resolveErr != nil {
			return fmt.Errorf("resolve cluster owner tenants for livepeer-gateway: %w", resolveErr)
		}
	}

	ybRolls := map[string]*yugabyteRoll{}
	defaultRoll := &yugabyteRoll{}
	defaultRoll.init()
	for _, deployment := range manifest.SQLDeployments() {
		if !deployment.Config.IsYugabyte() {
			continue
		}
		view, err := manifest.WithDatabaseDeployment(deployment.Name)
		if err != nil {
			return err
		}
		roll := newYugabyteRoll(ctx, cmd.OutOrStdout(), view, sshPool, plan)
		if host, ok := roll.servingHost(); ok {
			if err := refuseDuringYugabyteRelayoutFn(ctx, sshPool, host, deployment.Config); err != nil {
				return err
			}
		}
		for _, node := range deployment.Config.Nodes {
			ybRolls[node.Host] = roll
		}
	}

	dataMigrationGateRan := false
	var pendingQuartermasterTasks []string
	for batchNum, batch := range plan.Batches {
		// Release-level data-migration gate for PhaseAll: run ONCE, immediately before the first application batch. By
		// this point the in-cell database-init barriers below have run in earlier batches (baseline schema + expand
		// applied), so the databases and their `_schema_baseline` provenance exist, and no application binary has
		// deployed yet. PhaseApplications runs the same gate before executeProvision (after its explicit pre-init).
		if phase == orchestrator.PhaseAll && !targetedProvision && !dataMigrationGateRan && batchContainsApplicationTask(batch) {
			dataMigrationGateRan = true
			if skipDataMigrationCheck {
				fmt.Fprintln(cmd.OutOrStdout(), "[provision] WARNING: --skip-data-migration-check active; pre-deploy data migration gate bypassed.")
			} else {
				// The gate reads the initialized database, so every database-infrastructure task it depends on must be in an
				// EARLIER batch. If a database task is co-scheduled with (or after) this first application batch, the gate
				// fails closed rather than reading a half-initialized database.
				dbInfraPending := batchesContainDatabaseInfra(plan.Batches[batchNum:])
				meteringSources, msErr := plannedMeteringSources(plan, provisionTaskEnvRenderer(manifest, manifestDir, sharedEnv, clusterEnvs, releaseRepos))
				if msErr != nil {
					return fmt.Errorf("[provision] %w", msErr)
				}
				if err := runProvisionDataMigrationPreflight(ctx, cmd, rc, sshPool, manifest, releaseVersion, dbInfraPending, meteringSources); err != nil {
					return err
				}
			}
		}
		if batchContainsService(batch, "clickhouse") {
			stage, err := surveyClickHouseClusterAuth(ctx, sshPool, manifest)
			if err != nil {
				return fmt.Errorf("[provision] clickhouse credential survey: %w", err)
			}
			runtimeData[clickhouseAuthStageKey] = stage
		}
		ux.Subheading(cmd.OutOrStdout(), fmt.Sprintf("Executing Batch %d/%d (%d task(s))", batchNum+1, len(plan.Batches), len(batch)))

		type batchResult struct {
			task        *orchestrator.Task
			host        inventory.Host
			outcome     *taskProvisionOutcome
			runtimeData map[string]any // per-task copy; new keys merged back after batch
		}
		type batchFailure struct {
			task *orchestrator.Task
			err  error
		}

		var (
			mu             sync.Mutex
			results        []batchResult
			batchCompleted []provisionedTask
			batchFailures  []batchFailure
		)

		// Tasks in one batch are independent. Let every task reach a definitive
		// result so a fast sibling failure cannot cancel and masquerade as a
		// different host's deployment failure. Yugabyte nodes on a running universe
		// still take turns inside the batch; the roll fixes their order here.
		seenRolls := map[*yugabyteRoll]bool{}
		for hostName, roll := range ybRolls {
			if seenRolls[roll] {
				continue
			}
			seenRolls[roll] = true
			var cohort []*orchestrator.Task
			for _, task := range batch {
				if ybRolls[task.Host] == ybRolls[hostName] {
					cohort = append(cohort, task)
				}
			}
			roll.beginBatch(cohort)
		}
		var g errgroup.Group
		for _, task := range batch {
			task := task
			host, ok := manifest.GetHost(task.Host)
			if !ok {
				return fmt.Errorf("host %s not found in manifest", task.Host)
			}

			// Snapshot runtimeData so each goroutine has its own copy.
			// New keys written by provisioning helpers (enrollment tokens,
			// telemetry keys) are collected per-task and merged back sequentially.
			taskRD := make(map[string]any, len(runtimeData))
			for k, v := range runtimeData {
				taskRD[k] = v
			}

			ybRoll := defaultRoll
			if task.Type == "yugabyte" && ybRolls[task.Host] != nil {
				ybRoll = ybRolls[task.Host]
			}
			g.Go(func() error {
				fmt.Fprintf(cmd.OutOrStdout(), "  Provisioning %s on %s...\n", task.Name, task.Host)
				stopProgress := startTaskProgressLogger(cmd, task, 15*time.Second)
				outcome, err := ybRoll.run(ctx, task, host, func(beforeChange func() error) (*taskProvisionOutcome, error) {
					return provisionTask(ctx, task, host, sshPool, manifest, force, ignoreValidation, taskRD, manifestDir, sharedEnv, clusterEnvs, releaseRepos, beforeChange)
				})
				stopProgress()
				if err != nil {
					if task.Type == "privateer" {
						diagCtx, diagCancel := context.WithTimeout(ctx, 20*time.Second)
						capturePrivateerDiagnostics(diagCtx, cmd.OutOrStdout(), host, sshPool)
						diagCancel()
					}
					mu.Lock()
					batchFailures = append(batchFailures, batchFailure{task: task, err: err})
					mu.Unlock()
					return nil
				}

				mu.Lock()
				results = append(results, batchResult{task: task, host: host, outcome: outcome, runtimeData: taskRD})
				if !outcome.preexisting {
					batchCompleted = append(batchCompleted, provisionedTask{task: task, host: host, config: outcome.config})
				}
				mu.Unlock()

				if task.Type != "quartermaster" {
					ux.Success(cmd.OutOrStdout(), fmt.Sprintf("%s provisioned", task.Name))
				}
				return nil
			})
		}

		if err := g.Wait(); err != nil {
			return fmt.Errorf("wait for provision batch: %w", err)
		}
		if len(batchFailures) > 0 {
			sort.Slice(batchFailures, func(i, j int) bool {
				return batchFailures[i].task.Name < batchFailures[j].task.Name
			})
			failures := make([]error, 0, len(batchFailures))
			for _, failure := range batchFailures {
				failures = append(failures, fmt.Errorf("failed to provision %s: %w", failure.task.Name, failure.err))
			}
			err := errors.Join(failures...)
			ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Batch failed: %v", err))
			fmt.Fprintln(cmd.OutOrStdout(), "  Checking current batch for rollback-safe cleanup candidates...")
			rollbackProvisionedTasks(ctx, cmd, sshPool, batchCompleted)
			return err
		}

		// Merge per-task runtimeData back into the shared map.
		// Map-valued entries need deep merging so parallel tasks do not
		// clobber each other's discoveries.
		for _, r := range results {
			for k, v := range r.runtimeData {
				if newMap, ok := v.(map[string]string); ok {
					if existing, exists := runtimeData[k].(map[string]string); exists {
						for mk, mv := range newMap {
							existing[mk] = mv
						}
						continue
					}
				}
				runtimeData[k] = v
			}
		}

		// Post-batch side effects run sequentially after all tasks complete.
		// QM bootstrap runs once, after the batch that finishes the last
		// Quartermaster replica, and reconciles tenants/clusters/nodes/ingress/
		// service_registry from the rendered desired-state file. The mesh
		// reachability check below needs every replica up.
		for _, r := range results {
			if r.task.Type == "quartermaster" {
				pendingQuartermasterTasks = append(pendingQuartermasterTasks, r.task.Name)
			}
		}
		if len(pendingQuartermasterTasks) > 0 && !remainingBatchesContainService(plan.Batches[batchNum+1:], "quartermaster") {
			fmt.Fprintln(cmd.OutOrStdout(), "  Running Cluster Bootstrap (System Tenant)...")
			bootstrapYAML, renderErr := renderBootstrapYAML(cmd, manifest, manifestDir, sharedEnv)
			if renderErr != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Bootstrap render failed: %v", renderErr))
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "bootstrap render failed after services were provisioned")
				return fmt.Errorf("bootstrap render failed: %w", renderErr)
			}
			runtimeData["bootstrap_desired_state"] = bootstrapYAML

			if err := runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "quartermaster bootstrap", func(bootstrapCtx context.Context) error {
				return runServiceBootstrap(bootstrapCtx, cmd, manifest, sshPool, "quartermaster", bootstrapYAML, nil)
			}); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Bootstrap failed: %v", err))
				diagCtx, diagCancel := context.WithTimeout(ctx, 12*time.Second)
				captureQuartermasterDiagnostics(diagCtx, cmd.OutOrStdout(), manifest, sshPool)
				diagCancel()
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "Quartermaster bootstrap failed after services were provisioned")
				return fmt.Errorf("bootstrap failed: %w", err)
			}

			// Pull system_tenant_id from QM via gRPC; the readiness report and
			// downstream bootstrap-admin user creation need it. Alias→UUID is
			// QM-owned data and never read directly from the CLI.
			var systemTenantID string
			idErr := runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "resolve system tenant", func(systemTenantCtx context.Context) error {
				var resolveErr error
				systemTenantID, resolveErr = resolveSystemTenantIDViaQM(systemTenantCtx, manifest, runtimeData, raSession)
				return resolveErr
			})
			if idErr != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Resolve system tenant: %v", idErr))
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "control-plane data resolution failed")
				return fmt.Errorf("resolve system tenant: %w", idErr)
			}
			runtimeData["system_tenant_id"] = systemTenantID
			if qmAddr, addrErr := resolveServiceGRPCAddr(manifest, "quartermaster", defaultGRPCPort("quartermaster")); addrErr == nil {
				runtimeData["quartermaster_grpc_addr"] = qmAddr
			}
			meshVerifyErr := runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "quartermaster mesh reachability", func(meshVerifyCtx context.Context) error {
				return verifyQuartermasterMeshReachability(meshVerifyCtx, cmd, manifest, sshPool)
			})
			if meshVerifyErr != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Quartermaster mesh reachability failed: %v", meshVerifyErr))
				fmt.Fprintln(cmd.OutOrStdout(), "  Services depend on quartermaster.internal for bootstrap and runtime discovery.")
				fmt.Fprintln(cmd.OutOrStdout(), "  Fix mesh reachability and re-run provisioning.")
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "Quartermaster mesh reachability validation failed")
				return fmt.Errorf("quartermaster mesh reachability failed: %w", meshVerifyErr)
			}
			// Pre-resolve every cluster's owner_tenant alias to its UUID so the
			// per-cluster gateway env injection can populate
			// FRAMEWORKS_CLUSTER_OWNER_TENANT_ID for non-platform clusters too
			// (private/customer/marketplace cluster gateways need correct
			// tenant attribution for telemetry, not just the system tenant).
			//
			// Hard-fail when any cluster runs livepeer-gateway: an empty
			// FRAMEWORKS_CLUSTER_OWNER_TENANT_ID disables gateway telemetry
			// entirely (Decklog rejects events with no tenant), so a silent
			// warning would turn a configuration error into invisible data
			// loss. Clusters without livepeer-gateway can degrade gracefully.
			var ownerMap map[string]string
			ownerErr := runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "resolve cluster owner tenants", func(ownerResolveCtx context.Context) error {
				var resolveErr error
				ownerMap, resolveErr = resolveClusterOwnerTenantIDs(ownerResolveCtx, manifest, runtimeData, raSession)
				return resolveErr
			})
			if ownerErr != nil {
				if anyClusterRunsLivepeerGateway(manifest) {
					ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Resolve cluster owner tenants: %v", ownerErr))
					fmt.Fprintln(cmd.OutOrStdout(), "\n  Cluster runs livepeer-gateway — owner tenant must resolve to UUID for telemetry attribution.")
					reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "cluster owner tenant resolution failed")
					return fmt.Errorf("resolve cluster owner tenants for livepeer-gateway clusters: %w", ownerErr)
				}
				ux.Warn(cmd.OutOrStdout(), fmt.Sprintf("Resolve cluster owner tenants: %v (no livepeer-gateway services — continuing)", ownerErr))
			} else {
				runtimeData["owner_tenant_ids_by_alias"] = ownerMap
			}

			ux.Success(cmd.OutOrStdout(), "System Tenant bootstrapped")
			for _, name := range pendingQuartermasterTasks {
				ux.Success(cmd.OutOrStdout(), fmt.Sprintf("%s provisioned", name))
			}
			pendingQuartermasterTasks = nil
		}

		if err := maybeReconcileBatchServiceClusterAssignments(ctx, cmd, batch, manifest, runtimeData, raSession); err != nil {
			ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Service-cluster reconciliation failed: %v", err))
			fmt.Fprintln(cmd.OutOrStdout(), "  Provisioned services were left running; fix the control-plane issue and run `frameworks cluster control-plane reconcile --domain assignments`.")
			return fmt.Errorf("service-cluster reconciliation failed: %w", err)
		}

		if batchContainsService(batch, "clickhouse") && runtimeData[clickhouseAuthStageKey] == provisioner.ClickHouseAuthStaged {
			if err := enforceStagedClickHouseAuth(ctx, cmd.OutOrStdout(), batch, func(task *orchestrator.Task) error {
				host, _ := manifest.GetHost(task.Host)
				_, err := provisionTask(ctx, task, host, sshPool, manifest, force, ignoreValidation, maps.Clone(runtimeData), manifestDir, sharedEnv, clusterEnvs, releaseRepos, nil)
				return err
			}, sshPool, manifest, runtimeData); err != nil {
				return fmt.Errorf("[provision] %w", err)
			}
		}

		if batchContainsService(batch, "yugabyte") && !remainingBatchesContainService(plan.Batches[batchNum+1:], "yugabyte") {
			fmt.Fprintln(cmd.OutOrStdout(), "")
			if err := verifyYugabyteCluster(ctx, cmd, manifest, sshPool); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Yugabyte cluster verification failed: %v", err))
				if !ignoreValidation {
					reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "Yugabyte verification failed")
					return fmt.Errorf("yugabyte cluster verification failed: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), "  Warning: continuing despite Yugabyte verification issues (--ignore-validation)")
			}
			ybTarget, ybErr := resolveMigrationTargetFromParts(manifest, releaseRepos, "")
			if ybErr != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("resolve migration target: %v", ybErr))
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "migration target resolution failed")
				return fmt.Errorf("resolve migration target: %w", ybErr)
			}
			if err := initializeDeferredYugabyte(ctx, cmd, manifest, sshPool, sharedEnv, clusterEnvs, ybTarget); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Yugabyte initialization failed: %v", err))
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "Yugabyte initialization failed")
				return fmt.Errorf("yugabyte initialization failed: %w", err)
			}
		}

		if batchContainsService(batch, "kafka-controller") && !remainingBatchesContainService(plan.Batches[batchNum+1:], "kafka-controller") {
			fmt.Fprintln(cmd.OutOrStdout(), "")
			if err := verifyKafkaControllerMesh(ctx, cmd, manifest, sshPool); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Kafka controller mesh verification failed: %v", err))
				if !ignoreValidation {
					reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "Kafka controller mesh verification failed")
					return fmt.Errorf("kafka controller mesh verification failed: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), "  Warning: continuing despite Kafka controller mesh issues (--ignore-validation)")
			}
		}

		if batchContainsService(batch, "kafka") && !remainingBatchesContainService(plan.Batches[batchNum+1:], "kafka") {
			fmt.Fprintln(cmd.OutOrStdout(), "")
			if err := initializeDeferredKafka(ctx, cmd, manifest, sshPool, runtimeData, sharedEnv, releaseRepos); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Kafka topic initialization failed: %v", err))
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "Kafka topic initialization failed")
				return fmt.Errorf("kafka topic initialization failed: %w", err)
			}
		}

		// Database schema + expand migrations run HERE — after the final infrastructure batch for each engine and before
		// any application batch — so a consumer never starts against a stale schema. Each engine has its own barrier
		// because they are distinct task types finishing in different batches; runInit re-runs them idempotently after
		// provisioning, and running them here also means `--only infrastructure` (which never reaches runInit) still
		// initializes every database. Each init is a no-op when its engine is disabled.
		//
		// ClickHouse: consumers (Periscope) read the expand schema (event_id, has_local_copy, the dedup view) from Kafka,
		// so those objects must exist before Periscope starts.
		if batchContainsService(batch, "clickhouse") && !remainingBatchesContainService(plan.Batches[batchNum+1:], "clickhouse") {
			fmt.Fprintln(cmd.OutOrStdout(), "")
			if err := initClickHouse(ctx, cmd, rc, sshPool); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("ClickHouse initialization failed: %v", err))
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "ClickHouse initialization failed")
				return fmt.Errorf("clickhouse initialization failed: %w", err)
			}
		}

		// Vanilla primary PostgreSQL initializes its schema HERE, so a postgres-backed application never starts against
		// an uninitialized schema. A Yugabyte primary may still declare standalone PostgreSQL instances; those tasks run
		// their own idempotent initialization in provisionTask and must not trigger initPostgres against Yugabyte before
		// the Yugabyte batches have run.
		if shouldInitializePrimaryPostgresAfterBatch(manifest, batch, plan.Batches[batchNum+1:]) {
			fmt.Fprintln(cmd.OutOrStdout(), "")
			if err := forEachDatabaseDeployment(manifest, func(view *inventory.Manifest) error {
				if view.Infrastructure.Postgres.IsYugabyte() {
					return nil
				}
				return initPostgres(ctx, cmd, rc.withDatabaseManifest(view), sshPool)
			}); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("PostgreSQL initialization failed: %v", err))
				reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "PostgreSQL initialization failed")
				return fmt.Errorf("postgres initialization failed: %w", err)
			}
		}

		// Mesh preflight gate: after a batch containing Privateer tasks,
		// verify mesh health before proceeding to application services.
		if batchContainsPrivateer(batch) && batchNum+1 < len(plan.Batches) {
			fmt.Fprintln(cmd.OutOrStdout(), "")
			privateerSvc := manifest.Services["privateer"]
			meshHosts := orchestrator.EffectivePrivateerHostsForManifest(privateerSvc, manifest)
			if manifest.DatabaseDeployment != "" {
				meshHosts = manifest.Infrastructure.Postgres.AllHosts()
			}
			if err := verifyMeshHealth(ctx, cmd, manifest, sshPool, meshHosts); err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Mesh verification failed: %v", err))
				fmt.Fprintln(cmd.OutOrStdout(), "  Services depend on mesh DNS for discovery.")
				fmt.Fprintln(cmd.OutOrStdout(), "  Fix mesh issues and re-run provisioning, or use --ignore-validation to skip.")
				if !ignoreValidation {
					reportAutomaticRollbackSkipped(cmd.OutOrStdout(), "mesh health verification failed")
					return fmt.Errorf("mesh health verification failed: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), "  Warning: continuing despite mesh issues (--ignore-validation)")
			}
		}

		fmt.Fprintln(cmd.OutOrStdout(), "")
	}

	// A service-targeted run must not reconcile the rest of the manifest. Cleanup is a
	// full-phase convergence operation and could otherwise remove an unrelated placement
	// merely because it was not part of this run's filtered plan.
	if !targetedProvision {
		if err := reconcileRemovedServicePlacements(ctx, cmd, manifest, phase, runtimeData, raSession, sshPool); err != nil {
			return fmt.Errorf("removed service placement reconciliation failed: %w", err)
		}
		if phaseConvergesInfrastructure(phase) {
			if err := reconcileStaleKafkaMirrorMakerWorkersOverSSH(ctx, cmd.OutOrStdout(), manifest, sshPool, false); err != nil {
				return fmt.Errorf("removed kafka-mirrormaker worker reconciliation failed: %w", err)
			}
		}
	}

	// Post-provision: bootstrap Purser cluster pricing, admin user, control-plane validation
	if !targetedProvision {
		if err := postProvisionFinalize(ctx, cmd, manifest, runtimeData, raSession); err != nil {
			return err
		}
	}

	return nil
}

// provisionRuntimeData returns the run-wide runtime data every provision task
// renders with before any batch adds discovered values: the shared
// SERVICE_TOKEN, the edge telemetry JWT keypair when edges need it, and the
// internal PKI bootstrap material when internal gRPC TLS is in use.
func provisionRuntimeData(manifest *inventory.Manifest, manifestDir string, sharedEnv map[string]string) (map[string]any, error) {
	runtimeData := make(map[string]any)
	// Bootstrap auth, service env builders, and the Quartermaster self-seed
	// all read service_token.
	if token := strings.TrimSpace(sharedEnv["SERVICE_TOKEN"]); token != "" {
		runtimeData["service_token"] = token
	}
	if edgeTelemetryJWTRequired(manifest) {
		if err := ensureEdgeTelemetryJWTKeypair(runtimeData, sharedEnv); err != nil {
			return nil, fmt.Errorf("load edge telemetry jwt keypair: %w", err)
		}
	}
	if internalPKIBootstrapRequired(manifest) {
		pki, err := loadInternalPKIBootstrap(sharedEnv, manifestDir)
		if err != nil {
			return nil, fmt.Errorf("load internal PKI bootstrap material: %w", err)
		}
		runtimeData["internal_pki_bootstrap"] = pki
	}
	return runtimeData, nil
}

// postProvisionFinalize handles Purser pricing bootstrap, optional admin user creation,
// and control-plane validation after all service batches are complete.
func postProvisionFinalize(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, runtimeData map[string]any, sess *remoteaccess.Session) error {
	systemTenantID, ok := runtimeData["system_tenant_id"].(string)
	serviceToken, stOK := runtimeData["service_token"].(string)

	if !ok || !stOK || systemTenantID == "" || serviceToken == "" {
		// Bootstrap didn't run (e.g. --only=interfaces), skip finalization
		return nil
	}

	rememberSystemTenantID(cmd, systemTenantID)

	bootstrapYAML, ok := runtimeData["bootstrap_desired_state"].([]byte)
	if !ok || len(bootstrapYAML) == 0 {
		// Should not happen — QM bootstrap stashes it. Defensive guard.
		return validateControlPlane(ctx, cmd, manifest, runtimeData, sess)
	}

	fmt.Fprintln(cmd.OutOrStdout(), "  Control-plane finalization...")

	sshKey := stringFlag(cmd, "ssh-key").Value
	sshPool := ssh.NewPool(30*time.Second, sshKey)
	defer sshPool.Close()

	// Quartermaster owns the catalog layer used by service-cluster assignment
	// reconciliation. Re-run it here so finalization can apply any catalog
	// rows added by the current CLI release before assigning services.
	if err := runServiceBootstrap(ctx, cmd, manifest, sshPool, "quartermaster", bootstrapYAML, nil); err != nil {
		return fmt.Errorf("quartermaster bootstrap: %w", err)
	}

	// Purser bootstrap reconciles the embedded tier catalog, cluster pricing,
	// and customer billing. Idempotent — always safe to run; the no-pricing
	// case is just an empty cluster_pricing reconcile. Failure is fatal: a
	// successful provision must include a complete billing/entitlement state.
	if err := runServiceBootstrap(ctx, cmd, manifest, sshPool, "purser", bootstrapYAML, nil); err != nil {
		return fmt.Errorf("purser bootstrap: %w", err)
	}

	// Purser cross-service invariant check: every QM platform-official cluster
	// has a matching purser.cluster_pricing row. Skipped clusters here mean the
	// deposit monitor / tenant entitlement code goes blind, so this also fails
	// the provision rather than warns.
	if err := runServiceBootstrapValidate(ctx, cmd, manifest, sshPool, "purser"); err != nil {
		return fmt.Errorf("purser bootstrap validate: %w", err)
	}

	// Commodore bootstrap creates user(s) under tenants in the rendered
	// accounts: section. With no --bootstrap-admin-email the section is
	// empty and the subcommand is a parse-and-exit no-op. Failure is fatal.
	if err := runServiceBootstrap(ctx, cmd, manifest, sshPool, "commodore", bootstrapYAML, commodoreBootstrapExtraArgs(cmd)); err != nil {
		return fmt.Errorf("commodore bootstrap: %w", err)
	}

	if err := reconcileServiceClusterAssignments(ctx, cmd, manifest, runtimeData, sess); err != nil {
		return fmt.Errorf("service-cluster assignments: %w", err)
	}

	return validateControlPlane(ctx, cmd, manifest, runtimeData, sess)
}

func validateControlPlane(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, runtimeData map[string]any, sess *remoteaccess.Session) error {
	report := buildControlPlaneReport(ctx, manifest, runtimeData, sess)
	runtimeData["control_plane_report"] = report

	if len(report.Warnings) == 0 {
		ux.Success(cmd.OutOrStdout(), "Control-plane validation passed")
		return nil
	}

	ux.Subheading(cmd.OutOrStdout(), "Control-plane validation warnings:")
	for _, w := range report.Warnings {
		ux.Warn(cmd.OutOrStdout(), w.Detail)
	}
	ignore, _ := cmd.Flags().GetBool("ignore-validation")    //nolint:errcheck // absent flags default to false
	strict, _ := cmd.Flags().GetBool("strict-control-plane") //nolint:errcheck // flag always exists
	switch {
	case ignore:
		ux.Warn(cmd.OutOrStdout(), "Continuing despite control-plane validation warnings (--ignore-validation)")
		return nil
	case strict:
		return fmt.Errorf("control-plane validation failed with %d warning(s) (--strict-control-plane is set)", len(report.Warnings))
	case !isDevProfile(manifest):
		return fmt.Errorf("control-plane validation failed with %d warning(s); non-dev profiles fail on warnings by default — pass --ignore-validation to override if you know what you're doing", len(report.Warnings))
	}
	return nil
}

// buildControlPlaneReport assembles the ControlPlaneInputs from manifest +
// runtime data and delegates to readiness.ControlPlaneReadiness. Callers
// that only need the report (without printing / policy) can use this
// directly — cluster doctor and status do.
func buildControlPlaneReport(ctx context.Context, manifest *inventory.Manifest, runtimeData map[string]any, sess *remoteaccess.Session) readiness.Report {
	systemTenantID, _ := runtimeData["system_tenant_id"].(string) //nolint:errcheck // zero value on missing key is the intent
	serviceToken, _ := runtimeData["service_token"].(string)      //nolint:errcheck // zero value on missing key is the intent

	var pricings []readiness.ClusterPricing
	for clusterID, cc := range manifest.Clusters {
		if cc.Pricing != nil {
			pricings = append(pricings, readiness.ClusterPricing{ClusterID: clusterID})
		}
	}

	caPEM := internalCAFromRuntime(runtimeData)

	// Resolve every endpoint up front so a tunnel/dial-resolution failure
	// surfaces as a warning rather than degrading silently to Checked=false.
	// validateControlPlane treats len(Warnings)==0 as success, so silent
	// resolution failures must not be possible during provisioning.
	qm, qmErr := serviceEndpointFor(ctx, manifest, sess, "quartermaster", defaultGRPCPort("quartermaster"), caPEM)
	commodore, commodoreErr := serviceEndpointFor(ctx, manifest, sess, "commodore", defaultGRPCPort("commodore"), caPEM)
	purser, purserErr := serviceEndpointFor(ctx, manifest, sess, "purser", defaultGRPCPort("purser"), caPEM)

	report := readiness.ControlPlaneReadiness(ctx, readiness.ControlPlaneInputs{
		SystemTenantID:   systemTenantID,
		ServiceToken:     serviceToken,
		Quartermaster:    qm,
		Commodore:        commodore,
		Purser:           purser,
		DeclaredPricings: pricings,
	})

	resolutionWarnings := endpointResolutionWarnings(sess, qmErr, commodoreErr, purserErr)
	if len(resolutionWarnings) > 0 {
		// Endpoint resolution failed but we attempted; surface as warnings
		// and force Checked=true so the policy gate cannot read this as
		// "everything is fine, no warnings".
		report.Warnings = append(resolutionWarnings, report.Warnings...)
		report.Checked = true
	}
	return report
}

// endpointResolutionWarnings turns endpoint resolution errors into readiness
// warnings. When sess is non-nil (provisioning), every error is a warning —
// it almost certainly indicates an SSH tunnel failure or a manifest gap that
// will block real calls. When sess is nil (doctor / status), Quartermaster
// is the only required endpoint; missing Commodore/Purser entries in the
// manifest are normal and silenced.
func endpointResolutionWarnings(sess *remoteaccess.Session, qmErr, commodoreErr, purserErr error) []readiness.Warning {
	var ws []readiness.Warning
	add := func(subject, name string, err error) {
		if err == nil {
			return
		}
		ws = append(ws, readiness.Warning{
			Subject: subject,
			Detail:  fmt.Sprintf("Could not resolve %s endpoint: %v", name, err),
		})
	}
	add("control-plane.quartermaster", "Quartermaster", qmErr)
	if sess != nil {
		add("control-plane.commodore", "Commodore", commodoreErr)
		add("control-plane.purser", "Purser", purserErr)
	}
	return ws
}

// serviceEndpointFor builds a readiness.ServiceEndpoint by routing through
// resolveServiceDial and returns the underlying error so callers can decide
// how to surface it. An empty endpoint accompanies the error so a caller
// that chooses to ignore it (read-only commands skipping optional services)
// gets a value the readiness check treats as "skip".
func serviceEndpointFor(ctx context.Context, manifest *inventory.Manifest, sess *remoteaccess.Session, name string, defaultPort int, caPEM string) (readiness.ServiceEndpoint, error) {
	addr, serverName, insecure, err := resolveServiceDial(ctx, manifest, sess, name, defaultPort)
	if err != nil {
		return readiness.ServiceEndpoint{}, err
	}
	return readiness.ServiceEndpoint{
		GRPCAddr:      addr,
		ServerName:    serverName,
		AllowInsecure: insecure,
		CACertPEM:     caPEM,
	}, nil
}

func provisionWouldChange(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, tags []string) (bool, error) {
	inspection, err := provisionInspectChanges(ctx, prov, host, config, tags)
	return inspection.Changed, err
}

// provisionInspectChanges answers the role check-mode precheck, with the names
// of the tasks that would change when the provisioner can report them. It
// reads the answer from the cluster survey in ctx when that still holds
// (converge_survey.go) and runs the check otherwise.
func provisionInspectChanges(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, tags []string) (provisioner.ChangeInspection, error) {
	if survey := convergeSurveyFrom(ctx); survey != nil {
		if inspection, ok := survey.inspection(ctx, prov, host, config, tags); ok {
			return inspection, nil
		}
	}
	return runProvisionInspectChanges(ctx, prov, host, config, tags)
}

// runProvisionInspectChanges runs the role check-mode precheck.
func runProvisionInspectChanges(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, tags []string) (provisioner.ChangeInspection, error) {
	inspector, canInspect := prov.(provisioner.ChangeInspector)
	planner, canPlan := prov.(provisioner.ChangePlanner)
	if !canInspect && !canPlan {
		return provisioner.ChangeInspection{Changed: true}, fmt.Errorf("%s provisioner does not implement change precheck", prov.GetName())
	}
	var inspection provisioner.ChangeInspection
	if err := runProvisionWatchedPhase(ctx, provisionApplyStallWindow, "provision precheck", func(phaseCtx context.Context) error {
		var err error
		if canInspect {
			inspection, err = inspector.InspectChanges(phaseCtx, host, config, tags)
		} else {
			inspection.Changed, err = planner.WouldChange(phaseCtx, host, config, tags)
		}
		return err
	}); err != nil {
		return provisioner.ChangeInspection{Changed: true}, err
	}
	return inspection, nil
}

// maxReportedChangeTasks bounds the per-host list of changing role tasks.
const maxReportedChangeTasks = 15

// writeProvisionChangeTasks names the role tasks a precheck reported as
// changing, so an operator can see why a host converges instead of being
// skipped as already converged.
func writeProvisionChangeTasks(w io.Writer, indent string, tasks []string) {
	if len(tasks) == 0 {
		return
	}
	seen := map[string]bool{}
	var unique []string
	for _, task := range tasks {
		if task = strings.TrimSpace(task); task != "" && !seen[task] {
			seen[task] = true
			unique = append(unique, task)
		}
	}
	if len(unique) == 0 {
		return
	}
	fmt.Fprintf(w, "%srole check reports changes in:\n", indent)
	for i, task := range unique {
		if i == maxReportedChangeTasks {
			fmt.Fprintf(w, "%s  … and %d more\n", indent, len(unique)-i)
			break
		}
		fmt.Fprintf(w, "%s  - %s\n", indent, task)
	}
}

// provisionTaskPrecheck decides whether an existing, running task must be
// provisioned and, when it must, lists the role tasks that would change.
func provisionTaskPrecheck(ctx context.Context, w io.Writer, prov provisioner.Provisioner, task *orchestrator.Task, host inventory.Host, config provisioner.ServiceConfig) (bool, error) {
	inspection, err := provisionInspectChanges(ctx, prov, host, config, nil)
	if err != nil {
		return true, err
	}
	if !inspection.Changed {
		fmt.Fprintf(w, "  %s on %s already matches desired install/config/service state; skipping provision\n", task.Name, task.Host)
		return false, nil
	}
	fmt.Fprintf(w, "  %s on %s differs from desired state; converging\n", task.Name, task.Host)
	writeProvisionChangeTasks(w, "    ", inspection.Tasks)
	return true, nil
}

// resolveServiceGRPCAddr resolves a service's gRPC address from the manifest.
// Prefer the WireGuard address when present because internal gRPC traffic is
// mesh-scoped during provisioning; fall back to the public address for hosts
// that are not on the mesh.
// It returns the first host's address; resolveServiceGRPCAddrs lists every
// replica for clients that balance across them.
func resolveServiceGRPCAddr(manifest *inventory.Manifest, serviceName string, defaultGRPCPort int) (string, error) {
	addrs, err := serviceGRPCAddrs(manifest, serviceName, defaultGRPCPort)
	if err != nil {
		return "", err
	}
	return addrs[0], nil
}

// resolveServiceGRPCAddrs returns every host's gRPC address for serviceName,
// comma-separated in manifest order, in the form the replica-aware
// control-plane clients dial (grpcutil.ReplicaTarget).
func resolveServiceGRPCAddrs(manifest *inventory.Manifest, serviceName string, defaultGRPCPort int) (string, error) {
	addrs, err := serviceGRPCAddrs(manifest, serviceName, defaultGRPCPort)
	if err != nil {
		return "", err
	}
	return strings.Join(addrs, ","), nil
}

func serviceGRPCAddrs(manifest *inventory.Manifest, serviceName string, defaultGRPCPort int) ([]string, error) {
	svc, ok := manifest.Services[serviceName]
	if !ok {
		return nil, fmt.Errorf("%s service not found in manifest", serviceName)
	}
	hostKeys := orchestrator.ServiceHosts(svc)
	if len(hostKeys) == 0 {
		return nil, fmt.Errorf("%s service has no host in manifest", serviceName)
	}

	grpcPort := defaultGRPCPort
	if svc.GRPCPort != 0 {
		grpcPort = svc.GRPCPort
	}

	addrs := make([]string, 0, len(hostKeys))
	for _, hostKey := range hostKeys {
		host, ok := manifest.GetHost(hostKey)
		if !ok {
			return nil, fmt.Errorf("%s host %q not found in manifest", serviceName, hostKey)
		}
		addr := manifest.MeshAddress(hostKey)
		if addr == "" || addr == hostKey {
			addr = host.ExternalIP
		}
		addrs = append(addrs, fmt.Sprintf("%s:%d", addr, grpcPort))
	}
	return addrs, nil
}

func maybeReconcileBatchServiceClusterAssignments(ctx context.Context, cmd *cobra.Command, batch []*orchestrator.Task, manifest *inventory.Manifest, runtimeData map[string]any, sess *remoteaccess.Session) error {
	// Run after any assignment-backed service has been deployed in this batch so
	// the service_instances rows exist before we wire assignment FKs.
	requiredServiceTypes := []string{}
	for _, name := range clusterAssignedServiceTypes() {
		// vmauth is not a self-registering application service. Its catalog
		// entry is created by Quartermaster bootstrap and finalization performs
		// the assignment pass after that catalog layer is reconciled.
		if name == "vmauth" {
			continue
		}
		if batchContainsService(batch, name) {
			requiredServiceTypes = append(requiredServiceTypes, name)
		}
	}
	if len(requiredServiceTypes) == 0 {
		return nil
	}

	return reconcileServiceClusterAssignments(ctx, cmd, manifest, runtimeData, sess, requiredServiceTypes...)
}

// batchContainsPrivateer returns true if any task in the batch is a Privateer deployment.
func batchContainsPrivateer(batch []*orchestrator.Task) bool {
	return batchContainsService(batch, "privateer")
}

func batchContainsService(batch []*orchestrator.Task, serviceName string) bool {
	for _, task := range batch {
		if task.ServiceID == serviceName || task.Type == serviceName {
			return true
		}
	}
	return false
}

// batchContainsApplicationTask reports whether a batch schedules any FrameWorks application-tier service (as opposed to
// infrastructure/mesh tasks). Used to fire the release-level data-migration gate immediately before the first such batch.
func batchContainsApplicationTask(batch []*orchestrator.Task) bool {
	for _, task := range batch {
		if task.Phase == orchestrator.PhaseApplications {
			return true
		}
	}
	return false
}

// batchesContainDatabaseInfra reports whether any of the given batches schedules a primary-database infrastructure task
// (vanilla Postgres or Yugabyte) — the engines the data-migration gate reads. Used to fail the gate closed when database
// initialization is not guaranteed to have completed before the first application batch.
func batchesContainDatabaseInfra(batches [][]*orchestrator.Task) bool {
	for _, batch := range batches {
		if batchContainsTaskType(batch, "postgres") || batchContainsTaskType(batch, "yugabyte") {
			return true
		}
	}
	return false
}

func remainingBatchesContainService(batches [][]*orchestrator.Task, serviceName string) bool {
	for _, batch := range batches {
		if batchContainsService(batch, serviceName) {
			return true
		}
	}
	return false
}

// batchContainsTaskType matches on task TYPE only. Needed to single out vanilla PostgreSQL ("postgres") from Yugabyte,
// which shares the ServiceID "postgres" but has task Type "yugabyte" — batchContainsService(…, "postgres") would match
// both.
func batchContainsTaskType(batch []*orchestrator.Task, taskType string) bool {
	for _, task := range batch {
		if task.Type == taskType {
			return true
		}
	}
	return false
}

func remainingBatchesContainTaskType(batches [][]*orchestrator.Task, taskType string) bool {
	for _, batch := range batches {
		if batchContainsTaskType(batch, taskType) {
			return true
		}
	}
	return false
}

func shouldInitializePrimaryPostgresAfterBatch(manifest *inventory.Manifest, batch []*orchestrator.Task, remaining [][]*orchestrator.Task) bool {
	if hasUnscopedDatabaseDeployments(manifest) {
		for _, deployment := range manifest.SQLDeployments() {
			if !deployment.Config.IsYugabyte() && batchContainsTaskType(batch, "postgres") && !remainingBatchesContainTaskType(remaining, "postgres") {
				return true
			}
		}
		return false
	}

	if manifest == nil || manifest.Infrastructure.Postgres == nil || manifest.Infrastructure.Postgres.IsYugabyte() {
		return false
	}
	return batchContainsTaskType(batch, "postgres") && !remainingBatchesContainTaskType(remaining, "postgres")
}

func verifyYugabyteCluster(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, pool *ssh.Pool) error {
	if hasUnscopedDatabaseDeployments(manifest) {
		return forEachDatabaseDeployment(manifest, func(view *inventory.Manifest) error { return verifyYugabyteCluster(ctx, cmd, view, pool) })
	}
	pg := manifest.Infrastructure.Postgres
	if pg == nil || !pg.Enabled || !pg.IsYugabyte() || len(pg.Nodes) == 0 {
		return nil
	}

	fmt.Fprintf(cmd.OutOrStdout(), "  Verifying Yugabyte cluster on %d node(s)...\n", len(pg.Nodes))
	base := provisioner.NewBaseProvisioner("yugabyte-verify", pool)
	var failures []string

	for _, node := range pg.Nodes {
		hostInfo, ok := manifest.Hosts[node.Host]
		if !ok {
			failures = append(failures, fmt.Sprintf("%s: host not found in manifest", node.Host))
			continue
		}

		fmt.Fprintf(cmd.OutOrStdout(), "    Checking %s (%s)...\n", node.Host, hostInfo.ExternalIP)

		result, err := base.RunCommand(ctx, hostInfo, "systemctl is-active yb-master yb-tserver 2>/dev/null")
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: systemd check failed: %v", node.Host, err))
			continue
		}
		activeLines := strings.Fields(strings.TrimSpace(result.Stdout))
		if len(activeLines) < 2 || activeLines[0] != "active" || activeLines[1] != "active" {
			failures = append(failures, fmt.Sprintf("%s: services not active (output=%q)", node.Host, strings.TrimSpace(result.Stdout)))
			continue
		}

		result, err = base.RunCommand(ctx, hostInfo, fmt.Sprintf(`
for i in $(seq 1 30); do
  if ss -ltn '( sport = :%d )' 2>/dev/null | grep -q LISTEN; then
    echo READY
    exit 0
  fi
  sleep 2
done
echo NOT_READY
exit 0`, servicedefs.YugabyteYSQLPort))
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: YSQL wait failed: %v", node.Host, err))
			continue
		}
		if !strings.Contains(result.Stdout, "READY") {
			statusResult, statusErr := base.RunCommand(ctx, hostInfo, "systemctl status yb-master yb-tserver --no-pager --full 2>/dev/null || true")
			if statusErr != nil {
				statusResult.Stdout = fmt.Sprintf("(status probe failed: %v)", statusErr)
			}
			logResult, logErr := base.RunCommand(ctx, hostInfo, `
set -e
for file in \
  /var/lib/yugabyte/data/yb-data/tserver/logs/yb-tserver.INFO \
  "$(ls -1t /var/lib/yugabyte/data/yb-data/tserver/logs/yb-tserver*.INFO* 2>/dev/null | head -n 1)" \
  "$(ls -1t /var/lib/yugabyte/data/yb-data/tserver/logs/postgresql* 2>/dev/null | head -n 1)"; do
  if [ -n "$file" ] && [ -f "$file" ]; then
    echo "===== $file ====="
    tail -n 80 "$file"
  fi
done
`)
			if logErr != nil {
				logResult.Stdout = fmt.Sprintf("(log probe failed: %v)", logErr)
			}
			failures = append(failures, fmt.Sprintf("%s: YSQL not listening on %d after cluster assembly\nsystemctl:\n%s\nlogs:\n%s", node.Host, servicedefs.YugabyteYSQLPort, strings.TrimSpace(statusResult.Stdout), strings.TrimSpace(logResult.Stdout)))
			continue
		}

		ux.Success(cmd.OutOrStdout(), fmt.Sprintf("%s: yb-master/yb-tserver active, YSQL listening on %d", node.Host, servicedefs.YugabyteYSQLPort))
	}

	if len(failures) > 0 {
		return fmt.Errorf("%d node(s) failed Yugabyte verification:\n  %s", len(failures), strings.Join(failures, "\n  "))
	}

	consensus, err := waitForYugabyteMasterConsensus(ctx, manifest, pool, 60*time.Second, 2*time.Second)
	if err != nil {
		return fmt.Errorf("master consensus verification failed: %w", err)
	}
	ux.Success(cmd.OutOrStdout(), fmt.Sprintf("Yugabyte master consensus verified: %d live voters match term %d, opid %d", len(consensus.Peers), consensus.Term, consensus.OpID))

	ux.Success(cmd.OutOrStdout(), "Yugabyte cluster verified")
	return nil
}

func initializeDeferredYugabyte(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, pool *ssh.Pool, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, targetVersion string) error {
	if hasUnscopedDatabaseDeployments(manifest) {
		return forEachDatabaseDeployment(manifest, func(view *inventory.Manifest) error {
			return initializeDeferredYugabyte(ctx, cmd, view, pool, sharedEnv, clusterEnvs, targetVersion)
		})
	}
	pg := manifest.Infrastructure.Postgres
	if pg == nil || !pg.Enabled || !pg.IsYugabyte() || len(pg.Nodes) == 0 {
		return nil
	}

	host, ok := manifest.GetHost(pg.Nodes[0].Host)
	if !ok {
		return fmt.Errorf("yugabyte node host %s not found", pg.Nodes[0].Host)
	}

	password, err := resolveYugabytePassword(pg, sharedEnv)
	if err != nil {
		return err
	}
	yugabyteDatabases := expandedYugabyteDatabaseConfigs(pg.Databases, manifest)
	databases := yugabyteDatabaseConfigsToMetadata(yugabyteDatabases, manifest, sharedEnv, clusterEnvs, password)
	schemaDatabases := yugabyteSchemaDatabases(pg.Databases, manifest)

	config := provisioner.ServiceConfig{
		Version: pg.Version,
		Port:    pg.EffectivePort(),
		Metadata: map[string]any{
			"platform_channel":          manifest.ResolvedChannel(),
			"databases":                 databases,
			"postgres_password":         password,
			"postgres_runtime_password": strings.TrimSpace(sharedEnv["DATABASE_RUNTIME_PASSWORD"]),
		},
	}
	if validationErr := validateInfrastructureRuntimeRoleConfig("yugabyte", config); validationErr != nil {
		return validationErr
	}

	prov, err := provisioner.GetProvisioner("yugabyte", pool)
	if err != nil {
		return err
	}

	fmt.Fprintln(cmd.OutOrStdout(), "  Initializing YugabyteDB databases...")
	if err := prov.Initialize(ctx, host, config); err != nil {
		return err
	}
	if err := applyPostgresSchemasAndMigrations(ctx, cmd.OutOrStdout(), "yugabyte", host, config, prov, schemaDatabases, targetVersion, targetVersion, pool, pg, password); err != nil {
		return err
	}
	ux.Success(cmd.OutOrStdout(), "YugabyteDB initialized")
	return nil
}

func initializeDeferredKafka(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, pool *ssh.Pool, runtimeData map[string]any, sharedEnv map[string]string, releaseRepos []string) error {
	clusters := allKafkaClusters(manifest)
	if len(clusters) == 0 {
		return nil
	}

	prov, err := provisioner.GetProvisioner("kafka", pool)
	if err != nil {
		return err
	}

	for i := range clusters {
		cluster := clusters[i]
		if len(cluster.Topics) == 0 {
			continue
		}
		if len(cluster.Brokers) == 0 {
			return fmt.Errorf("kafka cluster %s has topics but no brokers", kafkaClusterAlias(manifest, &cluster))
		}

		broker := cluster.Brokers[0]
		host, ok := manifest.GetHost(broker.Host)
		if !ok {
			return fmt.Errorf("kafka broker host %s not found", broker.Host)
		}

		task := &orchestrator.Task{
			Name:       fmt.Sprintf("kafka-topic-init-%s", kafkaClusterAlias(manifest, &cluster)),
			Type:       "kafka",
			ServiceID:  "kafka",
			InstanceID: strconv.Itoa(broker.ID),
			Host:       broker.Host,
			Phase:      orchestrator.PhaseInfrastructure,
			ClusterID:  cluster.RegionID,
		}
		config, err := buildTaskConfig(task, manifest, runtimeData, false, "", sharedEnv, nil, releaseRepos)
		if err != nil {
			return err
		}

		fmt.Fprintf(cmd.OutOrStdout(), "  Initializing Kafka topics for %s on %s...\n", kafkaClusterAlias(manifest, &cluster), broker.Host)
		if err := runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "initialize", func(phaseCtx context.Context) error {
			return initializeKafkaTopicsWithRetry(phaseCtx, cmd, prov, host, config)
		}); err != nil {
			return err
		}
		ux.Success(cmd.OutOrStdout(), fmt.Sprintf("Kafka topics initialized for %s", kafkaClusterAlias(manifest, &cluster)))
	}

	return nil
}

// initializeKafkaTopicsWithRetry retries topic init while the brokers register. Every attempt's role output counts as
// watchdog progress, so the retries are bounded by registration itself: they stop once the registered broker count
// has not grown for provisionInitializeStallWindow.
func initializeKafkaTopicsWithRetry(ctx context.Context, cmd *cobra.Command, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) error {
	var lastErr error
	registered, grewAt := -1, time.Now()
	for attempt := 1; ; attempt++ {
		err := prov.Initialize(ctx, host, config)
		if err == nil {
			return nil
		}
		if !isKafkaBrokerRegistrationLag(err) {
			return err
		}
		lastErr = err
		if n, ok := kafkaRegisteredBrokers(err); ok && n > registered {
			registered, grewAt = n, time.Now()
		}
		if time.Since(grewAt) >= provisionInitializeStallWindow {
			return fmt.Errorf("no further Kafka broker registered for %s: %w", provisionInitializeStallWindow, lastErr)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "    Kafka brokers still registering; retrying topic init (attempt %d)...\n", attempt)

		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("broker registration did not reach topic replication factor before timeout: %w", lastErr)
		case <-timer.C:
		}
	}
}

func isKafkaBrokerRegistrationLag(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "InvalidReplicationFactorException") &&
		strings.Contains(msg, "broker(s) are registered")
}

var kafkaRegisteredBrokersPattern = regexp.MustCompile(`only (\d+) broker\(s\) are registered`)

// kafkaRegisteredBrokers reads the registered broker count from Kafka's InvalidReplicationFactorException message.
func kafkaRegisteredBrokers(err error) (int, bool) {
	match := kafkaRegisteredBrokersPattern.FindStringSubmatch(err.Error())
	if match == nil {
		return 0, false
	}
	n, convErr := strconv.Atoi(match[1])
	return n, convErr == nil
}

func meshHostname(name string) string {
	trimmed := strings.ToLower(strings.TrimSpace(name))
	if trimmed == "" {
		return ""
	}
	return fmt.Sprintf("%s.internal", trimmed)
}

func manifestMeshHostname(manifest *inventory.Manifest, hostName string) string {
	if manifest == nil {
		return ""
	}
	hostName = strings.TrimSpace(hostName)
	if hostName == "" {
		return ""
	}
	if _, ok := manifest.GetHost(hostName); !ok {
		return ""
	}
	return meshHostname(hostName)
}

func usesInternalGRPCLeaf(serviceName string) bool {
	switch serviceName {
	case "commodore", "quartermaster", "purser", "periscope-query", "decklog", "foghorn", "signalman", "deckhand", "skipper", "navigator", "lookout", "bosun":
		return true
	case "network-observer":
		// The leaf serves the observer's internal HTTPS listener to Bridge.
		return true
	default:
		return false
	}
}

func internalGRPCLeafServiceName(task *orchestrator.Task) string {
	if task == nil {
		return ""
	}
	if usesInternalGRPCLeaf(task.Type) {
		return task.Type
	}
	if usesInternalGRPCLeaf(task.ServiceID) {
		return task.ServiceID
	}
	return ""
}

func phaseRequiresGatewayMeshValidation(phase orchestrator.Phase) bool {
	return phase == orchestrator.PhaseApplications || phase == orchestrator.PhaseAll
}

func serviceRunning(state *detect.ServiceState) bool {
	return state != nil && state.Exists && state.Running
}

func serviceExists(state *detect.ServiceState) bool {
	return state != nil && state.Exists
}

// provisionNeededWithoutPrecheck reports whether a service must be
// provisioned regardless of config drift, making the no-op precheck moot:
// an installed-but-not-running service is always provisioned to restore
// service state (the same outcome the precheck's no-change arm reaches),
// and role prechecks may probe live endpoints even under --check, so
// asking first can only fail or be ignored. Relies on the detector
// contract that Exists means "managed artifact installed", never
// "currently active" — a genuinely absent install reports Exists:false
// and takes the first-install path instead.
func provisionNeededWithoutPrecheck(state *detect.ServiceState, deferStart bool) bool {
	return serviceExists(state) && !deferStart && !serviceRunning(state)
}

type serviceClusterAssignmentClient interface {
	AssignServiceToCluster(ctx context.Context, req *quartermasterpb.AssignServiceToClusterRequest) error
	DrainServiceInstance(ctx context.Context, req *quartermasterpb.DrainServiceInstanceRequest) (*quartermasterpb.DrainServiceInstanceResponse, error)
	ListServices(ctx context.Context, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServicesResponse, error)
	ListServiceInstances(ctx context.Context, clusterID, serviceID, nodeID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServiceInstancesResponse, error)
}

func resolveQuartermasterRuntimeData(manifest *inventory.Manifest, runtimeData map[string]any) (string, string, error) {
	var serviceToken string
	if v, ok := runtimeData["service_token"].(string); ok {
		serviceToken = strings.TrimSpace(v)
	}
	if serviceToken == "" {
		return "", "", fmt.Errorf("SERVICE_TOKEN missing from manifest env_files — add it to your gitops secrets")
	}

	var qmHost string
	var qmSvc inventory.ServiceConfig
	for name, svc := range manifest.Services {
		if name != "quartermaster" {
			continue
		}
		qmHost = svc.Host
		qmSvc = svc
		if qmHost == "" && len(svc.Hosts) > 0 {
			qmHost = svc.Hosts[0]
		}
		break
	}
	host, ok := manifest.GetHost(qmHost)
	if !ok {
		return "", "", fmt.Errorf("quartermaster host not found in manifest")
	}

	grpcPort := defaultGRPCPort("quartermaster")
	if qmSvc.GRPCPort != 0 {
		grpcPort = qmSvc.GRPCPort
	}

	return serviceToken, fmt.Sprintf("%s:%d", host.ExternalIP, grpcPort), nil
}

func ensureEdgeTelemetryJWTKeypair(runtimeData map[string]any, env map[string]string) error {
	if runtimeData == nil {
		return fmt.Errorf("runtime data is nil")
	}
	privateB64 := firstNonEmpty(
		runtimeString(runtimeData, "edge_telemetry_jwt_private_key_pem_b64"),
		env["EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64"],
	)
	if privateB64 == "" {
		return fmt.Errorf("EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64 is required in shared env_files when edge telemetry is enabled")
	}
	privateKey, err := parseEdgeTelemetryPrivateKeyB64(privateB64)
	if err != nil {
		return fmt.Errorf("parse EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64: %w", err)
	}
	publicB64 := firstNonEmpty(
		runtimeString(runtimeData, "edge_telemetry_jwt_public_key_pem_b64"),
		env["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"],
		env["VMAUTH_EDGE_JWT_PUBLIC_KEY_PEM_B64"],
	)
	if publicB64 != "" {
		publicKey, parseErr := parseEdgeTelemetryPublicKeyB64(publicB64)
		if parseErr != nil {
			return fmt.Errorf("parse edge telemetry public key: %w", parseErr)
		}
		if !privateKey.PublicKey.Equal(publicKey) {
			return fmt.Errorf("edge telemetry public key does not match EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64")
		}
	} else {
		derivedPublicB64, deriveErr := edgeTelemetryPublicKeyB64(privateKey)
		if deriveErr != nil {
			return deriveErr
		}
		publicB64 = derivedPublicB64
	}
	runtimeData["edge_telemetry_jwt_private_key_pem_b64"] = strings.TrimSpace(privateB64)
	runtimeData["edge_telemetry_jwt_public_key_pem_b64"] = strings.TrimSpace(publicB64)
	return nil
}

func runtimeString(runtimeData map[string]any, key string) string {
	if runtimeData == nil {
		return ""
	}
	value, ok := runtimeData[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func parseEdgeTelemetryPrivateKeyB64(value string) (*ecdsa.PrivateKey, error) {
	keyPEM, err := decodeB64PEM(value, "edge telemetry private key")
	if err != nil {
		return nil, err
	}
	return parseECPrivateKeyPEM(keyPEM)
}

func parseEdgeTelemetryPublicKeyB64(value string) (*ecdsa.PublicKey, error) {
	publicPEM, err := decodeB64PEM(value, "edge telemetry public key")
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode([]byte(publicPEM))
	if block == nil {
		return nil, fmt.Errorf("missing pem block")
	}
	raw, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	publicKey, ok := raw.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("public key is not ECDSA")
	}
	return publicKey, nil
}

func edgeTelemetryPublicKeyB64(privateKey *ecdsa.PrivateKey) (string, error) {
	if privateKey == nil {
		return "", fmt.Errorf("edge telemetry private key is nil")
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		return "", fmt.Errorf("marshal edge telemetry public key: %w", err)
	}
	publicPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})
	return base64.StdEncoding.EncodeToString(publicPEM), nil
}

func edgeTelemetryJWTMaterialPresent(runtimeData map[string]any, env map[string]string) bool {
	return runtimeString(runtimeData, "edge_telemetry_jwt_private_key_pem_b64") != "" ||
		runtimeString(runtimeData, "edge_telemetry_jwt_public_key_pem_b64") != "" ||
		strings.TrimSpace(env["EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64"]) != "" ||
		strings.TrimSpace(env["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"]) != "" ||
		strings.TrimSpace(env["VMAUTH_EDGE_JWT_PUBLIC_KEY_PEM_B64"]) != ""
}

func edgeTelemetryJWTRequired(manifest *inventory.Manifest) bool {
	if manifest == nil {
		return false
	}
	vmauth, ok := manifest.Observability["vmauth"]
	if !ok || !vmauth.Enabled {
		return false
	}
	for _, svc := range servicesByDeploy(manifest, "foghorn") {
		if svc.Enabled {
			return true
		}
	}
	return false
}

func validateEdgeTelemetryTopology(manifest *inventory.Manifest, sharedEnv map[string]string) error {
	if !edgeTelemetryJWTRequired(manifest) {
		return nil
	}
	if strings.TrimSpace(sharedEnv["EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64"]) == "" {
		return fmt.Errorf("edge telemetry requires EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64 in shared env_files so Foghorn and vmauth use the same durable signing key")
	}
	if err := ensureEdgeTelemetryJWTKeypair(map[string]any{}, sharedEnv); err != nil {
		return err
	}
	telemetryClusters := clusterderive.LogicalServiceClusterIDs("vmauth", manifest.Observability["vmauth"], manifest)
	if len(telemetryClusters) == 0 {
		return fmt.Errorf("edge telemetry requires vmauth to target at least one media cluster")
	}
	vmauthHosts := sortedUniqueStrings(serviceHosts(manifest.Observability["vmauth"]))
	proxyHosts := edgeTelemetryReverseProxyHosts(manifest)
	if len(proxyHosts) == 0 {
		return fmt.Errorf("edge telemetry requires caddy or nginx to publish telemetry.<cluster> to vmauth")
	}
	missing := missingHosts(vmauthHosts, proxyHosts)
	if len(vmauthHosts) == 0 || len(missing) > 0 {
		return fmt.Errorf("edge telemetry requires caddy or nginx on every vmauth host; missing=%v proxy=%v vmauth=%v", missing, proxyHosts, vmauthHosts)
	}
	return nil
}

func edgeTelemetryReverseProxyHosts(manifest *inventory.Manifest) []string {
	if manifest == nil {
		return nil
	}
	seen := map[string]struct{}{}
	for _, name := range []string{"caddy", "nginx"} {
		svc, ok := manifest.Interfaces[name]
		if !ok || !svc.Enabled {
			continue
		}
		for _, host := range serviceHosts(svc) {
			if host != "" {
				seen[host] = struct{}{}
			}
		}
	}
	result := make([]string, 0, len(seen))
	for host := range seen {
		result = append(result, host)
	}
	sort.Strings(result)
	return result
}

func missingHosts(required, available []string) []string {
	have := map[string]struct{}{}
	for _, host := range available {
		have[host] = struct{}{}
	}
	var missing []string
	for _, host := range required {
		if _, ok := have[host]; !ok {
			missing = append(missing, host)
		}
	}
	return missing
}

type internalPKIBootstrap struct {
	CABundlePEM      string
	intermediateCert *x509.Certificate
	intermediateKey  *ecdsa.PrivateKey
}

func internalPKIBootstrapRequired(manifest *inventory.Manifest) bool {
	if manifest == nil || isDevProfile(manifest) {
		return false
	}
	if svc, ok := manifest.Services["navigator"]; ok && svc.Enabled {
		return true
	}
	for name, svc := range manifest.Services {
		if svc.Enabled && usesInternalGRPCLeaf(name) {
			return true
		}
	}
	return false
}

func loadInternalPKIBootstrap(sharedEnv map[string]string, manifestDir string) (*internalPKIBootstrap, error) {
	rootPEM, intermediatePEM, intermediateKeyPEM, err := loadInternalCAMaterial(sharedEnv, manifestDir)
	if err != nil {
		return nil, err
	}
	rootCert, err := parseCertificatePEM(rootPEM)
	if err != nil {
		return nil, fmt.Errorf("parse root ca cert: %w", err)
	}
	intermediateCert, err := parseCertificatePEM(intermediatePEM)
	if err != nil {
		return nil, fmt.Errorf("parse intermediate ca cert: %w", err)
	}
	intermediateKey, err := parseECPrivateKeyPEM(intermediateKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse intermediate ca key: %w", err)
	}
	if err := validateInternalCA(rootCert, intermediateCert, intermediateKey); err != nil {
		return nil, err
	}
	return &internalPKIBootstrap{
		CABundlePEM:      strings.TrimSpace(rootPEM) + "\n" + strings.TrimSpace(intermediatePEM) + "\n",
		intermediateCert: intermediateCert,
		intermediateKey:  intermediateKey,
	}, nil
}

func loadInternalCAMaterial(env map[string]string, manifestDir string) (string, string, string, error) {
	material, err := internalpki.LoadMaterial(env, manifestDir)
	if err != nil {
		return "", "", "", err
	}
	return material.RootCertPEM, material.IntermediateCertPEM, material.IntermediateKeyPEM, nil
}

func decodeB64PEM(value, label string) (string, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return "", fmt.Errorf("decode %s base64 env: %w", label, err)
	}
	return string(decoded), nil
}

func resolveEnvFilePath(path, manifestDir string) string {
	if filepath.IsAbs(path) || manifestDir == "" {
		return path
	}
	return filepath.Join(manifestDir, path)
}

func parseCertificatePEM(certPEM string) (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return nil, fmt.Errorf("missing pem block")
	}
	return x509.ParseCertificate(block.Bytes)
}

func parseECPrivateKeyPEM(keyPEM string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(keyPEM))
	if block == nil {
		return nil, fmt.Errorf("missing pem block")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err == nil {
		return key, nil
	}
	raw, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ecKey, ok := raw.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key is not ECDSA")
	}
	return ecKey, nil
}

func validateInternalCA(rootCert, intermediateCert *x509.Certificate, intermediateKey *ecdsa.PrivateKey) error {
	now := time.Now()
	if !rootCert.IsCA {
		return fmt.Errorf("root ca cert must be a CA certificate")
	}
	if !intermediateCert.IsCA {
		return fmt.Errorf("intermediate ca cert must be a CA certificate")
	}
	if now.Before(rootCert.NotBefore) || now.After(rootCert.NotAfter) {
		return fmt.Errorf("root ca cert is not currently valid")
	}
	if now.Before(intermediateCert.NotBefore) || now.After(intermediateCert.NotAfter) {
		return fmt.Errorf("intermediate ca cert is not currently valid")
	}
	if intermediateCert.PublicKeyAlgorithm != x509.ECDSA {
		return fmt.Errorf("intermediate ca cert public key is not ECDSA")
	}
	certPubDER, err := x509.MarshalPKIXPublicKey(intermediateCert.PublicKey)
	if err != nil {
		return fmt.Errorf("marshal intermediate ca cert public key: %w", err)
	}
	keyPubDER, err := x509.MarshalPKIXPublicKey(&intermediateKey.PublicKey)
	if err != nil {
		return fmt.Errorf("marshal intermediate ca key public key: %w", err)
	}
	if !bytes.Equal(certPubDER, keyPubDER) {
		return fmt.Errorf("intermediate ca key does not match intermediate certificate")
	}
	if err := intermediateCert.CheckSignatureFrom(rootCert); err != nil {
		return fmt.Errorf("intermediate ca cert is not signed by root ca cert: %w", err)
	}
	return nil
}

// issueLeaf signs the bootstrap leaf a service runs on until Navigator's cert
// sync replaces it. Like a Navigator-issued leaf it names its node and service
// in the identity URI SAN and may authenticate as a client, so peers that bind
// callers to their identity accept it from first start.
func (p *internalPKIBootstrap) issueLeaf(serviceName, clusterID, nodeID, rootDomain string, host inventory.Host) (string, string, error) {
	identity, err := grpcutil.ServiceIdentityURI(nodeID, serviceName)
	if err != nil {
		return "", "", err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generate key: %w", err)
	}
	serial, err := crand.Int(crand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", fmt.Errorf("generate serial: %w", err)
	}
	dnsNames, ipAddresses := bootstrapInternalCertSANs(serviceName, clusterID, rootDomain, host)
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   serviceName,
			Organization: []string{"FrameWorks Internal"},
		},
		NotBefore:             time.Now().Add(-5 * time.Minute),
		NotAfter:              time.Now().Add(72 * time.Hour),
		DNSNames:              dnsNames,
		IPAddresses:           ipAddresses,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:                  []*url.URL{identity},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(crand.Reader, template, p.intermediateCert, &leafKey.PublicKey, p.intermediateKey)
	if err != nil {
		return "", "", fmt.Errorf("sign certificate: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return "", "", fmt.Errorf("marshal key: %w", err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	return certPEM, keyPEM, nil
}

func bootstrapInternalCertSANs(serviceName, clusterID, rootDomain string, host inventory.Host) ([]string, []net.IP) {
	dnsSeen := map[string]struct{}{}
	var dnsNames []string
	addDNS := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, ok := dnsSeen[value]; ok {
			return
		}
		dnsSeen[value] = struct{}{}
		dnsNames = append(dnsNames, value)
	}
	addDNS(serviceName)
	addDNS(serviceName + ".internal")
	addDNS("localhost")
	if host.Name != "" {
		addDNS(host.Name + ".internal")
	}
	if clusterID != "" && rootDomain != "" {
		addDNS(fmt.Sprintf("%s.%s.%s", serviceName, clusterID, rootDomain))
	}

	ipSeen := map[string]struct{}{}
	var ipAddresses []net.IP
	addIP := func(value string) {
		ip := net.ParseIP(strings.TrimSpace(value))
		if ip == nil {
			return
		}
		key := ip.String()
		if _, ok := ipSeen[key]; ok {
			return
		}
		ipSeen[key] = struct{}{}
		ipAddresses = append(ipAddresses, ip)
	}
	addIP(host.WireguardIP)
	addIP(host.ExternalIP)
	return dnsNames, ipAddresses
}

// Ingress / public-service derivation helpers live in cli/pkg/clusterderive so
// they are shared with the bootstrap-desired-state renderer. Aliases below keep
// existing call sites readable.
var (
	publicServiceRootDomain      = clusterderive.PublicServiceRootDomain
	autoIngressDomains           = clusterderive.AutoIngressDomains
	autoIngressDomainsForService = clusterderive.AutoIngressDomainsForService
)

func reconcileServiceClusterAssignments(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, runtimeData map[string]any, sess *remoteaccess.Session, requiredServiceTypes ...string) error {
	token, ok := runtimeData["service_token"].(string)
	if !ok || token == "" {
		return fmt.Errorf("missing Quartermaster connection info for service-cluster reconciliation: service_token not set")
	}

	client, err := newQuartermasterClient(ctx, manifest, runtimeData, sess)
	if err != nil {
		return fmt.Errorf("connect Quartermaster for service-cluster reconciliation: %w", err)
	}
	defer client.Close()

	var lastErr error
	for attempt := 1; attempt <= 6; attempt++ {
		lastErr = reconcileServiceClusterAssignmentsWithClient(ctx, cmd.OutOrStdout(), manifest, client, requiredServiceTypes...)
		if lastErr == nil {
			return nil
		}
		if attempt == 6 {
			break
		}

		fmt.Fprintf(cmd.OutOrStdout(), "    Retry %d/5 after reconciliation failure: %v\n", attempt, lastErr)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	return lastErr
}

func reconcileServiceClusterAssignmentsWithClient(ctx context.Context, out io.Writer, manifest *inventory.Manifest, client serviceClusterAssignmentClient, requiredServiceTypes ...string) error {
	fmt.Fprintln(out, "  Reconciling service-cluster assignments...")

	serviceIDs, catalogSummary, err := serviceCatalogByType(ctx, client)
	if err != nil {
		return err
	}

	required := map[string]struct{}{}
	for _, serviceType := range requiredServiceTypes {
		required[serviceType] = struct{}{}
	}
	requireAll := len(required) == 0

	clusterAssignedServices := clusterAssignedServiceTypes()
	plans := make([]serviceAssignmentPlan, 0, len(clusterAssignedServices))
	for _, serviceName := range clusterAssignedServices {
		serviceID := serviceIDs[serviceName]
		if serviceID == "" {
			_, serviceRequired := required[serviceName]
			if len(enabledClusterAssignedManifestServices(manifest, serviceName)) > 0 && (requireAll || serviceRequired) {
				return fmt.Errorf("%s service is enabled but missing from Quartermaster service catalog (available: %s)", serviceName, catalogSummary)
			}
			continue
		}

		instances, err := serviceInstancesForService(ctx, client, serviceID)
		if err != nil {
			return fmt.Errorf("list %s instances: %w", serviceName, err)
		}
		instances = serviceInstancesOnManifestHosts(manifest, instances)

		configs := enabledClusterAssignedManifestServices(manifest, serviceName)
		if len(configs) == 0 {
			plans = append(plans, serviceAssignmentPlan{serviceName: serviceName, instances: instances})
			continue
		}
		plan := serviceAssignmentPlan{
			serviceName: serviceName,
			instances:   instances,
		}
		for _, cfg := range configs {
			targets := clusterderive.LogicalServiceClusterIDs(cfg.name, cfg.svc, manifest)
			if len(targets) == 0 {
				return fmt.Errorf("%s has no logical media-cluster assignment", cfg.name)
			}
			targetScoped := shouldScopeServiceAssignmentInstancesByTarget(cfg.name, cfg.svc, manifest, targets)
			for _, target := range targets {
				hosts := serviceHosts(cfg.svc)
				if targetScoped {
					var err error
					hosts, err = serviceHostsForAssignmentTarget(cfg.name, cfg.svc, manifest, target)
					if err != nil {
						return err
					}
				}
				instanceIDs, err := desiredServiceInstanceIDs(cfg.name, hosts, instances)
				if err != nil {
					return err
				}
				plan.assignments = append(plan.assignments, serviceAssignmentTarget{
					clusterID:   target,
					instanceIDs: instanceIDs,
					manifestKey: cfg.name,
				})
			}
		}
		plans = append(plans, plan)
	}

	for _, plan := range plans {
		if len(plan.instances) > 0 {
			if err := drainServiceAssignments(ctx, client, plan.serviceName, plan.instances); err != nil {
				return err
			}
		}
		for _, assignment := range plan.assignments {
			assignCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := client.AssignServiceToCluster(assignCtx, &quartermasterpb.AssignServiceToClusterRequest{
				ClusterId:   assignment.clusterID,
				InstanceIds: assignment.instanceIDs,
				ServiceType: plan.serviceName,
			})
			cancel()
			if err != nil {
				return fmt.Errorf("assign %s to cluster %s: %w", assignment.manifestKey, assignment.clusterID, err)
			}

			ux.Success(out, fmt.Sprintf("%s assigned %d instance(s) to cluster %s", assignment.manifestKey, len(assignment.instanceIDs), assignment.clusterID))
		}
	}

	return nil
}

type serviceAssignmentPlan struct {
	serviceName string
	instances   []*quartermasterpb.ServiceInstance
	assignments []serviceAssignmentTarget
}

type serviceAssignmentTarget struct {
	clusterID   string
	instanceIDs []string
	manifestKey string
}

type namedServiceConfig struct {
	name string
	svc  inventory.ServiceConfig
}

func clusterAssignedServiceTypes() []string {
	return pkgdns.PoolAssignedServiceTypes()
}

func enabledPoolAssignedManifestServices(manifest *inventory.Manifest, serviceType string) []namedServiceConfig {
	return enabledClusterAssignedManifestServices(manifest, serviceType)
}

func enabledClusterAssignedManifestServices(manifest *inventory.Manifest, serviceType string) []namedServiceConfig {
	if manifest == nil {
		return nil
	}
	var configs []namedServiceConfig
	scan := func(services map[string]inventory.ServiceConfig) {
		for name, svc := range services {
			if !svc.Enabled {
				continue
			}
			resolvedType, ok := clusterderive.ManifestServiceType(name, svc)
			if !ok {
				continue
			}
			switch {
			case serviceType == "vmauth":
				if !serviceDeployMatches(name, svc, "vmauth") || resolvedType != "telemetry" {
					continue
				}
			case resolvedType != serviceType || !pkgdns.IsPoolAssignedServiceType(resolvedType):
				continue
			}
			configs = append(configs, namedServiceConfig{name: name, svc: svc})
		}
	}
	scan(manifest.Services)
	scan(manifest.Interfaces)
	scan(manifest.Observability)
	sort.Slice(configs, func(i, j int) bool { return configs[i].name < configs[j].name })
	return configs
}

func serviceIDsByType(ctx context.Context, client serviceClusterAssignmentClient) (map[string]string, error) {
	out, _, err := serviceCatalogByType(ctx, client)
	return out, err
}

func serviceCatalogByType(ctx context.Context, client serviceClusterAssignmentClient) (map[string]string, string, error) {
	resp, err := client.ListServices(ctx, &commonpb.CursorPaginationRequest{First: 1000})
	if err != nil {
		return nil, "", fmt.Errorf("list Quartermaster services: %w", err)
	}
	out := make(map[string]string, len(resp.GetServices()))
	summary := make([]string, 0, len(resp.GetServices()))
	for _, svc := range resp.GetServices() {
		serviceType := strings.TrimSpace(svc.GetType())
		if serviceType == "" {
			serviceType = strings.TrimSpace(svc.GetServiceId())
		}
		serviceID := strings.TrimSpace(svc.GetServiceId())
		if serviceID != "" {
			summaryType := serviceType
			if summaryType == "" {
				summaryType = "unknown"
			}
			summary = append(summary, fmt.Sprintf("%s(type=%s)", serviceID, summaryType))
		}
		if serviceType == "" || serviceID == "" {
			continue
		}
		if _, exists := out[serviceType]; !exists || serviceID == serviceType {
			out[serviceType] = serviceID
		}
	}
	sort.Strings(summary)
	catalogSummary := strings.Join(summary, ", ")
	if catalogSummary == "" {
		catalogSummary = "none"
	}
	return out, catalogSummary, nil
}

func serviceInstancesForService(ctx context.Context, client serviceClusterAssignmentClient, serviceID string) ([]*quartermasterpb.ServiceInstance, error) {
	resp, err := client.ListServiceInstances(ctx, "", serviceID, "", &commonpb.CursorPaginationRequest{First: 1000})
	if err != nil {
		return nil, err
	}
	return resp.GetInstances(), nil
}

func serviceInstancesOnManifestHosts(manifest *inventory.Manifest, instances []*quartermasterpb.ServiceInstance) []*quartermasterpb.ServiceInstance {
	if manifest == nil || len(manifest.Hosts) == 0 || len(instances) == 0 {
		return nil
	}
	filtered := make([]*quartermasterpb.ServiceInstance, 0, len(instances))
	for _, inst := range instances {
		if inst == nil {
			continue
		}
		nodeID := strings.TrimSpace(inst.GetNodeId())
		if nodeID == "" {
			continue
		}
		if _, ok := manifest.GetHost(nodeID); ok {
			filtered = append(filtered, inst)
		}
	}
	return filtered
}

func drainServiceAssignments(ctx context.Context, client serviceClusterAssignmentClient, serviceName string, instances []*quartermasterpb.ServiceInstance) error {
	for _, inst := range instances {
		if inst.GetId() == "" {
			continue
		}
		drainCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := client.DrainServiceInstance(drainCtx, &quartermasterpb.DrainServiceInstanceRequest{
			InstanceId:  inst.GetId(),
			ServiceType: serviceName,
		})
		cancel()
		if err == nil || status.Code(err) == codes.NotFound {
			continue
		}
		return fmt.Errorf("clear existing %s assignments for instance %s: %w", serviceName, inst.GetId(), err)
	}
	return nil
}

func shouldScopeServiceAssignmentInstancesByTarget(serviceName string, svc inventory.ServiceConfig, manifest *inventory.Manifest, targets []string) bool {
	if serviceName != "vmauth" || manifest == nil || len(targets) < 2 {
		return false
	}
	targetRegions := make(map[string]struct{})
	for _, target := range targets {
		if cluster, ok := manifest.Clusters[target]; ok {
			if region := strings.TrimSpace(cluster.Region); region != "" {
				targetRegions[region] = struct{}{}
			}
		}
	}
	if len(targetRegions) == 0 {
		return false
	}
	for _, hostName := range serviceHosts(svc) {
		host, ok := manifest.GetHost(hostName)
		if !ok {
			continue
		}
		if _, regionMatch := targetRegions[strings.TrimSpace(host.Labels["region"])]; regionMatch {
			return true
		}
		hostCluster, ok := manifest.Clusters[host.Cluster]
		if ok {
			if _, ok := targetRegions[strings.TrimSpace(hostCluster.Region)]; ok {
				return true
			}
		}
	}
	return false
}

func serviceHostsForAssignmentTarget(serviceName string, svc inventory.ServiceConfig, manifest *inventory.Manifest, targetClusterID string) ([]string, error) {
	hosts := serviceHosts(svc)
	if serviceName != "vmauth" || manifest == nil {
		return hosts, nil
	}
	targetCluster, ok := manifest.Clusters[targetClusterID]
	if !ok || strings.TrimSpace(targetCluster.Region) == "" {
		return hosts, nil
	}
	targetRegion := strings.TrimSpace(targetCluster.Region)
	filtered := make([]string, 0, len(hosts))
	for _, hostName := range hosts {
		host, ok := manifest.GetHost(hostName)
		if !ok {
			continue
		}
		if strings.TrimSpace(host.Labels["region"]) == targetRegion {
			filtered = append(filtered, hostName)
			continue
		}
		if strings.TrimSpace(host.Cluster) == targetClusterID {
			filtered = append(filtered, hostName)
			continue
		}
		if hostCluster, ok := manifest.Clusters[host.Cluster]; ok && strings.TrimSpace(hostCluster.Region) == targetRegion {
			filtered = append(filtered, hostName)
		}
	}
	if len(filtered) == 0 {
		return nil, fmt.Errorf("%s has no manifest hosts in region %s for cluster %s", serviceName, targetRegion, targetClusterID)
	}
	return filtered, nil
}

func desiredServiceInstanceIDs(serviceName string, hosts []string, instances []*quartermasterpb.ServiceInstance) ([]string, error) {
	if len(hosts) == 0 {
		return nil, fmt.Errorf("%s needs host or hosts before service-cluster assignments can be reconciled", serviceName)
	}

	byHost := make(map[string][]string)
	for _, inst := range instances {
		if inst.GetStatus() != "running" {
			continue
		}
		nodeID := strings.TrimSpace(inst.GetNodeId())
		if nodeID == "" || inst.GetId() == "" {
			continue
		}
		byHost[nodeID] = append(byHost[nodeID], inst.GetId())
	}

	var ids []string
	for _, host := range hosts {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		hostIDs := byHost[host]
		if len(hostIDs) == 0 {
			return nil, fmt.Errorf("%s has no running service instance on manifest host %s", serviceName, host)
		}
		ids = append(ids, hostIDs...)
	}
	sort.Strings(ids)
	return ids, nil
}

type removedServicePlacement struct {
	serviceName  string
	deployName   string
	serviceID    string
	svc          inventory.ServiceConfig
	instance     *quartermasterpb.ServiceInstance
	nodeID       string
	cleanupModes []string
}

type removedPlacementCleanupFunc func(context.Context, removedServicePlacement) error

func reconcileRemovedServicePlacements(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, phase orchestrator.Phase, runtimeData map[string]any, sess *remoteaccess.Session, sshPool *ssh.Pool) error {
	if phase == orchestrator.PhaseInfrastructure {
		return nil
	}

	client, err := newQuartermasterClient(ctx, manifest, runtimeData, sess)
	if err != nil {
		return fmt.Errorf("connect Quartermaster for removed-placement reconciliation: %w", err)
	}
	defer client.Close()

	cleanup := func(cleanupCtx context.Context, placement removedServicePlacement) error {
		return cleanupRemovedServicePlacement(cleanupCtx, manifest, sshPool, placement)
	}

	return reconcileRemovedServicePlacementsWithClient(ctx, cmd.OutOrStdout(), manifest, phase, client, cleanup)
}

func cleanupRemovedServicePlacement(ctx context.Context, manifest *inventory.Manifest, sshPool *ssh.Pool, placement removedServicePlacement) error {
	host, ok := manifest.GetHost(placement.nodeID)
	if !ok {
		return fmt.Errorf("%s stale instance %s is on unknown host %q", placement.serviceName, placement.instance.GetId(), placement.nodeID)
	}
	prov, err := provisioner.GetProvisioner(placement.deployName, sshPool)
	if err != nil {
		return err
	}
	for _, mode := range placement.cleanupModes {
		mode = strings.TrimSpace(mode)
		if mode == "" {
			continue
		}
		config := provisioner.ServiceConfig{
			Mode:       mode,
			DeployName: placement.deployName,
			Port:       placement.svc.Port,
			Metadata:   map[string]any{"_cleanup_only": true},
		}
		if err := prov.Cleanup(ctx, host, config); err != nil {
			return err
		}
	}
	return nil
}

func printDryRunRemovedServicePlacementPlan(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, phase orchestrator.Phase, sharedEnv map[string]string) {
	if phase == orchestrator.PhaseInfrastructure {
		return
	}

	runtimeData := map[string]any{}
	if token := strings.TrimSpace(sharedEnv["SERVICE_TOKEN"]); token != "" {
		runtimeData["service_token"] = token
	}

	sshKey := stringFlag(cmd, "ssh-key").Value
	sess, err := remoteaccess.OpenSession(remoteaccess.Options{
		Manifest:      manifest,
		SSHKeyPath:    sshKey,
		AllowInsecure: isDevProfile(manifest),
	})
	if err != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "Removed service cleanup plan: inconclusive: %v\n\n", err)
		return
	}
	defer sess.Close()

	client, err := newQuartermasterClient(ctx, manifest, runtimeData, sess)
	if err != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "Removed service cleanup plan: inconclusive: %v\n\n", err)
		return
	}
	defer client.Close()

	placements, err := removedServicePlacements(ctx, manifest, phase, client)
	if err != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "Removed service cleanup plan: inconclusive: %v\n\n", err)
		return
	}
	writeRemovedServicePlacementDryRunPlan(cmd.OutOrStdout(), placements)
}

func writeRemovedServicePlacementDryRunPlan(out io.Writer, placements []removedServicePlacement) {
	fmt.Fprintln(out, "Removed service cleanup plan:")
	if len(placements) == 0 {
		fmt.Fprintln(out, "  - no stale managed service placements detected")
		fmt.Fprintln(out)
		return
	}
	for _, placement := range placements {
		action := "cleanup"
		if pkgdns.IsPoolAssignedServiceType(placement.serviceName) {
			action = "drain pool assignment and cleanup"
		}
		fmt.Fprintf(out, "  - %s on %s: would %s (%s)\n", placement.serviceName, placement.nodeID, action, strings.Join(placement.cleanupModes, "+"))
	}
	fmt.Fprintln(out)
}

func reconcileRemovedServicePlacementsWithClient(ctx context.Context, out io.Writer, manifest *inventory.Manifest, phase orchestrator.Phase, client serviceClusterAssignmentClient, cleanup removedPlacementCleanupFunc) error {
	placements, err := removedServicePlacements(ctx, manifest, phase, client)
	if err != nil {
		return err
	}
	if len(placements) == 0 {
		return nil
	}
	if cleanup == nil {
		return fmt.Errorf("removed-placement cleanup function is required")
	}

	fmt.Fprintln(out, "  Reconciling removed service placements...")
	for _, placement := range placements {
		if pkgdns.IsPoolAssignedServiceType(placement.serviceName) {
			drainCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, drainErr := client.DrainServiceInstance(drainCtx, &quartermasterpb.DrainServiceInstanceRequest{
				InstanceId:  placement.instance.GetId(),
				ServiceType: placement.serviceName,
			})
			cancel()
			if drainErr != nil && status.Code(drainErr) != codes.NotFound {
				return fmt.Errorf("drain stale %s instance %s: %w", placement.serviceName, placement.instance.GetId(), drainErr)
			}
		}

		if err := cleanup(ctx, placement); err != nil {
			return fmt.Errorf("cleanup stale %s on %s: %w", placement.serviceName, placement.nodeID, err)
		}
		ux.Success(out, fmt.Sprintf("%s removed from %s", placement.serviceName, placement.nodeID))
	}
	return nil
}

func removedServicePlacements(ctx context.Context, manifest *inventory.Manifest, phase orchestrator.Phase, client serviceClusterAssignmentClient) ([]removedServicePlacement, error) {
	serviceIDs, err := serviceIDsByType(ctx, client)
	if err != nil {
		return nil, err
	}

	configs := serviceConfigsForPlacementPhase(manifest, phase, serviceIDs)
	var placements []removedServicePlacement
	for serviceName, svc := range configs {
		serviceID := serviceIDs[serviceName]
		if serviceID == "" {
			continue
		}
		deployName, ok := servicedefs.DeployName(serviceName, svc.Deploy)
		if !ok {
			continue
		}
		instances, err := serviceInstancesForService(ctx, client, serviceID)
		if err != nil {
			return nil, fmt.Errorf("list %s instances: %w", serviceName, err)
		}
		desired := desiredPlacementHosts(manifest, serviceName, svc)
		for _, inst := range instances {
			if !serviceInstanceShouldBePruned(inst, desired) {
				continue
			}
			nodeID := strings.TrimSpace(inst.GetNodeId())
			if _, ok := manifest.GetHost(nodeID); !ok {
				continue
			}
			cleanupModes := removedPlacementCleanupModes(svc, inst)
			if len(cleanupModes) == 0 {
				continue
			}
			placements = append(placements, removedServicePlacement{
				serviceName:  serviceName,
				deployName:   deployName,
				serviceID:    serviceID,
				svc:          svc,
				instance:     inst,
				nodeID:       nodeID,
				cleanupModes: cleanupModes,
			})
		}
	}

	sort.Slice(placements, func(i, j int) bool {
		if placements[i].serviceName != placements[j].serviceName {
			return placements[i].serviceName < placements[j].serviceName
		}
		return placements[i].nodeID < placements[j].nodeID
	})
	return placements, nil
}

func serviceConfigsForPlacementPhase(manifest *inventory.Manifest, phase orchestrator.Phase, serviceIDs map[string]string) map[string]inventory.ServiceConfig {
	out := map[string]inventory.ServiceConfig{}
	if manifest == nil {
		return out
	}
	if phase == orchestrator.PhaseApplications || phase == orchestrator.PhaseAll {
		for name, svc := range manifest.Services {
			out[name] = svc
		}
		for _, serviceType := range pkgdns.PoolAssignedServiceTypes() {
			configs := enabledPoolAssignedManifestServices(manifest, serviceType)
			if len(configs) == 0 {
				continue
			}
			out[serviceType] = aggregatePlacementServiceConfig(serviceType, configs)
		}
	}
	if phase == orchestrator.PhaseInterfaces || phase == orchestrator.PhaseAll {
		for name, svc := range manifest.Interfaces {
			out[name] = svc
		}
		for name, svc := range manifest.Observability {
			out[name] = svc
		}
	}
	for name := range serviceIDs {
		if _, ok := out[name]; ok || !phaseIncludesDeletedService(phase, name) {
			continue
		}
		out[name] = inventory.ServiceConfig{Enabled: false}
	}
	return out
}

func aggregatePlacementServiceConfig(serviceType string, configs []namedServiceConfig) inventory.ServiceConfig {
	merged := inventory.ServiceConfig{
		Enabled: true,
		Deploy:  serviceType,
	}
	seenHosts := map[string]struct{}{}
	var mode string
	modeSet := false
	for _, cfg := range configs {
		if !cfg.svc.Enabled {
			continue
		}
		for _, host := range serviceHosts(cfg.svc) {
			host = strings.TrimSpace(host)
			if host == "" {
				continue
			}
			if _, ok := seenHosts[host]; ok {
				continue
			}
			seenHosts[host] = struct{}{}
			merged.Hosts = append(merged.Hosts, host)
		}
		if cfg.svc.Port != 0 && merged.Port == 0 {
			merged.Port = cfg.svc.Port
		}
		cfgMode := strings.TrimSpace(cfg.svc.Mode)
		switch {
		case !modeSet:
			mode = cfgMode
			modeSet = true
		case mode != cfgMode:
			mode = ""
		}
	}
	sort.Strings(merged.Hosts)
	merged.Mode = mode
	return merged
}

func phaseIncludesDeletedService(phase orchestrator.Phase, serviceName string) bool {
	if phase == orchestrator.PhaseAll {
		return true
	}
	def, ok := servicedefs.Lookup(serviceName)
	if !ok {
		return false
	}
	switch phase {
	case orchestrator.PhaseApplications:
		return def.Role != "interface" && def.Role != "observability"
	case orchestrator.PhaseInterfaces:
		return def.Role == "interface" || def.Role == "observability"
	default:
		return false
	}
}

func removedPlacementCleanupModes(svc inventory.ServiceConfig, inst *quartermasterpb.ServiceInstance) []string {
	mode := strings.TrimSpace(svc.Mode)
	if mode != "" {
		return []string{mode}
	}
	if strings.TrimSpace(inst.GetContainerId()) != "" {
		return []string{"docker"}
	}
	return []string{"native", "docker"}
}

func desiredPlacementHosts(manifest *inventory.Manifest, serviceName string, svc inventory.ServiceConfig) map[string]struct{} {
	desired := map[string]struct{}{}
	if !svc.Enabled {
		return desired
	}
	hosts := serviceHosts(svc)
	if serviceName == "privateer" {
		hosts = orchestrator.EffectivePrivateerHostsForManifest(svc, manifest)
	}
	if serviceName == "vmagent" {
		hosts = orchestrator.EffectiveVMAgentHosts(svc, manifest)
	}
	for _, host := range hosts {
		host = strings.TrimSpace(host)
		if host != "" {
			desired[host] = struct{}{}
		}
	}
	return desired
}

func serviceInstanceShouldBePruned(inst *quartermasterpb.ServiceInstance, desiredHosts map[string]struct{}) bool {
	if inst == nil || strings.TrimSpace(inst.GetId()) == "" {
		return false
	}
	nodeID := strings.TrimSpace(inst.GetNodeId())
	if nodeID == "" {
		return false
	}
	if _, ok := desiredHosts[nodeID]; ok {
		return false
	}
	switch inst.GetStatus() {
	case "running", "starting", "active", "unknown", "":
		return true
	default:
		return false
	}
}

// buildTaskConfig creates a ServiceConfig for a task.
func buildTaskConfig(task *orchestrator.Task, manifest *inventory.Manifest, runtimeData map[string]any, force bool, manifestDir string, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, releaseRepos []string) (provisioner.ServiceConfig, error) {
	if task.Type == "yugabyte" || task.Type == "postgres" {
		view, err := manifest.SQLDeploymentForHost(task.Host)
		if err != nil {
			return provisioner.ServiceConfig{}, err
		}
		manifest = view
	}
	config := provisioner.ServiceConfig{
		Mode:     "docker",
		Version:  "stable",
		Port:     provisioner.ServicePorts[task.Type],
		Metadata: make(map[string]any),
		Force:    force,
	}

	config.DeployName = task.Type

	// Inject cluster ID and node ID from resolved task
	if task.ClusterID != "" {
		config.Metadata["cluster_id"] = task.ClusterID
	}
	if task.Host != "" {
		config.Metadata["node_id"] = task.Host
	}
	if len(releaseRepos) > 0 {
		repos := make([]string, len(releaseRepos))
		copy(repos, releaseRepos)
		config.Metadata["gitops_repositories"] = repos
	}
	if manifest != nil {
		channel := manifest.ResolvedChannel()
		config.Metadata["platform_channel"] = channel
	}

	// Copy runtime data
	for k, v := range runtimeData {
		config.Metadata[k] = v
	}

	// Use base service name for manifest lookups (handles "bridge@host" → "bridge")
	baseName := task.ServiceID
	config.Metadata["service_name"] = baseName

	if manifest != nil {
		// Service overrides
		if _, svc, ok := serviceConfigForTask(manifest.Services, task); ok {
			if svc.Mode != "" {
				config.Mode = svc.Mode
			}
			if svc.Version != "" {
				config.Version = svc.Version
			}
			if svc.Image != "" {
				config.Image = svc.Image
			}
			if svc.BinaryURL != "" {
				config.BinaryURL = svc.BinaryURL
			}
			if svc.EnvFile != "" {
				config.EnvFile = svc.EnvFile
			}
			for k, v := range svc.Config {
				config.Metadata[k] = v
			}
			if port, err := resolvePort(baseName, svc); err == nil && port != 0 {
				config.Port = port
			}
			applyPlatformReleaseVersionDefault(&config, manifest.ResolvedChannel())
		}
		// Interface overrides
		if _, iface, ok := serviceConfigForTask(manifest.Interfaces, task); ok {
			if iface.Mode != "" {
				config.Mode = iface.Mode
			}
			if iface.Version != "" {
				config.Version = iface.Version
			}
			if iface.Image != "" {
				config.Image = iface.Image
			}
			if iface.BinaryURL != "" {
				config.BinaryURL = iface.BinaryURL
			}
			if iface.EnvFile != "" {
				config.EnvFile = iface.EnvFile
			}
			for k, v := range iface.Config {
				config.Metadata[k] = v
			}
			if port, err := resolvePort(baseName, iface); err == nil && port != 0 {
				config.Port = port
			}
			applyPlatformReleaseVersionDefault(&config, manifest.ResolvedChannel())
		}
		// Observability overrides
		if _, obs, ok := serviceConfigForTask(manifest.Observability, task); ok {
			config.Metadata["component"] = baseName
			if obs.Mode != "" {
				config.Mode = obs.Mode
			}
			if obs.Version != "" {
				config.Version = obs.Version
			}
			if obs.Image != "" {
				config.Image = obs.Image
			}
			if obs.BinaryURL != "" {
				config.BinaryURL = obs.BinaryURL
			}
			if obs.EnvFile != "" {
				config.EnvFile = obs.EnvFile
			}
			for k, v := range obs.Config {
				config.Metadata[k] = v
			}
			if port, err := resolvePort(baseName, obs); err == nil && port != 0 {
				config.Port = port
			}
		}
		// Infrastructure overrides
		switch task.Type {
		case "postgres":
			if manifest.Infrastructure.Postgres != nil {
				if inst := resolvePostgresInstanceByID(task.InstanceID, manifest); inst != nil {
					config.Mode = "native"
					if inst.Mode != "" {
						config.Mode = inst.Mode
					}
					if manifest.Infrastructure.Postgres.Version != "" {
						config.Version = manifest.Infrastructure.Postgres.Version
					}
					if inst.Version != "" {
						config.Version = inst.Version
					}
					config.Port = postgresInstancePort(inst)
					config.Metadata["instance"] = inst.Name
					config.Metadata["instance_name"] = inst.Name
					instancePassword := postgresInstancePassword(inst, sharedEnv)
					if len(inst.Databases) > 0 {
						runtimePrefix := "POSTGRES_" + envNameToken(inst.Name)
						config.Metadata["databases"] = databaseConfigsToMetadataWithRuntimePrefix(inst.Databases, instancePassword, runtimePrefix, sharedEnv)
					}
					if len(inst.Tuning) > 0 {
						config.Metadata["tuning"] = stringMapToAnyMap(inst.Tuning)
					}
					if instancePassword != "" {
						config.Metadata["postgres_password"] = instancePassword
					}
					for k, v := range inst.Config {
						config.Metadata["postgres_"+k] = v
						config.Metadata[k] = v
					}
				} else {
					if manifest.Infrastructure.Postgres.Mode != "" {
						config.Mode = manifest.Infrastructure.Postgres.Mode
					}
					if manifest.Infrastructure.Postgres.Version != "" {
						config.Version = manifest.Infrastructure.Postgres.Version
					}
					if manifest.Infrastructure.Postgres.Port != 0 {
						config.Port = manifest.Infrastructure.Postgres.Port
					}
					if len(manifest.Infrastructure.Postgres.Databases) > 0 {
						config.Metadata["databases"] = yugabyteDatabaseConfigsToMetadata(expandedYugabyteDatabaseConfigs(manifest.Infrastructure.Postgres.Databases, manifest), manifest, sharedEnv, clusterEnvs, "")
					}
				}
			}
		case "clickhouse":
			if manifest.Infrastructure.ClickHouse != nil {
				if manifest.Infrastructure.ClickHouse.Mode != "" {
					config.Mode = manifest.Infrastructure.ClickHouse.Mode
				}
				if manifest.Infrastructure.ClickHouse.Version != "" {
					config.Version = manifest.Infrastructure.ClickHouse.Version
				}
				if manifest.Infrastructure.ClickHouse.Port != 0 {
					config.Port = manifest.Infrastructure.ClickHouse.Port
				}
				if collections := buildAnalyticsNamedCollections(manifest, sharedEnv); len(collections) > 0 {
					config.Metadata["named_collections"] = collections
					// The dedicated frameworks_analytics ClickHouse user
					// (Metabase datasource) only exists when the collections
					// do; its password rides the same shared env.
					if pw := sharedEnv["CLICKHOUSE_ANALYTICS_PASSWORD"]; pw != "" {
						config.Metadata["clickhouse_analytics_password"] = pw
					}
				}
				// Replicated-cluster topology: feed the role enough to render the
				// remote_servers / macros / Keeper config.d drop-ins (clickhouse_role.go
				// cannot infer cluster membership on its own).
				if ch := manifest.Infrastructure.ClickHouse; len(ch.Nodes) > 0 {
					nodeID := 0
					if task.InstanceID != "" {
						if id, err := strconv.Atoi(task.InstanceID); err == nil {
							nodeID = id
						}
					}
					maps.Copy(config.Metadata, clickhouseClusterMetadata(manifest, ch, task.Host, nodeID, sharedEnv))
					if stage, ok := runtimeData[clickhouseAuthStageKey].(string); ok && stage != "" {
						config.Metadata["cluster_auth_stage"] = stage
					}
				}
				if manifest.WireGuard != nil && manifest.WireGuard.Enabled {
					config.Metadata["mesh_cidr"] = strings.TrimSpace(manifest.WireGuard.MeshCIDR)
				}
			}
		case "kafka":
			if manifest.Infrastructure.Kafka != nil {
				cluster := findKafkaClusterView(manifest, task.ClusterID)
				if cluster == nil {
					return config, fmt.Errorf("kafka task %s: no cluster view for region %q", task.Name, task.ClusterID)
				}
				if manifest.Infrastructure.Kafka.Mode != "" {
					config.Mode = manifest.Infrastructure.Kafka.Mode
				}
				if manifest.Infrastructure.Kafka.Version != "" {
					config.Version = manifest.Infrastructure.Kafka.Version
				}
				if task.InstanceID != "" {
					if brokerID, err := strconv.Atoi(task.InstanceID); err == nil {
						config.Metadata["node_id"] = brokerID
					}
				}
				config.Metadata["cluster_id"] = cluster.ClusterID
				if cluster.RegionID != "" {
					config.Metadata["region_id"] = cluster.RegionID
				}

				if len(cluster.Controllers) > 0 {
					// Dedicated mode: broker-only
					config.Metadata["role"] = "broker"
					config.Metadata["controllers"] = kafkaControllersToMetadata(manifest, cluster)
					config.Metadata["controller_quorum_voters"] = buildDedicatedControllerQuorum(manifest, cluster)
					config.Metadata["brokers"] = kafkaBrokersToMetadata(manifest, cluster)
					config.Metadata["bootstrap_servers"] = buildBootstrapServers(manifest, cluster)
				} else {
					// Combined mode
					config.Metadata["controller_quorum_voters"] = buildControllerQuorum(manifest, cluster)
					controllerPort := cluster.ControllerPort
					if controllerPort == 0 {
						controllerPort = servicedefs.KafkaControllerPort
					}
					config.Metadata["controller_port"] = controllerPort
				}

				if topics := append(slices.Clone(cluster.Topics), mirroredTopicDeclarations(manifest, cluster)...); len(topics) > 0 {
					config.Metadata["topics"] = kafkaTopicsToMetadata(topics)
				}
				if brokerCount := len(cluster.Brokers); brokerCount > 0 {
					config.Metadata["broker_count"] = brokerCount
				}
				if cluster.DeleteTopicEnable != nil {
					config.Metadata["delete_topic_enable"] = *cluster.DeleteTopicEnable
				}
				if cluster.MinInSyncReplicas > 0 {
					config.Metadata["min_insync_replicas"] = cluster.MinInSyncReplicas
				}
				if cluster.OffsetsTopicReplicationFactor > 0 {
					config.Metadata["offsets_topic_replication_factor"] = cluster.OffsetsTopicReplicationFactor
				}
				if cluster.TransactionStateLogReplicationFactor > 0 {
					config.Metadata["transaction_state_log_replication_factor"] = cluster.TransactionStateLogReplicationFactor
				}
				if cluster.TransactionStateLogMinISR > 0 {
					config.Metadata["transaction_state_log_min_isr"] = cluster.TransactionStateLogMinISR
				}
				if err := addKafkaAuthMetadata(config.Metadata, manifest, cluster, runtimeData, sharedEnv, true); err != nil {
					return config, fmt.Errorf("kafka task %s: %w", task.Name, err)
				}
			}
		case "kafka-mirrormaker":
			if manifest.Infrastructure.Kafka != nil && manifest.Infrastructure.Kafka.MirrorMaker != nil {
				mm := manifest.Infrastructure.Kafka.MirrorMaker
				if manifest.Infrastructure.Kafka.Version != "" {
					config.Version = manifest.Infrastructure.Kafka.Version
				}
				if mm.HeapOpts != "" {
					config.Metadata["heap_opts"] = mm.HeapOpts
				}
				if mm.Replicas > 0 {
					config.Metadata["replicas"] = mm.Replicas
				}
				if mm.TaskCount > 0 {
					config.Metadata["task_count"] = mm.TaskCount
				}
				if err := addKafkaMirrorMakerLinkMetadata(config.Metadata, manifest, task); err != nil {
					return config, err
				}
				if err := addKafkaMirrorMakerAuth(config.Metadata, runtimeData, sharedEnv); err != nil {
					return config, fmt.Errorf("kafka-mirrormaker task %s: %w", task.Name, err)
				}
			}
		case "kafka-controller":
			if manifest.Infrastructure.Kafka != nil {
				cluster := findKafkaClusterView(manifest, task.ClusterID)
				if cluster == nil {
					return config, fmt.Errorf("kafka-controller task %s: no cluster view for region %q", task.Name, task.ClusterID)
				}
				if manifest.Infrastructure.Kafka.Mode != "" {
					config.Mode = manifest.Infrastructure.Kafka.Mode
				}
				if manifest.Infrastructure.Kafka.Version != "" {
					config.Version = manifest.Infrastructure.Kafka.Version
				}
				config.Metadata["role"] = "controller"
				config.Metadata["cluster_id"] = cluster.ClusterID
				if cluster.RegionID != "" {
					config.Metadata["region_id"] = cluster.RegionID
				}
				config.Metadata["controllers"] = kafkaControllersToMetadata(manifest, cluster)
				config.Metadata["controller_quorum_voters"] = buildDedicatedControllerQuorum(manifest, cluster)
				config.Metadata["brokers"] = kafkaBrokersToMetadata(manifest, cluster)
				config.Metadata["bootstrap_servers"] = buildBootstrapServers(manifest, cluster)
				config.Metadata["initial_controllers"] = buildInitialControllers(manifest, cluster)
				if err := addKafkaAuthMetadata(config.Metadata, manifest, cluster, runtimeData, sharedEnv, false); err != nil {
					return config, fmt.Errorf("kafka-controller task %s: %w", task.Name, err)
				}
				if task.InstanceID != "" {
					if ctrlID, err := strconv.Atoi(task.InstanceID); err == nil {
						config.Metadata["node_id"] = ctrlID
						for _, ctrl := range cluster.Controllers {
							if ctrl.ID == ctrlID {
								config.Metadata["bind_host"] = manifest.MeshAddress(ctrl.Host)
								if ctrl.Port != 0 {
									config.Port = ctrl.Port
								} else {
									config.Port = servicedefs.KafkaControllerPort
								}
								break
							}
						}
					}
				}
			}
		case "redis":
			if manifest.Infrastructure.Redis != nil {
				if manifest.Infrastructure.Redis.Mode != "" {
					config.Mode = manifest.Infrastructure.Redis.Mode
				}
				if manifest.Infrastructure.Redis.Version != "" {
					config.Version = manifest.Infrastructure.Redis.Version
				}
				// Sentinel replica/sentinel tasks carry the canonical
				// instance name in task.Metadata["instance_label"]; primary
				// tasks key off task.InstanceID directly.
				lookupName := task.InstanceID
				if label, ok := task.Metadata["instance_label"].(string); ok && label != "" {
					lookupName = label
				}
				if inst := resolveRedisInstanceForTask(lookupName, task.ClusterID, task.Host, manifest); inst != nil {
					engine := manifest.Infrastructure.Redis.Engine
					if inst.Engine != "" {
						engine = inst.Engine
					}
					if engine != "" {
						config.Metadata["engine"] = engine
					}
					if inst.Port != 0 {
						config.Port = inst.Port
					}
					config.Metadata["instance"] = inst.Name
					config.Metadata["instance_name"] = inst.Name
					if inst.Password != "" {
						password, err := inventory.ResolveSharedEnvPlaceholder(inst.Password, sharedEnv)
						if err != nil {
							return config, fmt.Errorf("redis %s password: %w", inst.Name, err)
						}
						config.Metadata["password"] = password
					} else if password := strings.TrimSpace(sharedEnv["REDIS_"+envNameToken(inst.Name)+"_PASSWORD"]); password != "" {
						config.Metadata["password"] = password
					}
					for k, v := range inst.Config {
						config.Metadata["redis_"+k] = v
						config.Metadata[k] = v
					}
					if _, ok := config.Metadata["bind"]; !ok {
						if host, hostOK := manifest.GetHost(task.Host); hostOK && strings.TrimSpace(host.WireguardIP) != "" {
							config.Metadata["bind"] = fmt.Sprintf("127.0.0.1 %s", strings.TrimSpace(host.WireguardIP))
						}
					}
					// HA role wiring. Default is "primary"; replica/sentinel
					// tasks supply primary_host + (for sentinel) the
					// quorum/master_name needed by the role's templates.
					role := "primary"
					if r, ok := task.Metadata["redis_role"].(string); ok && r != "" {
						role = r
					}
					config.Metadata["redis_role"] = role
					if role != "primary" {
						if h, ok := task.Metadata["primary_host"].(string); ok && h != "" {
							config.Metadata["redis_primary_host"] = manifest.MeshAddress(h)
						}
						port := inst.Port
						if port == 0 {
							port = servicedefs.RedisPort
						}
						config.Metadata["redis_primary_port"] = port
					}
					if role == "sentinel" {
						master := strings.TrimSpace(inst.MasterName)
						if master == "" {
							master = inst.Name
						}
						config.Metadata["redis_master_name"] = master
						if sp, ok := task.Metadata["sentinel_port"].(int); ok && sp > 0 {
							config.Metadata["redis_sentinel_port"] = sp
						}
						// Quorum = floor(N/2) + 1 where N is the number of
						// sentinels declared. Defaults to 2 if absent.
						if n := len(inst.Sentinels); n > 0 {
							config.Metadata["redis_sentinel_quorum"] = (n / 2) + 1
						}
					}
				}
			}
		case "yugabyte":
			if pg := manifest.Infrastructure.Postgres; pg != nil {
				config.Port = pg.EffectivePort()
				if pg.Version != "" {
					config.Version = pg.Version
				}
				config.Metadata["master_addresses"] = pg.MasterAddresses(manifest.MeshAddress)
				config.Metadata["replication_factor"] = pg.EffectiveReplicationFactor()
				if pg.CatalogPreloadAdditionalTables != nil {
					config.Metadata["catalog_preload_additional_tables"] = *pg.CatalogPreloadAdditionalTables
				}
				config.Metadata["placement_cloud"] = pg.PlacementCloud
				config.Metadata["placement_region"] = pg.PlacementRegion
				for _, node := range pg.Nodes {
					if node.Host == task.Host {
						config.Metadata["placement_zone"] = node.PlacementZone
						if node.RpcPort != 0 {
							config.Metadata["master_rpc_port"] = node.RpcPort
						}
					}
				}
				if task.InstanceID != "" {
					if nodeID, err := strconv.Atoi(task.InstanceID); err == nil {
						config.Metadata["node_id"] = nodeID
					}
				}
				if len(pg.Databases) > 0 {
					config.Metadata["databases"] = yugabyteDatabaseConfigsToMetadata(expandedYugabyteDatabaseConfigs(pg.Databases, manifest), manifest, sharedEnv, clusterEnvs, "")
				}
			}
		}
	}

	switch task.Type {
	case "kafka", "kafka-controller", "yugabyte", "clickhouse":
		if task.Host != "" {
			config.Metadata["advertised_host"] = manifest.MeshAddress(task.Host)
		}
	}
	// PostgreSQL and YSQL accept password logins from the mesh, where
	// services on this host and on peers dial <host>.internal.
	if (task.Type == "postgres" || task.Type == "yugabyte") && manifest.WireGuard != nil && manifest.WireGuard.Enabled {
		config.Metadata["mesh_cidr"] = strings.TrimSpace(manifest.WireGuard.MeshCIDR)
	}

	// Override for infrastructure (Redis uses manifest mode, not forced native)
	if task.Phase == orchestrator.PhaseInfrastructure && task.Type != "redis" {
		config.Mode = "native"
	}

	// Native override for Privateer + inject mesh node identity
	if task.Type == "privateer" {
		config.Mode = "native"
		if services := internalGRPCLeafServicesForHost(manifest, task.Host); len(services) > 0 {
			config.Metadata["expected_internal_grpc_services"] = services
		}

		if selfHost, ok := manifest.GetHost(task.Host); ok {
			config.Metadata["static_peers"] = buildPrivateerStaticPeers(manifest, task.Host)
			config.Metadata["static_dns"] = buildPrivateerSeedDNS(manifest, task.Host)
			if selfHost.WireguardIP != "" {
				config.Metadata["wireguard_ip"] = selfHost.WireguardIP
			}
			if selfHost.WireguardPrivateKey != "" {
				config.Metadata["wireguard_private_key"] = selfHost.WireguardPrivateKey
			}
			if selfHost.WireguardPort != 0 {
				config.Metadata["wireguard_port"] = selfHost.WireguardPort
			}
			// Adopted-local hosts opt out of SOPS key rendering so the
			// Ansible role preserves the on-disk private key.
			if selfHost.WireguardPrivateKeyManaged != nil {
				config.Metadata["wireguard_private_key_managed"] = *selfHost.WireguardPrivateKeyManaged
			}
			if selfHost.WireguardPrivateKeyFile != "" {
				config.Metadata["wireguard_private_key_file"] = selfHost.WireguardPrivateKeyFile
			}
		}
	}

	if task.Type == "vmagent" {
		config.Mode = "docker"
		if targets := buildVMAgentScrapeTargets(manifest, task.Host); len(targets) > 0 {
			config.Metadata["scrape_targets"] = targets
		}
		if labels := vmagentExternalLabels(manifest, task.Host); len(labels) > 0 {
			config.Metadata["external_labels"] = labels
		}
	}

	// Reverse proxy metadata: inject root_domain and colocated services
	if task.Type == "caddy" || task.Type == "nginx" {
		if manifest.RootDomain != "" {
			config.Metadata["root_domain"] = manifest.RootDomain
		}
		config.Metadata["node_id"] = task.Host
		clusterID := manifest.HostCluster(task.Host)
		if clusterID == "" {
			clusterID = manifest.ResolveCluster(task.Type)
		}
		localSvcs := make(map[string]any)
		addLocalProxyRoutes(localSvcs, task.Host, manifest.Services, task.Type)
		addLocalProxyRoutes(localSvcs, task.Host, manifest.Interfaces, task.Type)
		addLocalProxyRoutes(localSvcs, task.Host, manifest.Observability, task.Type)
		if len(localSvcs) > 0 {
			config.Metadata["local_services"] = localSvcs
		}
		if routes := buildExtraProxyRoutesForHost(manifest, task.Host, clusterID); len(routes) > 0 {
			config.Metadata["extra_proxy_routes"] = routes
		}
		if sites := buildProxySitesForHost(manifest, task.Host, clusterID, localSvcs, config.Metadata["extra_proxy_routes"]); len(sites) > 0 {
			config.Metadata["proxy_sites"] = sites
		}
		// Tenant-alias playback: when this nginx fronts a local Foghorn, it
		// serves foghorn.<tenant>.cdn.<root> for every alias tenant via one
		// SNI-variable catch-all; Privateer materializes the per-tenant
		// wildcard certs on disk. Edge Caddy gets alias hosts via ConfigSeed
		// instead, so this is nginx-only.
		if task.Type == "nginx" && manifest.RootDomain != "" {
			aliasPlayback, err := localFoghornAliasPlayback(manifest, localSvcs)
			if err != nil {
				return config, err
			}
			if aliasPlayback != nil {
				config.Metadata["tenant_alias_playback"] = aliasPlayback
			}
		}

		hasPKI := manifest.Services["navigator"].Enabled
		if grpcAddr, ok := runtimeData["quartermaster_grpc_addr"].(string); ok && grpcAddr != "" {
			if hasPKI {
				config.Metadata["quartermaster_http_url"] = "https://" + net.JoinHostPort("quartermaster.internal", strconv.Itoa(servicedefs.Services["quartermaster"].DefaultPort))
				config.Metadata["quartermaster_http_ca_file"] = "/etc/frameworks/pki/ca.crt"
			} else {
				config.Metadata["quartermaster_http_url"] = quartermasterHTTPURL(grpcAddr)
			}
		}
		if hasPKI {
			config.Metadata["navigator_http_url"] = fmt.Sprintf("https://navigator.internal:%d", defaultPort("navigator"))
			config.Metadata["navigator_http_ca_file"] = "/etc/frameworks/pki/ca.crt"
		} else {
			config.Metadata["navigator_http_url"] = fmt.Sprintf("http://navigator:%d", defaultPort("navigator"))
		}
		if serviceToken, ok := runtimeData["service_token"].(string); ok && serviceToken != "" {
			config.Metadata["service_token"] = serviceToken
		}
	}

	// Generate merged env vars for application/interface services.
	// Infrastructure services (postgres, kafka, etc.) manage their own config.
	if task.Phase != orchestrator.PhaseInfrastructure && manifest != nil {
		envVars, err := buildServiceEnvVars(task, manifest, runtimeData, config.EnvFile, manifestDir, sharedEnv, clusterEnvs, config.Mode)
		if err != nil {
			return config, fmt.Errorf("service %s: %w", task.Name, err)
		}
		config.EnvVars = envVars
		if missing := missingRequiredGeneratedEnv(manifest, task.Type, config.EnvVars); len(missing) > 0 {
			return config, fmt.Errorf("service %s: missing generated env var(s): %s; check that required dependency services are enabled in the manifest", task.Name, strings.Join(missing, ", "))
		}
	}
	if pki, ok := runtimeData["internal_pki_bootstrap"].(*internalPKIBootstrap); ok && pki != nil {
		config.Metadata["internal_ca_bundle_pem"] = pki.CABundlePEM
		if leafServiceName := internalGRPCLeafServiceName(task); leafServiceName != "" {
			host, _ := manifest.GetHost(task.Host)
			certPEM, keyPEM, certErr := pki.issueLeaf(leafServiceName, task.ClusterID, task.Host, manifest.RootDomain, host)
			if certErr != nil {
				return config, fmt.Errorf("service %s: issue bootstrap internal gRPC certificate: %w", task.Name, certErr)
			}
			config.Metadata["internal_tls_cert_pem"] = certPEM
			config.Metadata["internal_tls_key_pem"] = keyPEM
		}
	}

	// Privateer starts in PhaseMesh before Quartermaster service DNS resolves,
	// so inject QM's gRPC endpoint as a mesh-IP literal. The SyncMesh loop
	// will retry against this endpoint until QM becomes reachable.
	if task.Type == "privateer" {
		if addr := quartermasterMeshGRPCAddr(manifest); addr != "" {
			if config.EnvVars == nil {
				config.EnvVars = map[string]string{}
			}
			config.EnvVars["QUARTERMASTER_GRPC_ADDR"] = addr
		}
	}

	return config, nil
}

func applyPlatformReleaseVersionDefault(config *provisioner.ServiceConfig, platformVersion string) {
	if config == nil {
		return
	}
	switch strings.TrimSpace(config.Version) {
	case "", "stable", "latest", "candidate", "rc":
		if trimmed := strings.TrimSpace(platformVersion); trimmed != "" {
			config.Version = trimmed
		}
	}
}

// ensureNodeHosts converges the node baseline and OS tuning on every planned
// host, a bounded number of hosts at a time, before any service is provisioned.
func ensureNodeHosts(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, plan *orchestrator.ExecutionPlan, pool *ssh.Pool, force bool) error {
	hostNames := plannedProvisionHosts(plan)
	if len(hostNames) == 0 {
		return nil
	}
	out := cmd.OutOrStdout()
	ux.Subheading(out, fmt.Sprintf("Ensuring Node Baseline and Tuning (%d host(s))", len(hostNames)))
	hosts := make([]inventory.Host, 0, len(hostNames))
	for _, hostName := range hostNames {
		host, ok := manifest.GetHost(hostName)
		if !ok {
			return fmt.Errorf("node baseline: host %s not found in manifest", hostName)
		}
		hosts = append(hosts, host)
	}

	shared := &lockedWriter{w: out}
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(nodeBaselineConcurrency)
	for _, host := range hosts {
		g.Go(func() error {
			hostOut := &linePrefixWriter{w: shared, prefix: "  [" + host.Name + "] "}
			defer hostOut.Flush()
			if err := convergeNodeHost(gCtx, hostOut, pool, manifest, host, force, false); err != nil {
				return fmt.Errorf("%s: %w", host.Name, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	ux.Success(out, "Node baseline and tuning ready")
	return nil
}

func nodeTuningProfileForHost(manifest *inventory.Manifest, host inventory.Host) string {
	if manifest != nil && manifest.Type == "edge" {
		return "edge"
	}
	if slices.Contains(host.Roles, "edge") {
		return "edge"
	}
	if manifest != nil && host.Cluster != "" {
		if cluster, ok := manifest.Clusters[host.Cluster]; ok && cluster.Type == "edge" {
			return "edge"
		}
	}
	return "core"
}

func plannedProvisionHosts(plan *orchestrator.ExecutionPlan) []string {
	if plan == nil {
		return nil
	}
	seen := map[string]struct{}{}
	for _, task := range plan.AllTasks {
		if task == nil || task.Host == "" {
			continue
		}
		seen[task.Host] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for hostName := range seen {
		out = append(out, hostName)
	}
	sort.Strings(out)
	return out
}

// quartermasterMeshGRPCAddr returns "<mesh_ip>:<grpc_port>" for every host
// running the `quartermaster` service, comma-separated in manifest order, or ""
// when the service is not defined or no host has a mesh IP. Privateer agents
// SyncMesh against this list and fail over between its entries; mesh IPs avoid
// a DNS dependency at cold boot.
func quartermasterMeshGRPCAddr(manifest *inventory.Manifest) string {
	if manifest == nil {
		return ""
	}
	svc, ok := manifest.Services["quartermaster"]
	if !ok {
		return ""
	}
	port := svc.GRPCPort
	if port == 0 {
		port = defaultGRPCPort("quartermaster")
	}
	var addrs []string
	for _, host := range orchestrator.ServiceHosts(svc) {
		if addr := manifest.MeshAddress(host); addr != "" {
			addrs = append(addrs, fmt.Sprintf("%s:%d", addr, port))
		}
	}
	return strings.Join(addrs, ",")
}

func containsHost(hosts []string, target string) bool {
	for _, h := range hosts {
		if h == target {
			return true
		}
	}
	return false
}

func ensureProvisionGeoIP(ctx context.Context, out io.Writer, manifest *inventory.Manifest, manifestDir string, sharedEnv map[string]string, pool *ssh.Pool) error {
	if manifest == nil || manifest.GeoIP == nil || !manifest.GeoIP.Enabled {
		return nil
	}

	services := effectiveGeoIPServices(manifest, nil)
	if len(services) == 0 {
		return nil
	}

	source := effectiveGeoIPSource(manifest, "")
	filePath := effectiveGeoIPFilePath(manifest, "", manifestDir)
	licenseKey := effectiveGeoIPLicenseKey(sharedEnv, "")
	remotePath := effectiveGeoIPRemotePath(manifest, "")

	mmdbPath, cleanup, err := resolveGeoIPMMDBPath(ctx, source, filePath, licenseKey)
	if err != nil {
		return fmt.Errorf("geoip provisioning failed: %w", err)
	}
	defer cleanup()

	if _, err := uploadGeoIPToHosts(ctx, manifest, pool, mmdbPath, remotePath, services, false, out); err != nil {
		return fmt.Errorf("geoip provisioning failed: %w", err)
	}

	return nil
}

// yugabyteTServerScrapeMetrics is the yb-tserver /prometheus-metrics
// "metrics" filter: the comma-separated metric names the scrape returns.
const yugabyteTServerScrapeMetrics = "is_raft_leader,follower_lag_ms,hybrid_clock_skew"

func buildVMAgentScrapeTargets(manifest *inventory.Manifest, hostName string) []map[string]any {
	if manifest == nil || hostName == "" {
		return nil
	}
	type metricsScrapeSpec struct {
		path        string
		port        int
		bindAddrKey string
		configKey   string
	}
	metricsCapableServices := map[string]metricsScrapeSpec{
		"bridge":             {},
		"chandler":           {},
		"commodore":          {},
		"deckhand":           {},
		"decklog":            {port: servicedefs.DecklogMetricsPort, configKey: "metrics_port"},
		"foghorn":            {},
		"helmsman":           {},
		"livepeer-gateway":   {port: servicedefs.LivepeerGatewayCLIPort, bindAddrKey: "cli_addr"},
		"livepeer-signer":    {},
		"mistserver":         {},
		"lookout":            {},
		"bosun":              {},
		"navigator":          {},
		"network-observer":   {},
		"periscope-ingest":   {},
		"periscope-metering": {},
		"periscope-query":    {},
		"privateer":          {},
		"purser":             {},
		"quartermaster":      {},
		"signalman":          {},
		"skipper":            {},
		"steward":            {},
		"victoriametrics":    {},
		"vmagent":            {},
		"vmauth":             {},
		"vmalert":            {},
		"alertmanager":       {},
	}

	type target struct {
		name          string
		address       string
		path          string
		labels        map[string]string
		params        map[string][]string
		maxScrapeSize int
	}

	var targets []target
	addParamTarget := func(name, address string, port int, path string, labels map[string]string, params map[string][]string, maxScrapeSize int) {
		if port == 0 {
			return
		}
		if address == "" {
			address = "127.0.0.1"
		}
		if path == "" {
			path = "/metrics"
		}
		targets = append(targets, target{
			name:          name,
			address:       fmt.Sprintf("%s:%d", address, port),
			path:          path,
			labels:        labels,
			params:        params,
			maxScrapeSize: maxScrapeSize,
		})
	}
	addTarget := func(name, address string, port int, path string, labels map[string]string) {
		addParamTarget(name, address, port, path, labels, nil, 0)
	}
	addServiceTarget := func(name string, svc inventory.ServiceConfig, source string) {
		if !svc.Enabled {
			return
		}
		serviceID := strings.TrimSpace(svc.Deploy)
		if serviceID == "" {
			serviceID = name
		}
		spec, ok := metricsCapableServices[serviceID]
		if !ok {
			return
		}
		if svc.Host != hostName && !containsHost(svc.Hosts, hostName) {
			return
		}
		port, err := resolvePort(name, svc)
		if err != nil || port == 0 {
			return
		}
		if spec.port != 0 {
			port = spec.port
		}
		if spec.configKey != "" {
			if configuredPort, parseErr := strconv.Atoi(strings.TrimSpace(svc.Config[spec.configKey])); parseErr == nil && configuredPort > 0 {
				port = configuredPort
			}
		}
		if spec.bindAddrKey != "" {
			port = portFromBindAddr(svc.Config[spec.bindAddrKey], spec.port)
		}
		labels := map[string]string{
			"frameworks_service": serviceID,
			"frameworks_source":  source,
			"node_id":            hostName,
		}
		if serviceID != name {
			labels["frameworks_instance"] = name
		}
		address := "127.0.0.1"
		// A signer serves metrics on its http_addr, which binds the host's
		// WireGuard address alone, not loopback.
		if serviceID == "livepeer-signer" {
			if host, _, splitErr := net.SplitHostPort(strings.TrimSpace(svc.Config["http_addr"])); splitErr == nil {
				if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
					address = ip.String()
				}
			}
		}
		addTarget(name, address, port, spec.path, labels)
	}

	for name, svc := range manifest.Services {
		addServiceTarget(name, svc, "services")
	}
	for name, svc := range manifest.Interfaces {
		addServiceTarget(name, svc, "interfaces")
	}
	for name, svc := range manifest.Observability {
		if name == "grafana" {
			continue
		}
		addServiceTarget(name, svc, "observability")
	}

	infraLabels := func(service string) map[string]string {
		return map[string]string{
			"frameworks_service": service,
			"frameworks_source":  "infrastructure",
			"node_id":            hostName,
		}
	}

	// Every vmagent host runs node_exporter (installed with vmagent) and its
	// host crash scan.
	addTarget("node-exporter", "127.0.0.1", provisioner.NodeExporterPort, "/metrics", map[string]string{
		"frameworks_service": "node-exporter",
		"frameworks_source":  "host",
		"node_id":            hostName,
	})

	for _, deployment := range manifest.SQLDeployments() {
		pg := deployment.Config
		if pg.IsYugabyte() {
			for _, node := range pg.Nodes {
				if node.Host != hostName {
					continue
				}
				address := manifestMeshHostname(manifest, hostName)
				if address == "" {
					address = "127.0.0.1"
				}
				masterLabels := infraLabels("yugabyte")
				masterLabels["port"] = "master"
				masterLabels["yb_universe"] = deployment.Name
				addTarget("yugabyte-master", address, servicedefs.YugabyteMasterWebPort, "/prometheus-metrics", masterLabels)
				// The full tserver endpoint carries every per-table series (tens
				// of MB per scrape on a few hundred tables), so the scrape asks
				// for the per-table Raft leadership and follower lag plus clock
				// skew the alert rules read. Leaderless-tablet detection counts
				// the replicas of a table that hear no leader plus the universe's
				// missing tservers against a Raft majority, so every tserver
				// series carries its universe, replication factor and size.
				tserverLabels := infraLabels("yugabyte")
				tserverLabels["port"] = "tserver"
				tserverLabels["yb_universe"] = deployment.Name
				tserverLabels["yb_replication_factor"] = strconv.Itoa(pg.EffectiveReplicationFactor())
				tserverLabels["yb_tservers"] = strconv.Itoa(len(pg.Nodes))
				addParamTarget("yugabyte-tserver", address, servicedefs.YugabyteTServerWebPort, "/prometheus-metrics", tserverLabels, map[string][]string{
					"show_help": {"false"},
					"metrics":   {yugabyteTServerScrapeMetrics},
				}, 0)
			}
		} else if pg.Host == hostName && pg.Mode != "docker" {
			addTarget("postgres-exporter", "127.0.0.1", provisioner.PostgresExporterPort(pg.EffectivePort()), "/metrics", infraLabels("postgres"))
		}
		for _, inst := range pg.Instances {
			if inst.Host != hostName || inst.Mode == "docker" {
				continue
			}
			port := inst.Port
			if port == 0 {
				port = servicedefs.PostgresPort
			}
			labels := infraLabels("postgres")
			labels["frameworks_instance"] = inst.Name
			addTarget("postgres-exporter-"+inst.Name, "127.0.0.1", provisioner.PostgresExporterPort(port), "/metrics", labels)
		}
	}

	if kafka := manifest.Infrastructure.Kafka; kafka != nil && kafka.Enabled {
		addKafka := func(regionID string, brokers []inventory.KafkaBroker, controllers []inventory.KafkaController) {
			for _, broker := range brokers {
				if broker.Host != hostName {
					continue
				}
				labels := infraLabels("kafka")
				labels["kafka_region"] = regionID
				addTarget("kafka-broker", "127.0.0.1", provisioner.KafkaBrokerJMXPort, "/metrics", labels)
			}
			for _, controller := range controllers {
				if controller.Host != hostName {
					continue
				}
				labels := infraLabels("kafka-controller")
				labels["kafka_region"] = regionID
				addTarget("kafka-controller", "127.0.0.1", provisioner.KafkaControllerJMXPort, "/metrics", labels)
			}
		}
		addKafka(kafka.RegionID, kafka.Brokers, kafka.Controllers)
		for _, regional := range kafka.Regional {
			addKafka(regional.RegionID, regional.Brokers, regional.Controllers)
		}
	}

	if redis := manifest.Infrastructure.Redis; redis != nil && redis.Enabled && redis.Mode != "docker" {
		for _, inst := range redis.Instances {
			if inst.Host != hostName && !slices.Contains(inst.ReplicaHosts, hostName) {
				continue
			}
			port := inst.Port
			if port == 0 {
				port = servicedefs.RedisPort
			}
			labels := infraLabels("redis")
			labels["frameworks_instance"] = inst.Name
			if inst.Cluster != "" {
				labels["redis_cluster"] = inst.Cluster
			}
			addTarget("redis-"+inst.Name, "127.0.0.1", provisioner.RedisExporterPort(port), "/metrics", labels)
		}
	}
	if ch := manifest.Infrastructure.ClickHouse; ch != nil && ch.Enabled && ch.HasHost(hostName) {
		addTarget("clickhouse", "127.0.0.1", servicedefs.ClickHousePrometheusPort, "/metrics", map[string]string{
			"frameworks_service": "clickhouse",
			"frameworks_source":  "infrastructure",
			"node_id":            hostName,
		})
	}
	// The MirrorMaker2 JMX exporter binds loopback, so only this host's vmagent
	// can scrape it; region and cluster come from the vmagent external labels.
	if slices.Contains(orchestrator.KafkaMirrorMakerHosts(manifest), hostName) {
		addTarget("kafka-mirrormaker", "127.0.0.1", provisioner.KafkaMirrorMakerJMXPort, "/metrics", map[string]string{
			"frameworks_service": "kafka-mirrormaker",
			"frameworks_source":  "infrastructure",
			"node_id":            hostName,
		})
	}

	if len(targets) == 0 {
		return nil
	}

	sort.Slice(targets, func(i, j int) bool {
		if targets[i].name == targets[j].name {
			return targets[i].address < targets[j].address
		}
		return targets[i].name < targets[j].name
	})

	result := make([]map[string]any, 0, len(targets))
	for _, tgt := range targets {
		item := map[string]any{
			"job_name": tgt.name,
			"targets":  []string{tgt.address},
			"path":     tgt.path,
			"labels":   tgt.labels,
		}
		if tgt.maxScrapeSize > 0 {
			item["max_scrape_size"] = tgt.maxScrapeSize
		}
		if len(tgt.params) > 0 {
			item["params"] = tgt.params
		}
		result = append(result, item)
	}

	return result
}

// vmagentExternalLabels returns the region and cluster a host's vmagent stamps
// on every series it scrapes, so alerts and dashboards can group any metric by
// placement without per-target label wiring.
func vmagentExternalLabels(manifest *inventory.Manifest, hostName string) map[string]string {
	if manifest == nil || hostName == "" {
		return nil
	}
	labels := map[string]string{}
	if region := manifestHostRegion(manifest, hostName); region != "" {
		labels["region"] = region
	}
	if cluster := strings.TrimSpace(manifest.HostCluster(hostName)); cluster != "" {
		labels["cluster"] = cluster
	}
	return labels
}

// defaultObservabilityURL returns http://<service>.internal:<port> for an
// enabled observability service, resolved through its Privateer alias.
func defaultObservabilityURL(manifest *inventory.Manifest, serviceName string) string {
	if manifest == nil {
		return ""
	}
	obs, ok := manifest.Observability[serviceName]
	if !ok || !obs.Enabled {
		return ""
	}
	port, err := resolvePort(serviceName, obs)
	if err != nil || port == 0 {
		port = provisioner.ServicePorts[serviceName]
	}
	if port == 0 {
		return ""
	}
	return fmt.Sprintf("http://%s.internal:%d", serviceName, port)
}

// lookoutAlertmanagerWebhookURL returns Lookout's Alertmanager webhook endpoint
// through the same mesh alias the topology dependency declares, so an
// aggregator-region scope resolves to that region's Lookout replicas.
func lookoutAlertmanagerWebhookURL(manifest *inventory.Manifest, task *orchestrator.Task) string {
	if manifest == nil || task == nil {
		return ""
	}
	_, svc, ok := serviceConfigForDependency(manifest.Services, "lookout", task.ClusterID, task.Host)
	if !ok || !svc.Enabled {
		return ""
	}
	port := svc.Port
	if port == 0 {
		port = defaultPort("lookout")
	}
	alias := "lookout"
	if topology.ServiceDependencyScope(task.Type, "lookout", "ALERTMANAGER_LOOKOUT_URL") == topology.DNSScopeAggregatorRegion {
		if regional := aggregatorRegionAlias(manifest, "lookout"); regional != "" {
			alias = regional
		}
	}
	return fmt.Sprintf("http://%s.internal:%d/v1/alertmanager", alias, port)
}

func defaultVictoriaMetricsWriteURL(manifest *inventory.Manifest) string {
	base := defaultObservabilityURL(manifest, "victoriametrics")
	if base == "" {
		return ""
	}
	return base + "/api/v1/write"
}

func defaultVMAUTHWriteURL(manifest *inventory.Manifest) string {
	if manifest == nil {
		return ""
	}
	obs, ok := manifest.Observability["vmauth"]
	if !ok || !obs.Enabled {
		return ""
	}
	port, err := resolvePort("vmauth", obs)
	if err != nil || port == 0 {
		port = provisioner.ServicePorts["vmauth"]
	}
	if port == 0 {
		return ""
	}
	return fmt.Sprintf("http://vmauth.internal:%d/api/v1/write", port)
}

// buildPrivateerStaticPeers emits the static-peers.json payload for the
// given self host: same-cluster peers plus cross-cluster Privateer seed
// peers needed for service, infrastructure, and federation reachability.
// Hosts missing a mesh IP or public key are skipped — they can't participate
// until the operator reruns `frameworks mesh wg generate`.
func buildPrivateerStaticPeers(manifest *inventory.Manifest, selfHostName string) []map[string]any {
	if manifest == nil || selfHostName == "" {
		return nil
	}
	selfCluster := manifest.HostCluster(selfHostName)
	seedPeerHosts := privateerSeedPeerHosts(manifest, selfHostName)
	var peers []map[string]any
	names := make([]string, 0, len(manifest.Hosts))
	for name := range manifest.Hosts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name == selfHostName {
			continue
		}
		h := manifest.Hosts[name]
		if h.WireguardIP == "" || h.WireguardPublicKey == "" {
			continue
		}
		if selfCluster != "" && manifest.HostCluster(name) != selfCluster {
			if _, ok := seedPeerHosts[name]; !ok {
				continue
			}
		}
		port, _ := manifest.WireguardListenPort(name)
		peer := map[string]any{
			"name":        name,
			"public_key":  h.WireguardPublicKey,
			"allowed_ips": []string{h.WireguardIP + "/32"},
		}
		if h.ExternalIP != "" {
			peer["endpoint"] = fmt.Sprintf("%s:%d", h.ExternalIP, port)
		}
		peers = append(peers, peer)
	}
	return peers
}

func privateerSeedPeerHosts(manifest *inventory.Manifest, selfHostName string) map[string]struct{} {
	hosts := map[string]struct{}{}
	if manifest == nil || selfHostName == "" {
		return hosts
	}
	for hostName := range privateerBootstrapPeerHosts(manifest) {
		hosts[hostName] = struct{}{}
	}
	for hostName := range privateerDependencyPeerHosts(manifest, selfHostName) {
		hosts[hostName] = struct{}{}
	}
	for hostName := range privateerReciprocalPeerHosts(manifest, selfHostName) {
		hosts[hostName] = struct{}{}
	}
	return hosts
}

func privateerBootstrapPeerHosts(manifest *inventory.Manifest) map[string]struct{} {
	hosts := map[string]struct{}{}
	if manifest == nil {
		return hosts
	}
	if svc, ok := manifest.Services["quartermaster"]; ok && svc.Enabled {
		for _, hostName := range serviceHosts(svc) {
			if hostName != "" {
				hosts[hostName] = struct{}{}
			}
		}
	}
	return hosts
}

func privateerDNSAliasesForHost(manifest *inventory.Manifest, selfHostName string) map[string]struct{} {
	aliases := map[string]struct{}{}
	if manifest == nil || selfHostName == "" {
		return aliases
	}
	aliases["quartermaster"] = struct{}{}
	for _, serviceID := range privateerLocalServiceIDs(manifest, selfHostName) {
		for _, dep := range topology.DNSServiceDependencies(serviceID) {
			if manifestServiceEnabledForDeploy(manifest, dep) {
				aliases[dep] = struct{}{}
			}
		}
	}
	return aliases
}

func privateerDependencyPeerHosts(manifest *inventory.Manifest, selfHostName string) map[string]struct{} {
	hosts := map[string]struct{}{}
	if manifest == nil || selfHostName == "" {
		return hosts
	}
	globalAliases := privateerGlobalDNSAliasesForHost(manifest, selfHostName)
	aggregatorRegionAliases := privateerAggregatorRegionDNSAliasesForHost(manifest, selfHostName)
	contextClusters := privateerDNSContextClusters(manifest, selfHostName)
	for alias := range privateerDNSAliasesForHost(manifest, selfHostName) {
		var providerHosts []string
		if _, ok := globalAliases[alias]; ok {
			providerHosts = serviceProviderHostsForAliasGlobal(manifest, alias)
		} else if _, ok := aggregatorRegionAliases[alias]; ok {
			providerHosts = serviceProviderHostsInAggregatorRegion(manifest, alias)
		} else {
			providerHosts = serviceProviderHostsForAlias(manifest, alias, contextClusters)
		}
		for _, hostName := range providerHosts {
			hosts[hostName] = struct{}{}
		}
	}
	for _, providerHosts := range privateerRegionalSignalmanDNSRecords(manifest, selfHostName) {
		for _, hostName := range providerHosts {
			hosts[hostName] = struct{}{}
		}
	}
	for _, hostName := range privateerInfraPeerHostsForHost(manifest, selfHostName) {
		hosts[hostName] = struct{}{}
	}
	for _, hostName := range privateerConcretePeerHostsForHost(manifest, selfHostName) {
		hosts[hostName] = struct{}{}
	}
	return hosts
}

func privateerGlobalDNSAliasesForHost(manifest *inventory.Manifest, selfHostName string) map[string]struct{} {
	aliases := map[string]struct{}{}
	if manifest == nil || selfHostName == "" {
		return aliases
	}
	for _, serviceID := range privateerLocalServiceIDs(manifest, selfHostName) {
		for _, dep := range topology.GlobalDNSServiceDependencies(serviceID) {
			if manifestServiceEnabledForDeploy(manifest, dep) {
				aliases[dep] = struct{}{}
			}
		}
	}
	return aliases
}

func privateerReciprocalPeerHosts(manifest *inventory.Manifest, selfHostName string) map[string]struct{} {
	hosts := map[string]struct{}{}
	if manifest == nil || selfHostName == "" {
		return hosts
	}
	for hostName, host := range manifest.Hosts {
		if hostName == selfHostName || host.WireguardIP == "" || host.WireguardPublicKey == "" {
			continue
		}
		if _, ok := privateerDependencyPeerHosts(manifest, hostName)[selfHostName]; ok {
			hosts[hostName] = struct{}{}
		}
	}
	return hosts
}

func privateerLocalServiceIDs(manifest *inventory.Manifest, selfHostName string) []string {
	seen := map[string]struct{}{}
	addServices := func(services map[string]inventory.ServiceConfig) {
		for name, svc := range services {
			if !svc.Enabled || !slices.Contains(effectiveServiceHostsForPrivateer(manifest, name, svc), selfHostName) {
				continue
			}
			serviceID := name
			if svc.Deploy != "" {
				serviceID = svc.Deploy
			}
			if serviceID != "" {
				seen[serviceID] = struct{}{}
			}
		}
	}
	addServices(manifest.Services)
	addServices(manifest.Interfaces)
	addServices(manifest.Observability)
	return sortedKeys(seen)
}

func serviceProviderHostsForAlias(manifest *inventory.Manifest, alias string, contextClusters map[string]struct{}) []string {
	if manifest == nil || alias == "" {
		return nil
	}
	var services []inventory.ServiceConfig
	collect := func(configs map[string]inventory.ServiceConfig) {
		for name, svc := range configs {
			if serviceDeployMatches(name, svc, alias) && svc.Enabled {
				services = append(services, svc)
			}
		}
	}
	collect(manifest.Services)
	collect(manifest.Interfaces)
	collect(manifest.Observability)
	if len(services) == 0 {
		return nil
	}
	if len(services) == 1 {
		return serviceDNSHostsForContext(manifest, services[0], contextClusters)
	}
	return serviceDNSHostsForGroup(manifest, services, contextClusters)
}

func serviceProviderHostsForAliasGlobal(manifest *inventory.Manifest, alias string) []string {
	if manifest == nil || alias == "" {
		return nil
	}
	var hosts []string
	collect := func(configs map[string]inventory.ServiceConfig) {
		for name, svc := range configs {
			if serviceDeployMatches(name, svc, alias) && svc.Enabled {
				hosts = append(hosts, serviceHosts(svc)...)
			}
		}
	}
	collect(manifest.Services)
	collect(manifest.Interfaces)
	collect(manifest.Observability)
	return sortedUniqueStrings(hosts)
}

func privateerInfraPeerHostsForHost(manifest *inventory.Manifest, selfHostName string) []string {
	if manifest == nil || selfHostName == "" {
		return nil
	}
	hosts := map[string]struct{}{}
	addHost := func(hostName string) {
		if strings.TrimSpace(hostName) != "" {
			hosts[hostName] = struct{}{}
		}
	}
	forEachLocalService(manifest, selfHostName, func(name string, svc inventory.ServiceConfig) {
		serviceID := name
		if svc.Deploy != "" {
			serviceID = svc.Deploy
		}
		for _, dep := range topology.InfraDependencies(serviceID) {
			switch dep.Kind {
			case topology.InfraDatabase:
				if pg := manifest.Infrastructure.Postgres; pg != nil && pg.Enabled {
					switch dep.Provider {
					case topology.InfraProviderPrimary, "":
						if pg.IsYugabyte() && len(pg.Nodes) > 0 {
							for _, node := range pg.Nodes {
								addHost(node.Host)
							}
						} else {
							addHost(pg.Host)
						}
					case topology.InfraProviderNamed:
						for _, inst := range pg.Instances {
							if inst.Name == dep.Name {
								addHost(inst.Host)
							}
						}
					}
				}
			case topology.InfraClickHouse:
				if ch := manifest.Infrastructure.ClickHouse; ch != nil && ch.Enabled {
					for _, host := range ch.AllHosts() {
						addHost(host)
					}
				}
			case topology.InfraKafka:
				if manifest.Infrastructure.Kafka == nil || !manifest.Infrastructure.Kafka.Enabled {
					continue
				}
				var kafkaClusters []*kafkaClusterView
				if dep.Provider == topology.InfraProviderAggregator || isAggregatorPinnedService(serviceID) {
					kafkaClusters = append(kafkaClusters, aggregatorKafkaClusterView(manifest))
				} else {
					clusterIDs := serviceProviderClusterIDs(manifest, svc, selfHostName)
					if len(clusterIDs) == 0 {
						clusterIDs = []string{""}
					}
					for _, clusterID := range clusterIDs {
						kafkaClusters = append(kafkaClusters, serviceKafkaCluster(manifest, clusterID, privateerHostRegion(manifest, selfHostName)))
					}
				}
				for _, kc := range kafkaClusters {
					if kc == nil {
						continue
					}
					for _, broker := range kc.Brokers {
						addHost(broker.Host)
					}
				}
			case topology.InfraRedis:
				if redis := manifest.Infrastructure.Redis; redis != nil && redis.Enabled {
					clusterSet := map[string]struct{}{}
					for _, clusterID := range serviceProviderClusterIDs(manifest, svc, selfHostName) {
						clusterSet[clusterID] = struct{}{}
					}
					for _, inst := range redis.Instances {
						if dep.Provider == topology.InfraProviderNamed && inst.Name != dep.Name {
							continue
						}
						if inst.Cluster != "" {
							if _, ok := clusterSet[inst.Cluster]; !ok {
								continue
							}
						}
						addHost(inst.Host)
						for _, replica := range inst.ReplicaHosts {
							addHost(replica)
						}
						for _, sentinel := range inst.Sentinels {
							addHost(sentinel.Host)
						}
					}
				}
			}
		}
	})
	return sortedKeys(hosts)
}

func privateerConcretePeerHostsForHost(manifest *inventory.Manifest, selfHostName string) []string {
	if manifest == nil || selfHostName == "" {
		return nil
	}
	hosts := map[string]struct{}{}
	addServiceHosts := func(svc inventory.ServiceConfig) {
		for _, hostName := range serviceHosts(svc) {
			if hostName != "" {
				hosts[hostName] = struct{}{}
			}
		}
	}
	forEachLocalService(manifest, selfHostName, func(name string, svc inventory.ServiceConfig) {
		serviceID := name
		if svc.Deploy != "" {
			serviceID = svc.Deploy
		}
		switch serviceID {
		case "bridge":
			if signalman, ok := manifest.Services["signalman"]; ok && signalman.Enabled {
				addServiceHosts(signalman)
			}
		case "foghorn":
			for _, clusterID := range serviceProviderClusterIDs(manifest, svc, selfHostName) {
				if chandler, ok := chandlerForCluster(manifest, clusterID); ok {
					addServiceHosts(chandler)
				}
			}
			for _, peer := range servicesByDeploy(manifest, "foghorn") {
				addServiceHosts(peer)
			}
		case "privateer":
			if navigator, ok := manifest.Services["navigator"]; ok && navigator.Enabled {
				addServiceHosts(navigator)
			}
		}
		for _, peerServiceID := range topology.FederationPeerServices(serviceID) {
			for _, peer := range servicesByDeploy(manifest, peerServiceID) {
				addServiceHosts(peer)
			}
		}
	})
	return sortedKeys(hosts)
}

func forEachLocalService(manifest *inventory.Manifest, selfHostName string, fn func(name string, svc inventory.ServiceConfig)) {
	if manifest == nil || selfHostName == "" || fn == nil {
		return
	}
	walk := func(services map[string]inventory.ServiceConfig) {
		for name, svc := range services {
			if svc.Enabled && slices.Contains(effectiveServiceHostsForPrivateer(manifest, name, svc), selfHostName) {
				fn(name, svc)
			}
		}
	}
	walk(manifest.Services)
	walk(manifest.Interfaces)
	walk(manifest.Observability)
}

func effectiveServiceHostsForPrivateer(manifest *inventory.Manifest, serviceName string, svc inventory.ServiceConfig) []string {
	if serviceName == "vmagent" {
		return orchestrator.EffectiveVMAgentHosts(svc, manifest)
	}
	return serviceHosts(svc)
}

func privateerHostRegion(manifest *inventory.Manifest, hostName string) string {
	if manifest == nil || hostName == "" {
		return ""
	}
	host, ok := manifest.Hosts[hostName]
	if !ok {
		return ""
	}
	if region := strings.TrimSpace(host.Labels["region"]); region != "" {
		return region
	}
	if clusterID := strings.TrimSpace(host.Cluster); clusterID != "" {
		if cluster, ok := manifest.Clusters[clusterID]; ok {
			return strings.TrimSpace(cluster.Region)
		}
	}
	return ""
}

func buildPrivateerSeedDNS(manifest *inventory.Manifest, selfHostName string) map[string][]string {
	if manifest == nil || selfHostName == "" {
		return nil
	}
	selfCluster := manifest.HostCluster(selfHostName)
	contextClusters := privateerDNSContextClusters(manifest, selfHostName)
	seedPeerHosts := privateerSeedPeerHosts(manifest, selfHostName)
	dnsAliases := privateerDNSAliasesForHost(manifest, selfHostName)
	globalDNSAliases := privateerGlobalDNSAliasesForHost(manifest, selfHostName)
	dns := map[string][]string{}
	addRecord := func(recordName, hostName string) {
		if recordName == "" || hostName == "" {
			return
		}
		h, ok := manifest.Hosts[hostName]
		if !ok || h.WireguardIP == "" {
			return
		}
		if !slices.Contains(dns[recordName], h.WireguardIP) {
			dns[recordName] = append(dns[recordName], h.WireguardIP)
		}
	}
	hostNames := make([]string, 0, len(manifest.Hosts))
	for name := range manifest.Hosts {
		hostNames = append(hostNames, name)
	}
	sort.Strings(hostNames)
	for _, hostName := range hostNames {
		if selfCluster != "" && manifest.HostCluster(hostName) != selfCluster {
			if _, ok := seedPeerHosts[hostName]; !ok {
				continue
			}
		}
		addRecord(hostName, hostName)
	}
	addServices := func(services map[string]inventory.ServiceConfig) {
		names := make([]string, 0, len(services))
		for name := range services {
			names = append(names, name)
		}
		sort.Strings(names)
		deployGroups := map[string][]inventory.ServiceConfig{}
		for _, name := range names {
			svc := services[name]
			if !svc.Enabled {
				continue
			}
			if svc.Deploy != "" && svc.Deploy != name {
				deployGroups[svc.Deploy] = append(deployGroups[svc.Deploy], svc)
			}
			for _, hostName := range serviceDNSHostsForContext(manifest, svc, contextClusters) {
				addRecord(hostName, hostName)
				if _, ok := dnsAliases[name]; ok {
					addRecord(name, hostName)
				}
			}
		}
		deployNames := make([]string, 0, len(deployGroups))
		for deployName := range deployGroups {
			deployNames = append(deployNames, deployName)
		}
		sort.Strings(deployNames)
		for _, deployName := range deployNames {
			for _, hostName := range serviceDNSHostsForGroup(manifest, deployGroups[deployName], contextClusters) {
				addRecord(hostName, hostName)
				if _, ok := dnsAliases[deployName]; ok {
					addRecord(deployName, hostName)
				}
			}
		}
	}
	addServices(manifest.Services)
	addServices(manifest.Interfaces)
	addServices(manifest.Observability)
	for alias := range privateerAggregatorRegionDNSAliasesForHost(manifest, selfHostName) {
		recordName := aggregatorRegionAlias(manifest, alias)
		if recordName == "" {
			recordName = alias
		}
		// A service still running the previous release dials the plain alias.
		// When no in-context replica already answers it, the plain alias
		// resolves to the same aggregator-region replicas, so seeds converged
		// ahead of the service upgrades never drop a name an old binary uses.
		_, plainAliasResolved := dns[alias]
		for _, hostName := range serviceProviderHostsInAggregatorRegion(manifest, alias) {
			addRecord(hostName, hostName)
			addRecord(recordName, hostName)
			if !plainAliasResolved {
				addRecord(alias, hostName)
			}
		}
	}
	for recordName, hosts := range privateerRegionalSignalmanDNSRecords(manifest, selfHostName) {
		for _, hostName := range hosts {
			addRecord(hostName, hostName)
			addRecord(recordName, hostName)
		}
	}
	for alias := range globalDNSAliases {
		for _, hostName := range serviceProviderHostsForAliasGlobal(manifest, alias) {
			addRecord(hostName, hostName)
			addRecord(alias, hostName)
		}
	}
	for _, ips := range dns {
		sort.Strings(ips)
	}
	return dns
}

func privateerDNSContextClusters(manifest *inventory.Manifest, selfHostName string) map[string]struct{} {
	contexts := map[string]struct{}{}
	if manifest == nil || selfHostName == "" {
		return contexts
	}
	if clusterID := manifest.HostCluster(selfHostName); clusterID != "" {
		contexts[clusterID] = struct{}{}
	}
	addServiceContexts := func(services map[string]inventory.ServiceConfig) {
		for _, svc := range services {
			if !svc.Enabled || !slices.Contains(serviceHosts(svc), selfHostName) {
				continue
			}
			for _, clusterID := range serviceProviderClusterIDs(manifest, svc, selfHostName) {
				contexts[clusterID] = struct{}{}
			}
		}
	}
	addServiceContexts(manifest.Services)
	addServiceContexts(manifest.Interfaces)
	addServiceContexts(manifest.Observability)
	return contexts
}

func serviceDNSHostsForContext(manifest *inventory.Manifest, svc inventory.ServiceConfig, contextClusters map[string]struct{}) []string {
	if manifest == nil {
		return nil
	}
	hosts := serviceHosts(svc)
	if len(hosts) == 0 {
		return nil
	}
	var local []string
	providerClusters := map[string]struct{}{}
	for _, hostName := range hosts {
		clusters := serviceProviderClusterIDs(manifest, svc, hostName)
		for _, clusterID := range clusters {
			providerClusters[clusterID] = struct{}{}
			if _, ok := contextClusters[clusterID]; ok {
				local = append(local, hostName)
				break
			}
		}
	}
	if len(local) > 0 {
		return sortedUniqueStrings(local)
	}
	if len(providerClusters) == 1 {
		return sortedUniqueStrings(hosts)
	}
	return nil
}

func serviceDNSHostsForGroup(manifest *inventory.Manifest, services []inventory.ServiceConfig, contextClusters map[string]struct{}) []string {
	if manifest == nil {
		return nil
	}
	var local, allHosts []string
	providerClusters := map[string]struct{}{}
	for _, svc := range services {
		if !svc.Enabled {
			continue
		}
		for _, hostName := range serviceHosts(svc) {
			allHosts = append(allHosts, hostName)
			clusters := serviceProviderClusterIDs(manifest, svc, hostName)
			for _, clusterID := range clusters {
				providerClusters[clusterID] = struct{}{}
				if _, ok := contextClusters[clusterID]; ok {
					local = append(local, hostName)
					break
				}
			}
		}
	}
	if len(local) > 0 {
		return sortedUniqueStrings(local)
	}
	if len(providerClusters) == 1 {
		return sortedUniqueStrings(allHosts)
	}
	return nil
}

func serviceProviderClusterIDs(manifest *inventory.Manifest, svc inventory.ServiceConfig, hostName string) []string {
	var out []string
	if svc.Cluster != "" {
		out = append(out, svc.Cluster)
	}
	for _, clusterID := range svc.Clusters {
		if clusterID != "" {
			out = append(out, clusterID)
		}
	}
	if len(out) == 0 && manifest != nil && hostName != "" {
		if clusterID := manifest.HostCluster(hostName); clusterID != "" {
			out = append(out, clusterID)
		}
	}
	return sortedUniqueStrings(out)
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func internalGRPCLeafServicesForHost(manifest *inventory.Manifest, hostName string) []string {
	if manifest == nil || hostName == "" {
		return nil
	}

	var services []string
	for serviceName, svc := range manifest.Services {
		if !svc.Enabled || !usesInternalGRPCLeaf(serviceName) {
			continue
		}
		if svc.Host == hostName || containsHost(svc.Hosts, hostName) {
			services = append(services, serviceName)
		}
	}

	sort.Strings(services)
	return services
}

// servicedefsGRPCPort is the registered gRPC port of service id, 0 if it has
// none.
func servicedefsGRPCPort(id string) int {
	port, _ := servicedefs.DefaultGRPCPort(id)
	return port
}

func quartermasterHTTPURL(grpcAddr string) string {
	port := strconv.Itoa(servicedefs.Services["quartermaster"].DefaultPort)
	host, _, err := net.SplitHostPort(grpcAddr)
	if err == nil && host != "" {
		return "http://" + net.JoinHostPort(host, port)
	}
	if idx := strings.LastIndex(grpcAddr, ":"); idx > 0 {
		return "http://" + net.JoinHostPort(grpcAddr[:idx], port)
	}
	return "http://" + net.JoinHostPort("quartermaster", port)
}

var proxyRouteServiceNames = map[string]struct{}{
	"bridge":           {},
	"chandler":         {},
	"chartroom":        {},
	"chatwoot":         {},
	"foghorn":          {},
	"foredeck":         {},
	"grafana":          {},
	"logbook":          {},
	"listmonk":         {},
	"livepeer-gateway": {},
	"metabase":         {},
	"steward":          {},
	"vmauth":           {},
}

// publicSitePathPrefixes limits the public site of a service that serves more
// than its public API. Edges only remote-write to vmauth, which serves its
// flags, profiles, metrics and config reload on the same listener. nil means
// every path.
func publicSitePathPrefixes(serviceType string) []string {
	switch serviceType {
	case "vmauth", "telemetry":
		return []string{"/api/v1/write"}
	default:
		return nil
	}
}

func buildExtraProxyRoutesForHost(manifest *inventory.Manifest, hostName, clusterID string) []map[string]any {
	if manifest == nil || hostName == "" {
		return nil
	}
	vmauth, ok := manifest.Observability["vmauth"]
	if !ok || !vmauth.Enabled {
		return nil
	}
	if vmauth.Host != hostName && !containsHost(vmauth.Hosts, hostName) {
		return nil
	}
	telemetryClusters, ok := clusterderive.HostScopedLogicalServiceClusterIDs("vmauth", vmauth, manifest, hostName)
	if !ok || len(telemetryClusters) == 0 {
		return nil
	}
	sort.Strings(telemetryClusters)
	port, err := resolvePort("vmauth", vmauth)
	if err != nil || port == 0 {
		port = provisioner.ServicePorts["vmauth"]
	}
	routes := make([]map[string]any, 0, len(telemetryClusters))
	for _, telemetryCluster := range telemetryClusters {
		rootDomain := publicServiceRootDomain("telemetry", manifest, telemetryCluster)
		if rootDomain == "" {
			continue
		}
		fqdn, ok := pkgdns.ServiceFQDN("telemetry", rootDomain)
		if !ok || fqdn == "" {
			continue
		}
		// vmauth listens on loopback and the WireGuard address only, so a
		// docker-mode proxy reaches it on the WireGuard address.
		routes = append(routes, map[string]any{
			"name":         "telemetry-" + telemetryCluster,
			"service":      "vmauth",
			"server_names": []string{fqdn},
			"upstream":     fmt.Sprintf("127.0.0.1:%d", port),
			"mesh_only":    true,
		})
	}
	return routes
}

func buildProxySitesForHost(manifest *inventory.Manifest, hostName, clusterID string, localSvcs map[string]any, extraRoutes any) []map[string]any {
	if manifest == nil || hostName == "" || clusterID == "" {
		return nil
	}
	var sites []map[string]any
	seen := map[string]struct{}{}
	appendSite := func(site map[string]any) {
		key := proxySiteDedupeKey(site)
		if key != "" {
			if _, ok := seen[key]; ok {
				return
			}
			seen[key] = struct{}{}
		}
		sites = append(sites, site)
	}
	serviceNames := make([]string, 0, len(localSvcs))
	for name := range localSvcs {
		serviceNames = append(serviceNames, name)
	}
	sort.Strings(serviceNames)
	for _, name := range serviceNames {
		rawPort := localSvcs[name]
		port, ok := rawPort.(int)
		if !ok || port == 0 {
			continue
		}
		svc := proxyServiceConfig(manifest, name)
		profileService := name
		if serviceType, ok := clusterderive.ManifestServiceType(name, svc); ok {
			profileService = serviceType
		}
		backupUpstreams := proxySiteBackupUpstreams(manifest, profileService, svc, hostName, port)
		// A docker-mode proxy cannot reach a service that answers only on
		// loopback and the WireGuard address through the Docker gateway; the
		// role routes these sites to the host's WireGuard address.
		meshOnly := provisioner.LocalUpstreamOnLoopbackAndMesh(profileService, svc.Mode)
		appendLocalSite := func(site map[string]any) {
			if prefixes := publicSitePathPrefixes(profileService); prefixes != nil {
				site["path_prefixes"] = prefixes
			}
			if meshOnly {
				site["mesh_only"] = true
			}
			appendSite(site)
		}
		for _, ingressClusterID := range proxySiteIngressClusterIDs(name, manifest, svc, clusterID) {
			domains, bundleID := autoIngressDomainsForService(name, svc, manifest, ingressClusterID)
			if len(domains) == 0 {
				continue
			}
			site := map[string]any{
				"name":     name,
				"domains":  domains,
				"upstream": fmt.Sprintf("127.0.0.1:%d", port),
				"profile":  proxyRouteProfileForService(profileService),
			}
			if len(backupUpstreams) > 0 {
				site["backup_upstreams"] = backupUpstreams
			}
			if bundleID != "" {
				site["tls_bundle_id"] = bundleID
				applyProxySiteIngressTLSDefaults(site, bundleID)
				applyProxySiteTLSBundleMetadata(site, manifest, bundleID)
			}
			appendLocalSite(site)

			globalDomains, globalBundleID := clusterderive.PlatformGlobalRootIngressDomainsForService(name, svc, manifest, ingressClusterID)
			if len(globalDomains) == 0 || globalBundleID == "" {
				continue
			}
			globalSite := map[string]any{
				"name":     name + "-global-root",
				"domains":  globalDomains,
				"upstream": fmt.Sprintf("127.0.0.1:%d", port),
				"profile":  proxyRouteProfileForService(profileService),
			}
			if len(backupUpstreams) > 0 {
				globalSite["backup_upstreams"] = backupUpstreams
			}
			globalSite["tls_bundle_id"] = globalBundleID
			applyProxySiteIngressTLSDefaults(globalSite, globalBundleID)
			applyProxySiteTLSBundleMetadata(globalSite, manifest, globalBundleID)
			appendLocalSite(globalSite)
		}

		// Physical per-instance endpoint: a separate server block answering
		// <service>.<node>.infra.<root> on the same local upstream as the
		// pooled name, with its own exact-SAN bundle. Mirrors the
		// Quartermaster ingress row derived in bootstrap.render so the gate in
		// Navigator (Kind=="physical") sees a provisioned site here.
		if pkgdns.IsPhysicalEndpointServiceType(profileService) {
			if fqdn, ok := pkgdns.InfraInstanceFQDN(profileService, hostName, manifest.RootDomain); ok {
				bundleID := clusterderive.TLSBundleID("physical", fqdn)
				site := map[string]any{
					"name":          name + "-physical",
					"domains":       []string{fqdn},
					"upstream":      fmt.Sprintf("127.0.0.1:%d", port),
					"profile":       proxyRouteProfileForService(profileService),
					"kind":          "physical",
					"tls_bundle_id": bundleID,
				}
				applyProxySiteIngressTLSDefaults(site, bundleID)
				applyProxySiteTLSBundleMetadata(site, manifest, bundleID)
				appendLocalSite(site)
			}
		}
	}
	for _, route := range proxyRouteSliceFromAny(extraRoutes) {
		domains := stringSliceFromAny(route["server_names"])
		if len(domains) == 0 {
			continue
		}
		upstream, ok := route["upstream"].(string)
		if !ok {
			continue
		}
		if upstream == "" {
			continue
		}
		site := map[string]any{
			"domains":  domains,
			"upstream": upstream,
		}
		if name, ok := route["name"].(string); ok && name != "" {
			site["name"] = name
			site["profile"] = proxyRouteProfileForService(name)
		}
		if meshOnly, ok := route["mesh_only"].(bool); ok && meshOnly {
			site["mesh_only"] = true
		}
		copyProxySiteMetadata(site, stringMapFromAny(route["metadata"]))
		if service, ok := route["service"].(string); ok {
			if prefixes := publicSitePathPrefixes(service); prefixes != nil {
				site["path_prefixes"] = prefixes
			}
		}
		appendSite(site)
	}
	siteIDs := make([]string, 0, len(manifest.IngressSites))
	for siteID := range manifest.IngressSites {
		siteIDs = append(siteIDs, siteID)
	}
	sort.Strings(siteIDs)
	for _, siteID := range siteIDs {
		cfg := manifest.IngressSites[siteID]
		if cfg.Node != hostName {
			continue
		}
		siteClusterID := clusterID
		if cfg.Cluster != "" {
			siteClusterID = cfg.Cluster
		}
		if siteClusterID != clusterID {
			continue
		}
		if len(cfg.Domains) == 0 || cfg.Upstream == "" {
			continue
		}
		site := map[string]any{
			"name":     siteID,
			"domains":  append([]string{}, cfg.Domains...),
			"upstream": cfg.Upstream,
		}
		if cfg.Kind != "" {
			site["kind"] = cfg.Kind
			site["profile"] = proxyRouteProfileForKind(cfg.Kind)
		}
		if cfg.TLSBundleID != "" {
			site["tls_bundle_id"] = cfg.TLSBundleID
			applyProxySiteIngressTLSDefaults(site, cfg.TLSBundleID)
			applyProxySiteTLSBundleMetadata(site, manifest, cfg.TLSBundleID)
		}
		copyProxySiteMetadata(site, cfg.Metadata)
		appendSite(site)
	}
	return sites
}

// proxyFailoverServiceTypes are services whose replicas in a cell answer any
// request interchangeably (no per-node state behind the pooled hostname), so a
// host's ingress may hand requests to a peer replica while its local one is
// down.
var proxyFailoverServiceTypes = map[string]struct{}{
	"bridge": {},
}

// proxySiteBackupUpstreams lists the mesh addresses of the service's other
// replicas in hostName's cell. The ingress serves from the local replica and
// uses these only while it fails to connect. Peers without a mesh address
// are skipped: the ingress must not depend on resolving bare host names.
func proxySiteBackupUpstreams(manifest *inventory.Manifest, serviceType string, svc inventory.ServiceConfig, hostName string, port int) []string {
	if _, ok := proxyFailoverServiceTypes[serviceType]; !ok || manifest == nil || port == 0 {
		return nil
	}
	cell := manifest.HostCluster(hostName)
	if cell == "" {
		return nil
	}
	var backups []string
	for _, peer := range serviceHosts(svc) {
		if peer == hostName || manifest.HostCluster(peer) != cell {
			continue
		}
		host, ok := manifest.GetHost(peer)
		if !ok || strings.TrimSpace(host.WireguardIP) == "" {
			continue
		}
		backups = append(backups, net.JoinHostPort(strings.TrimSpace(host.WireguardIP), strconv.Itoa(port)))
	}
	sort.Strings(backups)
	return backups
}

func proxyServiceConfig(manifest *inventory.Manifest, name string) inventory.ServiceConfig {
	if manifest == nil {
		return inventory.ServiceConfig{}
	}
	if svc, ok := manifest.Services[name]; ok {
		return svc
	}
	if svc, ok := manifest.Interfaces[name]; ok {
		return svc
	}
	if svc, ok := manifest.Observability[name]; ok {
		return svc
	}
	return inventory.ServiceConfig{}
}

func proxySiteIngressClusterIDs(serviceName string, manifest *inventory.Manifest, svc inventory.ServiceConfig, physicalClusterID string) []string {
	if logical := clusterderive.LogicalServiceClusterIDs(serviceName, svc, manifest); len(logical) > 0 {
		return logical
	}
	if physicalClusterID == "" {
		return nil
	}
	return []string{physicalClusterID}
}

func proxySiteDedupeKey(site map[string]any) string {
	domains := stringSliceFromAny(site["domains"])
	if len(domains) == 0 {
		return ""
	}
	domains = append([]string{}, domains...)
	sort.Strings(domains)
	upstream, _ := stringFromAny(site["upstream"])
	paths := stringSliceFromAny(site["path_prefixes"])
	if path, ok := stringFromAny(site["path_prefix"]); ok && path != "" {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return strings.Join(domains, ",") + "|" + strings.TrimSpace(upstream) + "|" + strings.Join(paths, ",")
}

// applyProxySiteIngressTLSDefaults sets the canonical cert paths and
// tls_mode=files on a proxy site keyed by bundle id. For Privateer-managed
// (bundle-id) sites these three keys are NOT overridable from manifest
// metadata — copyProxySiteMetadata enforces that — so nginx and Privateer
// cannot disagree on where a bundle's cert and key live. Manual TLS sites
// (no tls_bundle_id) keep full metadata override.
//
// Bundle ids that fail ingress.IsValidBundleID are not safe to use as path
// components; this helper silently skips them so a poisoned manifest cannot
// drive a path that escapes ingress.TLSRoot. Registration in
// registerIngressDesiredStateWithClient also rejects them up front so they
// never reach Quartermaster.
func applyProxySiteIngressTLSDefaults(site map[string]any, bundleID string) {
	if !ingress.IsValidBundleID(bundleID) {
		return
	}
	if _, ok := site["tls_mode"]; !ok {
		site["tls_mode"] = "files"
	}
	if _, ok := site["tls_cert_path"]; !ok {
		site["tls_cert_path"] = ingress.TLSCertPath(bundleID)
	}
	if _, ok := site["tls_key_path"]; !ok {
		site["tls_key_path"] = ingress.TLSKeyPath(bundleID)
	}
}

func applyProxySiteTLSBundleMetadata(site map[string]any, manifest *inventory.Manifest, bundleID string) {
	if manifest == nil || bundleID == "" {
		return
	}
	bundle, ok := manifest.TLSBundles[bundleID]
	if !ok {
		return
	}
	copyProxySiteMetadata(site, bundle.Metadata)
}

func copyProxySiteMetadata(site map[string]any, metadata map[string]string) {
	if len(metadata) == 0 {
		return
	}
	// When a site is keyed by a Navigator-managed tls_bundle_id, the on-disk
	// paths and tls_mode are canonical (set by applyProxySiteIngressTLSDefaults)
	// and must NOT be overridable from manifest metadata. Privateer always
	// writes to ingress.TLSCertPath(bundleID) / TLSKeyPath(bundleID); letting
	// metadata steer nginx to a different path would silently desync the two
	// — nginx serving placeholders/operator-supplied certs while Privateer
	// rotates real material somewhere else. Operators wanting fully-manual
	// TLS leave tls_bundle_id empty and supply their own paths.
	bundleID, _ := stringFromAny(site["tls_bundle_id"])
	managed := strings.TrimSpace(bundleID) != ""
	overridable := []string{
		"path_prefix",
		"profile",
		"client_max_body_size",
		"client_body_timeout",
		"send_timeout",
		"proxy_connect_timeout",
		"proxy_read_timeout",
		"proxy_send_timeout",
	}
	if !managed {
		overridable = append(overridable, "tls_mode", "tls_cert_path", "tls_key_path")
	}
	for _, key := range overridable {
		if value := strings.TrimSpace(metadata[key]); value != "" {
			site[key] = value
		}
	}
	if raw := strings.TrimSpace(metadata["path_prefixes"]); raw != "" {
		site["path_prefixes"] = splitCSVStrings(raw)
	}
	if raw := strings.TrimSpace(metadata["extra_directives"]); raw != "" {
		site["extra_directives"] = splitCSVStrings(raw)
	}
	for _, key := range []string{"proxy_request_buffering", "proxy_buffering", "websocket"} {
		if value := strings.TrimSpace(metadata[key]); value != "" {
			site[key] = parseBoolLike(value)
		}
	}
}

func proxyRouteProfileForService(serviceName string) string {
	switch serviceName {
	case "livepeer-gateway":
		return "media_ingest"
	case "chartroom", "chatwoot", "foredeck", "grafana", "listmonk", "logbook", "metabase", "steward":
		return "web_ui"
	default:
		return "api"
	}
}

func proxyRouteProfileForKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "media_ingest", "media-ingest":
		return "media_ingest"
	case "media_delivery", "media-delivery", "http_delivery", "http-delivery":
		return "media_delivery"
	case "web", "web_ui", "web-ui", "ui":
		return "web_ui"
	default:
		return "api"
	}
}

func parseBoolLike(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "t", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func splitCSVStrings(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func stringFromAny(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func proxyRouteSliceFromAny(v any) []map[string]any {
	switch typed := v.(type) {
	case []map[string]any:
		return typed
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if route, ok := item.(map[string]any); ok {
				out = append(out, route)
			}
		}
		return out
	default:
		return nil
	}
}

func stringMapFromAny(v any) map[string]string {
	switch typed := v.(type) {
	case map[string]string:
		return typed
	case map[string]any:
		out := make(map[string]string, len(typed))
		for key, value := range typed {
			if s, ok := value.(string); ok {
				out[key] = s
			}
		}
		return out
	default:
		return nil
	}
}

func stringSliceFromAny(v any) []string {
	switch typed := v.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func localFoghornAliasPlayback(manifest *inventory.Manifest, localServices map[string]any) (map[string]any, error) {
	var result map[string]any
	for name, rawPort := range localServices {
		service := proxyServiceConfig(manifest, name)
		serviceType, ok := clusterderive.ManifestServiceType(name, service)
		if !ok || serviceType != "foghorn" {
			continue
		}
		port, ok := rawPort.(int)
		if !ok || port == 0 {
			continue
		}
		meshOnly := provisioner.LocalUpstreamOnLoopbackAndMesh(serviceType, service.Mode)
		if result != nil {
			if result["upstream_port"] != port || result["mesh_only"] != meshOnly {
				return nil, fmt.Errorf("tenant playback has multiple incompatible local Foghorn upstreams")
			}
			continue
		}
		label, ok := pkgdns.PublicSubdomain(serviceType)
		if !ok || label == "" {
			return nil, fmt.Errorf("foghorn has no public service label")
		}
		result = map[string]any{"service_label": label, "zone_label": pkgdns.TenantAliasZoneLabel,
			"root_domain": manifest.RootDomain, "upstream_port": port, "mesh_only": meshOnly}
	}
	return result, nil
}

func addLocalProxyRoutes(routes map[string]any, hostName string, services map[string]inventory.ServiceConfig, skipName string) {
	for name, svc := range services {
		if !svc.Enabled || name == skipName {
			continue
		}
		if !isProxyRouteService(name, svc) {
			continue
		}
		if svc.Host != hostName && !containsHost(svc.Hosts, hostName) {
			continue
		}
		port, err := resolvePort(name, svc)
		if err != nil || port == 0 {
			continue
		}
		routes[name] = port
	}
}

func isProxyRouteService(name string, svc inventory.ServiceConfig) bool {
	if _, ok := proxyRouteServiceNames[name]; ok {
		return true
	}
	serviceType, ok := clusterderive.ManifestServiceType(name, svc)
	if !ok {
		return false
	}
	_, ok = proxyRouteServiceNames[serviceType]
	return ok
}

func resolveRedisInstanceForTask(instanceID, clusterID, hostName string, manifest *inventory.Manifest) *inventory.RedisInstance {
	if manifest.Infrastructure.Redis == nil || instanceID == "" {
		return nil
	}
	var first *inventory.RedisInstance
	for i := range manifest.Infrastructure.Redis.Instances {
		inst := &manifest.Infrastructure.Redis.Instances[i]
		if inst.Name != instanceID {
			continue
		}
		if first == nil {
			first = inst
		}
		if clusterID != "" && inst.Cluster == clusterID {
			return inst
		}
		if clusterID == "" && hostName != "" && inst.Host == hostName {
			return inst
		}
	}
	return first
}

func resolvePostgresInstanceByID(instanceID string, manifest *inventory.Manifest) *inventory.PostgresInstance {
	if manifest == nil || manifest.Infrastructure.Postgres == nil || instanceID == "" {
		return nil
	}
	for i := range manifest.Infrastructure.Postgres.Instances {
		if manifest.Infrastructure.Postgres.Instances[i].Name == instanceID {
			return &manifest.Infrastructure.Postgres.Instances[i]
		}
	}
	return nil
}

func postgresInstancePort(inst *inventory.PostgresInstance) int {
	if inst == nil || inst.Port == 0 {
		return servicedefs.PostgresPort
	}
	return inst.Port
}

func databaseConfigsToMetadata(databases []inventory.DatabaseConfig, defaultPassword string, sharedEnv ...map[string]string) []map[string]string {
	return databaseConfigsToMetadataWithRuntimePrefix(databases, defaultPassword, "", sharedEnv...)
}

func databaseConfigsToMetadataWithRuntimePrefix(databases []inventory.DatabaseConfig, defaultPassword, runtimePrefix string, sharedEnv ...map[string]string) []map[string]string {
	items := make([]map[string]string, 0, len(databases))
	for _, db := range databases {
		item := map[string]string{
			"name":         db.Name,
			"owner":        db.Owner,
			"runtime_role": databaseRuntimeRole(db),
		}
		password := databaseConfigPassword(db, defaultPassword, sharedEnv...)
		if password != "" {
			item["password"] = password
		}
		if runtimePassword := databaseConfigRuntimePasswordForScope(db, runtimePrefix, sharedEnv...); runtimePassword != "" {
			item["runtime_password"] = runtimePassword
		}
		items = append(items, item)
	}
	return items
}

func databaseConfigRuntimePassword(db inventory.DatabaseConfig, sharedEnv ...map[string]string) string {
	return databaseConfigRuntimePasswordForScope(db, "", sharedEnv...)
}

func databaseConfigRuntimePasswordForScope(db inventory.DatabaseConfig, instancePrefix string, sharedEnv ...map[string]string) string {
	if len(sharedEnv) == 0 {
		return ""
	}
	owner := strings.TrimSpace(db.Owner)
	if owner == "" {
		owner = strings.TrimSpace(db.Name)
	}
	return declaredPostgresRuntimePassword(sharedEnv[0], instancePrefix, db.Name, owner)
}

func databaseConfigPassword(db inventory.DatabaseConfig, defaultPassword string, sharedEnv ...map[string]string) string {
	owner := db.Owner
	if owner == "" {
		owner = db.Name
	}
	if len(sharedEnv) > 0 {
		for _, key := range declaredPostgresPasswordEnvKeys("", db.Name, owner) {
			if password := strings.TrimSpace(sharedEnv[0][key]); password != "" {
				return password
			}
		}
	}
	return defaultPassword
}

func postgresInstancePassword(inst *inventory.PostgresInstance, sharedEnv map[string]string) string {
	if inst == nil {
		return ""
	}
	if inst.Password != "" {
		return inst.Password
	}
	prefix := "POSTGRES_" + envNameToken(inst.Name)
	if password := strings.TrimSpace(sharedEnv[prefix+"_PASSWORD"]); password != "" {
		return password
	}
	return strings.TrimSpace(sharedEnv["DATABASE_PASSWORD"])
}

func expandedYugabyteDatabaseConfigs(databases []inventory.DatabaseConfig, manifest *inventory.Manifest) []inventory.DatabaseConfig {
	if manifest == nil || len(databases) == 0 {
		return databases
	}
	items := make([]inventory.DatabaseConfig, 0, len(databases))
	seen := map[string]struct{}{}
	for _, db := range databases {
		expanded := clusterScopedDatabaseAliases(db, manifest)
		if len(expanded) == 0 {
			if databaseTemplateOwnedElsewhere(db.Name, manifest) {
				continue
			}
			key := databaseConfigKey(db)
			if _, ok := seen[key]; !ok {
				items = append(items, db)
				seen[key] = struct{}{}
			}
			continue
		}
		for _, item := range expanded {
			key := databaseConfigKey(item)
			if _, ok := seen[key]; ok {
				continue
			}
			items = append(items, item)
			seen[key] = struct{}{}
		}
	}
	return items
}

func yugabyteSchemaDatabases(databases []inventory.DatabaseConfig, manifest *inventory.Manifest) []provisioner.SchemaDatabase {
	if manifest == nil || len(databases) == 0 {
		return schemaDatabasesFromConfigs(databases)
	}
	items := make([]provisioner.SchemaDatabase, 0, len(databases))
	seen := map[string]struct{}{}
	for _, db := range databases {
		logicalName := strings.TrimSpace(db.Name)
		expanded := clusterScopedDatabaseAliases(db, manifest)
		if len(expanded) == 0 {
			if databaseTemplateOwnedElsewhere(db.Name, manifest) {
				continue
			}
			source := yugabyteLogicalDatabaseName(db.Name, manifest)
			if source == db.Name {
				source = ""
			}
			addSchemaDatabase(&items, seen, db.Name, db.Owner, databaseRuntimeRole(db), source, source)
			continue
		}
		for _, item := range expanded {
			addSchemaDatabase(&items, seen, item.Name, item.Owner, databaseRuntimeRole(item), logicalName, logicalName)
		}
	}
	return items
}

func schemaDatabasesFromConfigs(databases []inventory.DatabaseConfig) []provisioner.SchemaDatabase {
	items := make([]provisioner.SchemaDatabase, 0, len(databases))
	seen := map[string]struct{}{}
	for _, db := range databases {
		addSchemaDatabase(&items, seen, db.Name, db.Owner, databaseRuntimeRole(db), "", "")
	}
	return items
}

func addSchemaDatabase(items *[]provisioner.SchemaDatabase, seen map[string]struct{}, name, owner, runtimeRole, sourceName, schema string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	owner = strings.TrimSpace(owner)
	if owner == "" {
		owner = name
	}
	runtimeRole = strings.TrimSpace(runtimeRole)
	if runtimeRole == "" {
		runtimeRole = owner + "_runtime"
	}
	key := name + "\x00" + owner + "\x00" + runtimeRole + "\x00" + strings.TrimSpace(sourceName) + "\x00" + strings.TrimSpace(schema)
	if _, ok := seen[key]; ok {
		return
	}
	*items = append(*items, provisioner.SchemaDatabase{
		Name:        name,
		Owner:       owner,
		RuntimeRole: runtimeRole,
		SourceName:  strings.TrimSpace(sourceName),
		Schema:      strings.TrimSpace(schema),
	})
	seen[key] = struct{}{}
}

// validateClusteredFoghornDatabases fails during planning when a CLUSTERED, ALIASED Foghorn (e.g. foghorn-eu with a
// cluster, deploying as foghorn) has no per-cell physical database declared. Each cell REQUIRES its own physical
// Foghorn database because cell_storage_identity is a singleton — two cells sharing one database clash at first boot.
// The DSN resolver no longer falls back to the shared deploy database for an aliased service, so an undeclared per-cell
// database would otherwise surface only as a boot failure after a "successful" provision; refuse it up front instead.
func validateClusteredFoghornDatabases(manifest *inventory.Manifest) error {
	if manifest == nil {
		return nil
	}
	for serviceID, svc := range manifest.Services {
		if !svc.Enabled {
			continue
		}
		deploy := strings.TrimSpace(svc.Deploy)
		if deploy == "" {
			deploy = serviceID
		}
		// Only a clustered, aliased Foghorn is a cell that needs a dedicated database. A non-aliased single Foghorn
		// (ServiceID == deploy) binds the deploy database directly; a cluster-less alias is not a cell.
		alias := strings.ReplaceAll(serviceID, "-", "_")
		if deploy != "foghorn" || alias == deploy || strings.TrimSpace(svc.Cluster) == "" {
			continue
		}
		view, err := manifest.WithDatabaseDeployment(manifest.ServiceDatabaseDeployment(serviceID))
		if err != nil {
			if manifest.Infrastructure.Postgres == nil && len(manifest.Infrastructure.DatabaseDeployments) == 0 {
				continue
			}
			return err
		}
		declared := map[string]struct{}{}
		for _, db := range expandedYugabyteDatabaseConfigs(view.Infrastructure.Postgres.Databases, view) {
			declared[db.Name] = struct{}{}
		}
		for _, inst := range view.Infrastructure.Postgres.Instances {
			for _, db := range inst.Databases {
				declared[db.Name] = struct{}{}
			}
		}
		if _, ok := declared[alias]; !ok {
			return fmt.Errorf("clustered Foghorn %q requires its own per-cell database %q, but it is not declared; each cell needs a separate physical Foghorn database because cell_storage_identity is a singleton. Declare the logical `foghorn` database so it expands per cell, or declare %q explicitly", serviceID, alias, alias)
		}
	}
	return nil
}

// validateRequiredServiceDependencies refuses a non-dev manifest that enables a service but not a service it requires
// (a non-optional edge in pkg/topology). Env generation skips a dependency whose target is absent, so without this
// check such a manifest plans and provisions cleanly and the dependent service runs with that API disabled.
func validateRequiredServiceDependencies(manifest *inventory.Manifest) error {
	if manifest == nil || isDevProfile(manifest) {
		return nil
	}
	var problems []string
	seen := map[string]struct{}{}
	for _, configs := range []map[string]inventory.ServiceConfig{manifest.Services, manifest.Interfaces, manifest.Observability} {
		for name, svc := range configs {
			if !svc.Enabled {
				continue
			}
			deploy, err := resolveDeployName(name, svc)
			if err != nil {
				continue
			}
			for _, dep := range topology.RequiredServiceEnv(deploy) {
				if dep.TargetServiceID == "" || manifestServiceEnabledForDeploy(manifest, dep.TargetServiceID) {
					continue
				}
				problem := fmt.Sprintf("%s requires %s (%s: %s)", deploy, dep.TargetServiceID, dep.EnvKey, dep.Purpose)
				if _, dup := seen[problem]; !dup {
					seen[problem] = struct{}{}
					problems = append(problems, problem)
				}
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("required dependency services are not enabled in the manifest: %s", strings.Join(problems, "; "))
}

func clusterScopedDatabaseAliases(db inventory.DatabaseConfig, manifest *inventory.Manifest) []inventory.DatabaseConfig {
	logicalName := strings.TrimSpace(db.Name)
	if logicalName == "" {
		return nil
	}
	serviceIDs := make([]string, 0, len(manifest.Services))
	for serviceID, svc := range manifest.Services {
		if !svc.Enabled || strings.TrimSpace(svc.Cluster) == "" {
			continue
		}
		deploy := strings.TrimSpace(svc.Deploy)
		if deploy == "" {
			deploy = serviceID
		}
		if deploy != logicalName {
			continue
		}
		if manifest.ServiceDatabaseDeployment(serviceID) != inventory.DatabaseDeploymentName(manifest.DatabaseDeployment) {
			continue
		}
		alias := strings.ReplaceAll(serviceID, "-", "_")
		if alias == logicalName {
			continue
		}
		serviceIDs = append(serviceIDs, serviceID)
	}
	sort.Strings(serviceIDs)
	items := make([]inventory.DatabaseConfig, 0, len(serviceIDs))
	for _, serviceID := range serviceIDs {
		alias := strings.ReplaceAll(serviceID, "-", "_")
		item := db
		item.Name = alias
		item.Owner = alias
		if strings.TrimSpace(db.RuntimeRole) != "" {
			item.RuntimeRole = alias + "_runtime"
		}
		items = append(items, item)
	}
	return items
}

// yugabyteLogicalDatabaseName maps a physical per-cell database name produced by clusterScopedDatabaseAliases back to
// the logical database whose embedded schema and layout it uses. Names that are not cell aliases map to themselves.
func yugabyteLogicalDatabaseName(name string, manifest *inventory.Manifest) string {
	name = strings.TrimSpace(name)
	if manifest == nil {
		return name
	}
	for serviceID, svc := range manifest.Services {
		if !svc.Enabled || strings.TrimSpace(svc.Cluster) == "" {
			continue
		}
		deploy := strings.TrimSpace(svc.Deploy)
		if deploy == "" {
			deploy = serviceID
		}
		// A per-cluster alias (foghorn-eu -> foghorn_eu) renames a shared
		// template; a service's own database (network-observer ->
		// network_observer) is the deploy name in database spelling.
		if alias := strings.ReplaceAll(serviceID, "-", "_"); alias == name && alias != strings.ReplaceAll(deploy, "-", "_") {
			return deploy
		}
	}
	return name
}

func databaseConfigKey(db inventory.DatabaseConfig) string {
	return strings.TrimSpace(db.Name) + "\x00" + strings.TrimSpace(db.Owner) + "\x00" + strings.TrimSpace(db.RuntimeRole)
}

func yugabyteDatabaseConfigsToMetadata(databases []inventory.DatabaseConfig, manifest *inventory.Manifest, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, fallbackPassword string) []map[string]string {
	items := make([]map[string]string, 0, len(databases))
	for _, db := range databases {
		item := map[string]string{
			"name":          db.Name,
			"owner":         db.Owner,
			"runtime_role":  databaseRuntimeRole(db),
			"layout_source": yugabyteLogicalDatabaseName(db.Name, manifest),
		}
		if password := yugabyteDatabasePassword(db, manifest, sharedEnv, clusterEnvs, fallbackPassword); password != "" {
			item["password"] = password
		}
		if runtimePassword := yugabyteDatabaseRuntimePassword(db, manifest, sharedEnv, clusterEnvs); runtimePassword != "" {
			item["runtime_password"] = runtimePassword
		}
		items = append(items, item)
	}
	return items
}

func yugabyteDatabaseRuntimePassword(db inventory.DatabaseConfig, manifest *inventory.Manifest, sharedEnv map[string]string, clusterEnvs map[string]map[string]string) string {
	names := map[string]struct{}{}
	for _, value := range []string{db.Name, db.Owner} {
		value = strings.TrimSpace(value)
		if value != "" {
			names[value] = struct{}{}
		}
	}
	if manifest != nil {
		for serviceID, svc := range manifest.Services {
			if _, ok := names[strings.ReplaceAll(serviceID, "-", "_")]; !ok {
				continue
			}
			if clusterEnv := clusterEnvs[strings.TrimSpace(svc.Cluster)]; clusterEnv != nil {
				effectiveEnv := maps.Clone(sharedEnv)
				maps.Copy(effectiveEnv, clusterEnv)
				return databaseConfigRuntimePassword(db, effectiveEnv)
			}
		}
	}
	return databaseConfigRuntimePassword(db, sharedEnv)
}

func yugabyteDatabasePassword(db inventory.DatabaseConfig, manifest *inventory.Manifest, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, fallbackPassword string) string {
	names := map[string]struct{}{}
	for _, value := range []string{db.Name, db.Owner} {
		value = strings.TrimSpace(value)
		if value != "" {
			names[value] = struct{}{}
		}
	}
	if manifest != nil {
		for serviceID, svc := range manifest.Services {
			serviceDBName := strings.ReplaceAll(serviceID, "-", "_")
			if _, ok := names[serviceDBName]; !ok {
				continue
			}
			clusterID := strings.TrimSpace(svc.Cluster)
			if clusterID == "" {
				continue
			}
			if clusterEnv := clusterEnvs[clusterID]; clusterEnv != nil {
				if password := strings.TrimSpace(clusterEnv["DATABASE_PASSWORD"]); password != "" {
					return password
				}
			}
		}
	}
	if fallbackPassword != "" {
		return fallbackPassword
	}
	return strings.TrimSpace(sharedEnv["DATABASE_PASSWORD"])
}

func databaseRuntimeRole(db inventory.DatabaseConfig) string {
	if role := strings.TrimSpace(db.RuntimeRole); role != "" {
		return role
	}
	owner := strings.TrimSpace(db.Owner)
	if owner == "" {
		owner = strings.TrimSpace(db.Name)
	}
	if owner == "" {
		return ""
	}
	return owner + "_runtime"
}

func stringMapToAnyMap(values map[string]string) map[string]any {
	out := make(map[string]any, len(values))
	for k, v := range values {
		out[k] = v
	}
	return out
}

// kafkaClusterView is the flattened shape that planner + provisioner work
// against. Both the primary KafkaConfig and each RegionalKafkaCluster project
// into one view — the rest of the kafka plumbing reads only this view and is
// unaware whether it's looking at the primary or a regional entry.
type kafkaClusterView struct {
	RegionID                             string // explicit region_id from manifest; empty falls back to inference from broker host labels
	Role                                 string // "aggregator" | "regional"; resolved (never empty after allKafkaClusters)
	ClusterID                            string
	ControllerPort                       int
	Controllers                          []inventory.KafkaController
	Brokers                              []inventory.KafkaBroker
	Topics                               []inventory.KafkaTopic
	DeleteTopicEnable                    *bool
	MinInSyncReplicas                    int
	OffsetsTopicReplicationFactor        int
	TransactionStateLogReplicationFactor int
	TransactionStateLogMinISR            int
}

// isAggregatorPinnedService reports whether the named service must always
// bind the aggregator Kafka cluster, regardless of which region its host
// happens to be in. Central writers/consumers belong here:
//
//   - periscope-ingest: writes central ClickHouse; every replica consumes the
//     same aggregator Kafka topic set in one consumer group.
//   - purser / periscope-metering: central billing consumer and producer.
//   - commodore: central control-plane Kafka producer.
//   - bosun: consumes domain.events and its mirrored copies in one durable
//     group; every replica must bind the cluster the mirrors write into.
//   - network-observer: combines local and mirrored gateway discoveries.
//
// Region-local services (decklog, signalman) and pool-assigned media services
// (foghorn, chandler, livepeer-gateway) pick Kafka via serviceKafkaCluster's
// region resolution. See docs/architecture/service-events.md.
func isAggregatorPinnedService(serviceType string) bool {
	switch serviceType {
	case "periscope-ingest", "periscope-metering", "purser", "periscope-query", "commodore", "bosun", "network-observer":
		return true
	default:
		return false
	}
}

func serviceKafkaCluster(manifest *inventory.Manifest, mediaClusterID, taskRegion string) *kafkaClusterView {
	views := allKafkaClusters(manifest)
	if len(views) == 0 {
		return &kafkaClusterView{}
	}
	primary := views[0]
	region := strings.TrimSpace(taskRegion)
	if mediaClusterID != "" {
		if cluster, ok := manifest.Clusters[mediaClusterID]; ok && strings.TrimSpace(cluster.Region) != "" {
			region = strings.TrimSpace(cluster.Region)
		}
	}
	if region == "" {
		return &primary
	}
	for i := range views {
		if views[i].RegionID == region || (views[i].RegionID == "" && singleKafkaBrokerRegion(manifest, &views[i]) == region) {
			return &views[i]
		}
	}
	return &primary
}

// allKafkaClusters returns one kafkaClusterView per declared Kafka cluster.
// The primary KafkaConfig is always index 0 (with RegionID = ""); each
// RegionalKafkaCluster follows. Returns nil when Kafka is disabled or
// unconfigured.
func allKafkaClusters(manifest *inventory.Manifest) []kafkaClusterView {
	if manifest == nil || manifest.Infrastructure.Kafka == nil || !manifest.Infrastructure.Kafka.Enabled {
		return nil
	}
	k := manifest.Infrastructure.Kafka
	views := make([]kafkaClusterView, 0, 1+len(k.Regional))
	if k.ClusterID != "" || len(k.Brokers) > 0 || len(k.Controllers) > 0 {
		topRole := k.Role
		if topRole == "" {
			topRole = "aggregator"
		}
		views = append(views, kafkaClusterView{
			RegionID:                             k.RegionID,
			Role:                                 topRole,
			ClusterID:                            k.ClusterID,
			ControllerPort:                       k.ControllerPort,
			Controllers:                          k.Controllers,
			Brokers:                              k.Brokers,
			Topics:                               k.Topics,
			DeleteTopicEnable:                    k.DeleteTopicEnable,
			MinInSyncReplicas:                    k.MinInSyncReplicas,
			OffsetsTopicReplicationFactor:        k.OffsetsTopicReplicationFactor,
			TransactionStateLogReplicationFactor: k.TransactionStateLogReplicationFactor,
			TransactionStateLogMinISR:            k.TransactionStateLogMinISR,
		})
	}
	for _, rc := range k.Regional {
		role := rc.Role
		if role == "" {
			role = "regional"
		}
		views = append(views, kafkaClusterView{
			RegionID:                             rc.RegionID,
			Role:                                 role,
			ClusterID:                            rc.ClusterID,
			ControllerPort:                       rc.ControllerPort,
			Controllers:                          rc.Controllers,
			Brokers:                              rc.Brokers,
			Topics:                               rc.Topics,
			DeleteTopicEnable:                    rc.DeleteTopicEnable,
			MinInSyncReplicas:                    rc.MinInSyncReplicas,
			OffsetsTopicReplicationFactor:        rc.OffsetsTopicReplicationFactor,
			TransactionStateLogReplicationFactor: rc.TransactionStateLogReplicationFactor,
			TransactionStateLogMinISR:            rc.TransactionStateLogMinISR,
		})
	}
	return views
}

// findKafkaClusterView returns the view matching task.ClusterID. Primary
// cluster matches the empty-string region; regional entries match by their
// RegionID. Returns nil when no kafka is configured or the region is unknown.
func findKafkaClusterView(manifest *inventory.Manifest, regionID string) *kafkaClusterView {
	for _, v := range allKafkaClusters(manifest) {
		if v.RegionID == regionID {
			return &v
		}
	}
	return nil
}

func buildControllerQuorum(manifest *inventory.Manifest, c *kafkaClusterView) string {
	if c == nil {
		return ""
	}
	port := c.ControllerPort
	if port == 0 {
		port = servicedefs.KafkaControllerPort
	}
	voters := make([]string, 0, len(c.Brokers))
	for _, b := range c.Brokers {
		voters = append(voters, fmt.Sprintf("%d@%s:%d", b.ID, manifest.MeshAddress(b.Host), port))
	}
	return strings.Join(voters, ",")
}

func buildBootstrapServers(manifest *inventory.Manifest, c *kafkaClusterView) string {
	if c == nil {
		return ""
	}
	servers := make([]string, 0, len(c.Controllers))
	for _, ctrl := range c.Controllers {
		port := ctrl.Port
		if port == 0 {
			port = servicedefs.KafkaControllerPort
		}
		servers = append(servers, fmt.Sprintf("%s:%d", manifest.MeshAddress(ctrl.Host), port))
	}
	return strings.Join(servers, ",")
}

func buildDedicatedControllerQuorum(manifest *inventory.Manifest, c *kafkaClusterView) string {
	if c == nil {
		return ""
	}
	voters := make([]string, 0, len(c.Controllers))
	for _, ctrl := range c.Controllers {
		port := ctrl.Port
		if port == 0 {
			port = servicedefs.KafkaControllerPort
		}
		voters = append(voters, fmt.Sprintf("%d@%s:%d", ctrl.ID, manifest.MeshAddress(ctrl.Host), port))
	}
	return strings.Join(voters, ",")
}

func kafkaControllersToMetadata(manifest *inventory.Manifest, c *kafkaClusterView) []map[string]any {
	if c == nil {
		return nil
	}
	controllers := make([]map[string]any, 0, len(c.Controllers))
	for _, ctrl := range c.Controllers {
		port := ctrl.Port
		if port == 0 {
			port = servicedefs.KafkaControllerPort
		}
		entry := map[string]any{
			"host": manifest.MeshAddress(ctrl.Host),
			"id":   ctrl.ID,
			"port": port,
		}
		if ctrl.DirID != "" {
			entry["dir_id"] = ctrl.DirID
		}
		controllers = append(controllers, entry)
	}
	return controllers
}

func aggregatorKafkaClusterView(manifest *inventory.Manifest) *kafkaClusterView {
	if manifest == nil {
		return nil
	}
	for _, v := range allKafkaClusters(manifest) {
		if v.Role == "aggregator" {
			return &v
		}
	}
	return nil
}

func kafkaClusterAlias(manifest *inventory.Manifest, cluster *kafkaClusterView) string {
	if cluster == nil {
		return ""
	}
	if cluster.RegionID != "" {
		return cluster.RegionID
	}
	if region := singleKafkaBrokerRegion(manifest, cluster); region != "" {
		return region
	}
	return "central"
}

func singleKafkaBrokerRegion(manifest *inventory.Manifest, cluster *kafkaClusterView) string {
	if manifest == nil || cluster == nil {
		return ""
	}
	var region string
	for _, broker := range cluster.Brokers {
		host, ok := manifest.GetHost(broker.Host)
		if !ok {
			return ""
		}
		hostRegion := strings.TrimSpace(host.Labels["region"])
		if hostRegion == "" {
			return ""
		}
		if region == "" {
			region = hostRegion
			continue
		}
		if region != hostRegion {
			return ""
		}
	}
	return region
}

// replicasForCluster returns the replication factor that lands within
// `cluster`'s broker count. operatorDefault wins when it is non-zero AND fits;
// otherwise we use the broker count itself. MM2's source-side topics
// (offset-syncs, heartbeats) live in the source cluster, so a 1-broker US
// source cannot host RF=3 — the worker startup would fail.
func replicasForCluster(cluster *kafkaClusterView, operatorDefault int) int {
	if cluster == nil {
		if operatorDefault > 0 {
			return operatorDefault
		}
		return 1
	}
	brokerCount := len(cluster.Brokers)
	if brokerCount == 0 {
		brokerCount = 1
	}
	if operatorDefault > 0 && operatorDefault <= brokerCount {
		return operatorDefault
	}
	return brokerCount
}

// kafkaBrokersBootstrap renders a Kafka bootstrap.servers string from a cluster's
// brokers using mesh-reachable hostnames.
func kafkaBrokersBootstrap(manifest *inventory.Manifest, c *kafkaClusterView) string {
	if c == nil {
		return ""
	}
	parts := make([]string, 0, len(c.Brokers))
	for _, broker := range c.Brokers {
		port := broker.Port
		if port == 0 {
			port = servicedefs.KafkaBrokerPort
		}
		parts = append(parts, fmt.Sprintf("%s:%d", manifest.MeshAddress(broker.Host), port))
	}
	return strings.Join(parts, ",")
}

func kafkaBrokersToMetadata(manifest *inventory.Manifest, c *kafkaClusterView) []map[string]any {
	if c == nil {
		return nil
	}
	brokers := make([]map[string]any, 0, len(c.Brokers))
	for _, broker := range c.Brokers {
		port := broker.Port
		if port == 0 {
			port = servicedefs.KafkaBrokerPort
		}
		brokers = append(brokers, map[string]any{
			"host": manifest.MeshAddress(broker.Host),
			"id":   broker.ID,
			"port": port,
		})
	}
	return brokers
}

func buildInitialControllers(manifest *inventory.Manifest, c *kafkaClusterView) string {
	if c == nil {
		return ""
	}
	parts := make([]string, 0, len(c.Controllers))
	for _, ctrl := range c.Controllers {
		port := ctrl.Port
		if port == 0 {
			port = servicedefs.KafkaControllerPort
		}
		parts = append(parts, fmt.Sprintf("%d@%s:%d:%s", ctrl.ID, manifest.MeshAddress(ctrl.Host), port, ctrl.DirID))
	}
	return strings.Join(parts, ",")
}

func kafkaTopicsToMetadata(topics []inventory.KafkaTopic) []map[string]any {
	metadata := make([]map[string]any, 0, len(topics))
	for _, topic := range topics {
		metadata = append(metadata, map[string]any{
			"name":               topic.Name,
			"partitions":         topic.Partitions,
			"replication_factor": topic.ReplicationFactor,
			"config":             topic.Config,
		})
	}
	return metadata
}

// buildAnalyticsNamedCollections renders the ClickHouse-to-Postgres named
// collections for operator tenant-activity analytics. Each collection maps one
// service schema to the corresponding manifest database and authenticates as
// frameworks_analytics_ro.
// Returns nil when the manifest has no Postgres or the password is absent so
// the role var removes any previously managed drop-in.
func buildAnalyticsNamedCollections(manifest *inventory.Manifest, sharedEnv map[string]string) []map[string]any {
	password := sharedEnv["ANALYTICS_RO_PASSWORD"]
	if password == "" {
		return nil
	}
	var collections []map[string]any
	for _, schema := range []string{"quartermaster", "commodore", "purser"} {
		view, err := manifest.WithDatabaseDeployment(manifest.ServiceDatabaseDeployment(schema))
		if err != nil {
			continue
		}
		task := &orchestrator.Task{Type: schema, ServiceID: schema}
		inst, db, ok := declaredPostgresDatabaseForService(task, view, map[string]string{"DATABASE_NAME": schema})
		if !ok {
			continue
		}
		pg := view.Infrastructure.Postgres
		pgHostName, port := pg.Host, pg.EffectivePort()
		if inst != nil {
			pgHostName, port = inst.Host, postgresInstancePort(inst)
		} else if pg.IsYugabyte() && len(pg.Nodes) > 0 {
			pgHostName = pg.Nodes[0].Host
		}
		// Loopback is valid only when every ClickHouse node shares the SQL host,
		// and only for PostgreSQL: YSQL takes a single bind address, the node's
		// WireGuard address, and does not listen on loopback.
		pgAddr := manifest.MeshAddress(pgHostName)
		yugabyteNode := inst == nil && pg.IsYugabyte()
		if ch := manifest.Infrastructure.ClickHouse; ch != nil && !yugabyteNode && len(ch.AllHosts()) == 1 && ch.HasHost(pgHostName) {
			pgAddr = "127.0.0.1"
		}
		if pgAddr == "" {
			continue
		}
		collections = append(collections, map[string]any{
			"name":     schema + "_pg",
			"settings": map[string]any{"host": pgAddr, "port": port, "database": db.Name, "schema": schema, "user": "frameworks_analytics_ro", "password": password},
		})
	}
	return collections
}

// extractInfraCredentials picks database credentials out of the preloaded
// shared env for infrastructure Initialize/Configure steps.
func extractInfraCredentials(env map[string]string) map[string]any {
	result := make(map[string]any)
	if v := env["DATABASE_PASSWORD"]; v != "" {
		result["postgres_password"] = v
	}
	if v := env["DATABASE_RUNTIME_PASSWORD"]; v != "" {
		result["postgres_runtime_password"] = v
	}
	if v := env["CLICKHOUSE_PASSWORD"]; v != "" {
		result["clickhouse_password"] = v
	}
	if v := env["CLICKHOUSE_READONLY_PASSWORD"]; v != "" {
		result["clickhouse_readonly_password"] = v
	}
	return result
}

func startTaskProgressLogger(cmd *cobra.Command, task *orchestrator.Task, interval time.Duration) func() {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	start := time.Now()
	ticker := time.NewTicker(interval)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ticker.C:
				fmt.Fprintf(cmd.OutOrStdout(), "    ... still provisioning %s (elapsed %s)\n", task.Name, time.Since(start).Round(time.Second))
			case <-done:
				ticker.Stop()
				return
			}
		}
	}()
	return func() {
		close(done)
	}
}

const (
	provisionDetectTimeout = 10 * time.Second
	// provisionApplyStallWindow is how long a role run (provision, precheck,
	// deploy, restart) may print no ansible output before it is cancelled.
	// Fresh hosts may download large infrastructure archives from upstream
	// mirrors in one silent task before Ansible can configure them.
	provisionApplyStallWindow = 20 * time.Minute
	// provisionInitializeStallWindow bounds silence in a role's init run and in
	// each control-plane step of the initialize phase (Quartermaster bootstrap,
	// tenant alias resolution, mesh reachability).
	provisionInitializeStallWindow = 2 * time.Minute
	provisionValidateTimeout       = 75 * time.Second
	// Quartermaster clients use WaitForReady. Allow a newly established
	// port-forward to become ready within one initialize stall window.
	quartermasterRPCTimeout = 30 * time.Second
	nodeBaselineConcurrency = 8
)

// runProvisionWatchedPhase runs a role-backed phase under a progress watchdog:
// every ansible output line of the run is progress, so the phase runs as long
// as the role keeps moving and is cancelled only after stall without output.
func runProvisionWatchedPhase(parent context.Context, stall time.Duration, phase string, fn func(context.Context) error) error {
	phaseCtx, w := watchdog.Start(parent, phase, stall)
	defer w.Stop()

	err := fn(phaseCtx)
	if parent.Err() != nil {
		if err == nil {
			return parent.Err()
		}
		return fmt.Errorf("%s interrupted by parent context: %w", phase, err)
	}
	if stallErr := w.Stalled(); stallErr != nil {
		if err == nil {
			return stallErr
		}
		return w.Err(err)
	}
	return err
}

func runProvisionPhase(parent context.Context, timeout time.Duration, phase string, fn func(context.Context) error) error {
	phaseCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	if err := fn(phaseCtx); err != nil {
		if parent.Err() != nil {
			return fmt.Errorf("%s interrupted by parent context: %w", phase, err)
		}
		if errors.Is(phaseCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%s timed out after %s: %w", phase, timeout.Round(time.Second), err)
		}
		return err
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	if errors.Is(phaseCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%s timed out after %s", phase, timeout.Round(time.Second))
	}
	return nil
}

func reportAutomaticRollbackSkipped(out io.Writer, reason string) {
	fmt.Fprintf(out, "  Automatic rollback skipped: %s. Services were left running; fix the issue and re-run provisioning or finalization.\n", reason)
}

// rollbackProvisionedTasks stops only tasks that explicitly opt in to automatic
// cleanup. Production services and infrastructure are preserved by default.
// Cleanup errors are collected and reported, not swallowed.
func rollbackProvisionedTasks(ctx context.Context, cmd *cobra.Command, pool *ssh.Pool, tasks []provisionedTask) {
	if len(tasks) == 0 {
		return
	}

	rollbackTasks := make([]provisionedTask, 0, len(tasks))
	preservedMesh := 0
	preservedPersistent := 0
	for _, task := range tasks {
		if task.task.Phase == orchestrator.PhaseMesh {
			preservedMesh++
			continue
		}
		if !automaticRollbackAllowed(task.task) {
			preservedPersistent++
			continue
		}
		rollbackTasks = append(rollbackTasks, task)
	}
	if preservedMesh > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  Preserving %d mesh substrate service(s).\n", preservedMesh)
	}
	if preservedPersistent > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  Preserving %d service(s) not marked rollback-safe.\n", preservedPersistent)
	}
	if len(rollbackTasks) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "  No rollback-safe services to clean up.")
		return
	}

	fmt.Fprintf(cmd.OutOrStdout(), "  Stopping %d rollback-safe service(s)...\n", len(rollbackTasks))

	var rollbackFailures []string

	// Rollback in reverse order (most recent first)
	for i := len(rollbackTasks) - 1; i >= 0; i-- {
		t := rollbackTasks[i]
		fmt.Fprintf(cmd.OutOrStdout(), "    Stopping %s on %s...\n", t.task.Name, t.task.Host)

		prov, err := provisioner.GetProvisioner(t.task.Type, pool)
		if err != nil {
			msg := fmt.Sprintf("%s on %s: could not get provisioner: %v", t.task.Name, t.task.Host, err)
			rollbackFailures = append(rollbackFailures, msg)
			ux.Fail(cmd.OutOrStdout(), msg)
			continue
		}

		if err := prov.Cleanup(ctx, t.host, t.config); err != nil {
			msg := fmt.Sprintf("%s on %s: cleanup failed: %v", t.task.Name, t.task.Host, err)
			rollbackFailures = append(rollbackFailures, msg)
			ux.Fail(cmd.OutOrStdout(), msg)
		} else {
			ux.Success(cmd.OutOrStdout(), "Stopped")
		}
	}

	if len(rollbackFailures) > 0 {
		ux.Warn(cmd.OutOrStdout(), fmt.Sprintf("Rollback completed with %d failure(s):", len(rollbackFailures)))
		for _, f := range rollbackFailures {
			fmt.Fprintf(cmd.OutOrStdout(), "    - %s\n", f)
		}
		fmt.Fprintln(cmd.OutOrStdout(), "  Cluster is in inconsistent state. Manual cleanup may be required.")
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "  Rollback complete — all services stopped.")
	}
	fmt.Fprintln(cmd.OutOrStdout(), "  Fix the issue and re-run provisioning.")
}

func captureQuartermasterDiagnostics(ctx context.Context, out io.Writer, manifest *inventory.Manifest, pool *ssh.Pool) {
	if manifest == nil || pool == nil {
		return
	}
	svc, ok := manifest.Services["quartermaster"]
	if !ok {
		return
	}
	for _, hostName := range orchestrator.ServiceHosts(svc) {
		host, ok := manifest.GetHost(hostName)
		if !ok {
			fmt.Fprintf(out, "  Quartermaster diagnostics skipped: host %q not found in manifest\n", hostName)
			continue
		}
		captureQuartermasterHostDiagnostics(ctx, out, host, hostName, pool)
	}
}

func captureQuartermasterHostDiagnostics(ctx context.Context, out io.Writer, host inventory.Host, hostName string, pool *ssh.Pool) {
	fmt.Fprintf(out, "\n  Quartermaster diagnostics on %s before rollback:\n", hostName)
	base := provisioner.NewBaseProvisioner("quartermaster-diagnostics", pool)
	result, err := base.RunCommand(ctx, host, fmt.Sprintf(`
set +e
echo "== systemctl status frameworks-quartermaster =="
systemctl status frameworks-quartermaster --no-pager --full
echo
echo "== journalctl -u frameworks-quartermaster -n 200 =="
journalctl -u frameworks-quartermaster -n 200 --no-pager -o short-iso
echo
echo "== service bootstrap failure artifacts =="
ls -l /var/lib/frameworks/quartermaster/bootstrap-failed-*.yaml 2>/dev/null || true
echo
echo "== listeners %[1]d/%[2]d =="
ss -ltnp 2>/dev/null | awk '$4 ~ /:(%[1]d|%[2]d)$/ { print }'
echo
echo "== addresses =="
ip -br addr show 2>/dev/null
`, servicedefs.Services["quartermaster"].DefaultPort, servicedefsGRPCPort("quartermaster")))
	if err != nil {
		fmt.Fprintf(out, "    diagnostics failed: %v\n", err)
		return
	}
	text := strings.TrimSpace(result.Stdout)
	if stderr := strings.TrimSpace(result.Stderr); stderr != "" {
		if text != "" {
			text += "\n"
		}
		text += "stderr:\n" + stderr
	}
	if text == "" {
		text = "(no output)"
	}
	fmt.Fprintln(out, text)
}

func capturePrivateerDiagnostics(ctx context.Context, out io.Writer, host inventory.Host, pool *ssh.Pool) {
	fmt.Fprintf(out, "\n  Privateer diagnostics for %s before rollback:\n", host.Name)
	base := provisioner.NewBaseProvisioner("privateer-diagnostics", pool)
	result, err := base.RunCommand(ctx, host, fmt.Sprintf(`
set +e
echo "== systemctl status frameworks-privateer =="
systemctl status frameworks-privateer --no-pager --full
echo
echo "== systemctl status frameworks-privateer-resolved =="
systemctl status frameworks-privateer-resolved --no-pager --full
echo
echo "== journalctl -u frameworks-privateer -n 200 =="
journalctl -u frameworks-privateer -n 200 --no-pager -o short-iso
echo
echo "== listeners %[1]d/%[2]d =="
ss -ltnup 2>/dev/null | awk '$5 ~ /:(%[1]d|%[2]d)$/ || $4 ~ /:(%[1]d|%[2]d)$/ { print }'
echo
echo "== wg0 =="
ip -br addr show wg0 2>/dev/null
wg show wg0 2>/dev/null
echo
echo "== privateer health =="
curl -fsS --max-time 3 http://127.0.0.1:%[1]d/health 2>&1
echo
echo "== .internal resolver =="
resolvectl status wg0 2>/dev/null
getent hosts quartermaster.internal 2>&1
echo
echo "== privateer env keys =="
test -f /etc/privateer/privateer.env && sed 's/=.*/=<redacted>/' /etc/privateer/privateer.env
`, servicedefs.Services["privateer"].DefaultPort, servicedefs.PrivateerDNSPort))
	if err != nil {
		fmt.Fprintf(out, "    diagnostics failed: %v\n", err)
		return
	}
	text := strings.TrimSpace(result.Stdout)
	if stderr := strings.TrimSpace(result.Stderr); stderr != "" {
		if text != "" {
			text += "\n"
		}
		text += "stderr:\n" + stderr
	}
	if text == "" {
		text = "(no output)"
	}
	fmt.Fprintln(out, text)
}

// provisionTask provisions one task on its host. beforeChange, when set, runs right before the provisioner applies a
// change to the host, and its error aborts the task; a task whose precheck finds nothing to change never calls it.
func provisionTask(ctx context.Context, task *orchestrator.Task, host inventory.Host, pool *ssh.Pool, manifest *inventory.Manifest, force, ignoreValidation bool, runtimeData map[string]any, manifestDir string, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, releaseRepos []string, beforeChange func() error) (*taskProvisionOutcome, error) {
	manifest, err := provisionTaskManifest(task, manifest)
	if err != nil {
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	prov, config, err := renderProvisionTask(task, pool, manifest, force, runtimeData, manifestDir, sharedEnv, clusterEnvs, releaseRepos)
	if err != nil {
		return nil, err
	}
	beforeState, probed := detectProvisionTaskState(ctx, prov, host, config)

	if err := deferStartForMissingExternalEnv(os.Stdout, task, &config, ignoreValidation); err != nil {
		return nil, err
	}

	provisionSkipped := false
	if !force && serviceExists(beforeState) {
		if provisionNeededWithoutPrecheck(beforeState, config.DeferStart) {
			fmt.Printf("  %s on %s is not running; skipping no-op precheck and provisioning to restore service state\n", task.Name, task.Host)
		} else {
			wouldChange, checkErr := provisionTaskPrecheck(ctx, os.Stdout, prov, task, host, config)
			if checkErr != nil {
				return nil, fmt.Errorf("%s precheck failed: %w (use --force to bypass the no-op precheck)", task.Name, checkErr)
			}
			provisionSkipped = !wouldChange
		}
	}

	if !provisionSkipped {
		if beforeChange != nil {
			if err := beforeChange(); err != nil {
				return nil, err
			}
		}
		if err := runProvisionWatchedPhase(ctx, provisionApplyStallWindow, "provision", func(phaseCtx context.Context) error {
			return prov.Provision(phaseCtx, host, config)
		}); err != nil {
			return nil, err
		}
	}

	// Skip validation for deferred services
	if config.DeferStart {
		fmt.Printf("  ⏸ %s deployed but not started.\n", task.Name)
		return &taskProvisionOutcome{
			config:      config,
			preexisting: serviceExists(beforeState),
			deferred:    true,
		}, nil
	}

	// The role's validation proves the service serves, changed or not. A step
	// that changed nothing reads a pass from the cluster survey when its stage
	// just asked it for this render (converge_survey.go); otherwise it runs.
	changed := !provisionSkipped
	if changed || !probed || !surveyValidated(ctx, prov, host, config) {
		if err := runProvisionPhase(ctx, provisionValidateTimeout, "validate", func(phaseCtx context.Context) error {
			return prov.Validate(phaseCtx, host, config)
		}); err != nil {
			if ignoreValidation {
				fmt.Printf("    Warning: validation failed (ignored due to --ignore-validation): %v\n", err)
			} else {
				return nil, fmt.Errorf("validation failed for %s: %w (use --ignore-validation to continue anyway)", task.Name, err)
			}
		}
		// The role's validation ran, so the state below is read again.
		probed = false
	}

	if task.Type == "metabase" {
		if err := convergeProvisionedMetabaseDatabase(ctx, os.Stdout, manifest, sharedEnv); err != nil {
			return nil, fmt.Errorf("%s: %w", task.Name, err)
		}
	}

	// Infrastructure tasks: run Initialize after Provision/Validate.
	if task.Phase == orchestrator.PhaseInfrastructure {
		if !deferInfrastructureInitialize(task.Type) {
			initSkipped := false
			if !force && infrastructureInitializePrecheckReliable(task.Type) {
				wouldInitChange, checkErr := provisionWouldChange(ctx, prov, host, config, []string{"init"})
				if checkErr != nil {
					return nil, fmt.Errorf("%s initialize precheck failed: %w (use --force to bypass the no-op precheck)", task.Name, checkErr)
				}
				if !wouldInitChange {
					initSkipped = true
					fmt.Printf("  %s on %s already matches desired init state; skipping initialize\n", task.Name, task.Host)
				}
			}
			if !initSkipped {
				changed = true
				if initErr := runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "initialize", func(phaseCtx context.Context) error {
					return prov.Initialize(phaseCtx, host, config)
				}); initErr != nil {
					return nil, fmt.Errorf("initialization failed for %s: %w", task.Name, initErr)
				}
			}
		}
	}

	// The state probed before an unchanged step is still its state.
	afterState := beforeState
	if changed || !probed {
		afterState = nil
		if err := runProvisionPhase(ctx, provisionDetectTimeout, "detect", func(phaseCtx context.Context) error {
			var detectErr error
			afterState, detectErr = provisioner.DetectWithConfig(phaseCtx, prov, host, config)
			return detectErr
		}); err != nil {
			afterState = nil
		}
	}

	return &taskProvisionOutcome{
		config:      config,
		preexisting: serviceExists(beforeState),
		running:     serviceRunning(afterState),
		changed:     changed,
	}, nil
}

// surveyValidated reports whether the cluster survey in ctx holds a pass of
// the role's validation for this render.
func surveyValidated(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) bool {
	survey := convergeSurveyFrom(ctx)
	return survey != nil && survey.validated(ctx, prov, host, config)
}

// provisionTaskManifest returns the manifest provisionTask renders task with:
// for a SQL node, the view of the deployment its host belongs to.
func provisionTaskManifest(task *orchestrator.Task, manifest *inventory.Manifest) (*inventory.Manifest, error) {
	if task.Type == "yugabyte" || task.Type == "postgres" {
		return manifest.SQLDeploymentForHost(task.Host)
	}
	return manifest, nil
}

// taskProvisioner resolves the provisioner for a task type; tests replace it to drive provisionTask without hosts.
var taskProvisioner = provisioner.GetProvisioner

// renderProvisionTask resolves a task's provisioner and the ServiceConfig it
// provisions with.
func renderProvisionTask(task *orchestrator.Task, pool *ssh.Pool, manifest *inventory.Manifest, force bool, runtimeData map[string]any, manifestDir string, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, releaseRepos []string) (provisioner.Provisioner, provisioner.ServiceConfig, error) {
	prov, err := taskProvisioner(task.Type, pool)
	if err != nil {
		return nil, provisioner.ServiceConfig{}, fmt.Errorf("failed to get provisioner: %w", err)
	}
	config, err := renderTaskConfig(task, manifest, force, runtimeData, manifestDir, sharedEnv, clusterEnvs, releaseRepos)
	if err != nil {
		return nil, provisioner.ServiceConfig{}, err
	}
	return prov, config, nil
}

// renderTaskConfig is the one ServiceConfig render for a planner task, shared
// by provision, upgrade, release apply and its host convergence: the task
// config, the env schema contract, and, for an infrastructure task, the
// shared database credentials its role applies.
func renderTaskConfig(task *orchestrator.Task, manifest *inventory.Manifest, force bool, runtimeData map[string]any, manifestDir string, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, releaseRepos []string) (provisioner.ServiceConfig, error) {
	config, err := buildTaskConfig(task, manifest, runtimeData, force, manifestDir, sharedEnv, clusterEnvs, releaseRepos)
	if err != nil {
		return provisioner.ServiceConfig{}, err
	}
	if contractErr := validateTaskServiceEnvContract(manifest, task, config); contractErr != nil {
		return provisioner.ServiceConfig{}, contractErr
	}

	// Infrastructure roles need shared credentials during the initial
	// Provision/Validate run as well, not only during Initialize. ClickHouse in
	// particular applies auth in its configure path and then reuses the same
	// credentials for init-time database creation.
	if task.Phase == orchestrator.PhaseInfrastructure {
		infraCreds := extractInfraCredentials(sharedEnv)
		for k, v := range infraCreds {
			if config.Metadata == nil {
				config.Metadata = make(map[string]any)
			}
			config.Metadata[k] = v
		}
	}
	if err := validateInfrastructureRuntimeRoleConfig(task.Type, config); err != nil {
		return provisioner.ServiceConfig{}, err
	}
	return config, nil
}

// detectProvisionTaskState reports the task's installed state, from the
// cluster survey in ctx when that still holds. A failed probe reads as
// installed and running, so the no-op precheck decides instead of a blind
// first install; probed is false then.
func detectProvisionTaskState(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) (state *detect.ServiceState, probed bool) {
	if survey := convergeSurveyFrom(ctx); survey != nil {
		if surveyed, ok := survey.state(ctx, prov, host, config); ok {
			return surveyed, true
		}
	}
	state, err := probeProvisionTaskState(ctx, prov, host, config)
	if err != nil {
		return &detect.ServiceState{Exists: true, Running: true}, false
	}
	return state, true
}

// probeProvisionTaskState probes the task's installed state on the host.
func probeProvisionTaskState(ctx context.Context, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig) (*detect.ServiceState, error) {
	var state *detect.ServiceState
	if phaseErr := runProvisionPhase(ctx, provisionDetectTimeout, "detect", func(phaseCtx context.Context) error {
		var detectErr error
		state, detectErr = provisioner.DetectWithConfig(phaseCtx, prov, host, config)
		return detectErr
	}); phaseErr != nil {
		return nil, phaseErr
	}
	return state, nil
}

// missingRequiredExternalEnv returns the operator-supplied env vars serviceType
// declares required that are absent or empty in the rendered env. Provision,
// upgrade, and the release preflight all gate on this one check.
func missingRequiredExternalEnv(serviceType string, env map[string]string) []servicedefs.RequiredEnvVar {
	var missing []servicedefs.RequiredEnvVar
	for _, req := range servicedefs.RequiredExternalEnv(serviceType) {
		if serviceType == "alertmanager" && !alertmanagerExternalNotificationsEnabled(env) && req.Key != "LOOKOUT_ALERTMANAGER_TOKEN" {
			continue
		}
		if strings.TrimSpace(env[req.Key]) == "" {
			missing = append(missing, req)
		}
	}
	return missing
}

func alertmanagerExternalNotificationsEnabled(env map[string]string) bool {
	raw := strings.TrimSpace(env["ALERTMANAGER_EXTERNAL_NOTIFICATIONS_ENABLED"])
	if raw == "" {
		return true
	}
	enabled, err := strconv.ParseBool(raw)
	return err != nil || enabled
}

// deferStartForMissingExternalEnv handles a task whose rendered env lacks
// operator inputs from servicedefs.RequiredExternalEnv. Those keys are left
// out of the schema contract so a service that needs them can be installed
// before they exist. Without ignoreValidation it refuses and names the keys.
// With ignoreValidation it sets config.DeferStart, so the service installs
// without starting, and prints the keys and the command that starts it once
// they are set.
func deferStartForMissingExternalEnv(out io.Writer, task *orchestrator.Task, config *provisioner.ServiceConfig, ignoreValidation bool) error {
	missing := missingRequiredExternalEnv(task.Type, config.EnvVars)
	if len(missing) == 0 {
		return nil
	}
	keys := make([]string, 0, len(missing))
	fmt.Fprintf(out, "  %s: missing operator config:\n", task.Name)
	for _, mk := range missing {
		keys = append(keys, mk.Key)
		fmt.Fprintf(out, "      %s — %s\n", mk.Key, mk.SetupGuide)
	}
	if !ignoreValidation {
		return fmt.Errorf("%s requires %s — provide them in shared env files or a per-service env_file, or use --ignore-validation to deploy without starting", task.Name, strings.Join(keys, ", "))
	}
	config.DeferStart = true
	fmt.Fprintf(out, "  ⏸ %s: deploying without starting (--ignore-validation). Add %s to the shared env files or the service env_file, then start it with: %s\n",
		task.Name, strings.Join(keys, ", "), provisionStartCommand(task))
	return nil
}

// provisionStartCommand is the command that re-renders a deferred task's env
// and starts it: provision sees the installed-but-stopped service and
// provisions it again.
func provisionStartCommand(task *orchestrator.Task) string {
	switch task.Phase {
	case orchestrator.PhaseApplications, orchestrator.PhaseInterfaces:
		return "frameworks cluster provision --only " + string(task.Phase)
	default:
		return "frameworks cluster provision"
	}
}

func validateInfrastructureRuntimeRoleConfig(taskType string, config provisioner.ServiceConfig) error {
	if taskType != "postgres" && taskType != "yugabyte" {
		return nil
	}
	databases, ok := config.Metadata["databases"].([]map[string]string)
	if !ok || len(databases) == 0 {
		return nil
	}
	ownerPassword := ""
	if value, ok := config.Metadata["postgres_password"].(string); ok {
		ownerPassword = value
	}
	runtimePassword := ""
	if value, ok := config.Metadata["postgres_runtime_password"].(string); ok {
		runtimePassword = value
	}
	if err := provisioner.ValidateRuntimeRoleMetadata(databases, ownerPassword, runtimePassword); err != nil {
		return fmt.Errorf("%s preflight: %w", taskType, err)
	}
	return nil
}

func deferInfrastructureInitialize(taskType string) bool {
	switch taskType {
	case "yugabyte", "kafka", "kafka-controller", "kafka-mirrormaker":
		return true
	default:
		return false
	}
}

// PostgreSQL's init tasks intentionally do not mutate roles or databases in
// Ansible check mode. A check-only run therefore cannot distinguish a fully
// initialized instance from a fresh server and would incorrectly skip the real
// Initialize call. The PostgreSQL modules are idempotent, so always run init
// for both primary and named standalone instances.
func infrastructureInitializePrecheckReliable(taskType string) bool {
	return taskType != "postgres"
}

func automaticRollbackAllowed(task *orchestrator.Task) bool {
	if task == nil {
		return false
	}
	if allowed, ok := task.Metadata["rollback_safe"].(bool); ok {
		return allowed
	}
	return false
}

// publicServiceType is shared with cli/pkg/clusterderive so the post-Ansible
// chain and the bootstrap-desired-state renderer agree on the public service
// surface.
var publicServiceType = clusterderive.PublicServiceType

func serviceRegistrationMetadata(name, hostName, clusterID string, manifest *inventory.Manifest, runtimeData map[string]any, manifestDir string, sharedEnv map[string]string, releaseRepos []string) (map[string]string, error) {
	if name != "livepeer-gateway" {
		return nil, nil
	}

	task := &orchestrator.Task{
		Name:      name,
		Type:      name,
		ServiceID: name,
		Host:      hostName,
		ClusterID: clusterID,
		Phase:     orchestrator.PhaseApplications,
	}

	config, err := buildTaskConfig(task, manifest, runtimeData, false, manifestDir, sharedEnv, nil, releaseRepos)
	if err != nil {
		return nil, err
	}

	metadata := map[string]string{
		servicedefs.LivepeerGatewayMetadataPublicPort:   "443",
		servicedefs.LivepeerGatewayMetadataPublicScheme: "https",
	}
	if walletAddr := firstNonEmptyEnv(config.EnvVars, "eth_acct_addr", "LIVEPEER_ETH_ACCT_ADDR"); walletAddr != "" {
		metadata[servicedefs.LivepeerGatewayMetadataWalletAddress] = walletAddr
	}

	return metadata, nil
}

// dockerBridgeTrustCIDRs covers the common 172.x portion of Docker's built-in
// IPv4 address pools. Docker allocates a host-specific subnet at runtime; the
// manifest does not contain the resulting gateway address.
// This is therefore a coarse proxy-attribution default, not proof that every
// address in the range is local. Operators whose backend listener is reachable
// from another 172.16/12 network should override it with the actual bridge
// gateway address.
const dockerBridgeTrustCIDRs = "172.16.0.0/12"

const loopbackTrustCIDRs = "127.0.0.1/32,::1/128"

// localProxyTrustCIDRs returns the peer addresses a co-located reverse proxy
// can reach a service from, given how the service is deployed.
func localProxyTrustCIDRs(deployMode string) string {
	if strings.TrimSpace(deployMode) == "docker" {
		// Container-to-container, or container-to-host via the gateway alias.
		return loopbackTrustCIDRs + "," + dockerBridgeTrustCIDRs
	}
	return loopbackTrustCIDRs
}

// buildServiceEnvVars generates merged environment variables for a service.
// Merge order (later wins): auto-generated → shared env_files → cluster
// env_files (matched by task.ClusterID) → per-service env_file → inline config.
func buildServiceEnvVars(task *orchestrator.Task, manifest *inventory.Manifest, runtimeData map[string]any, perServiceEnvFile string, manifestDir string, sharedEnv map[string]string, clusterEnvs map[string]map[string]string, deployMode string) (map[string]string, error) {
	if manifest.Infrastructure.Postgres != nil || len(manifest.Infrastructure.DatabaseDeployments) > 0 {
		name := manifest.ServiceDatabaseDeployment(task.ServiceID)
		view, err := manifest.WithDatabaseDeployment(name)
		if err != nil && name != inventory.PrimaryDatabaseDeployment {
			return nil, err
		}
		if err == nil {
			manifest = view
		}
	}
	env := make(map[string]string)

	// Which peer may be believed when it sets X-Forwarded-For. This exists to
	// stop a *remote* caller forging the header to escape per-IP rate limiting
	// and choose its own geo-routing location; it is not a defence against a
	// compromised host, where the service is lost regardless.
	//
	// Native mode can name loopback exactly. Docker mode cannot know the
	// dynamically allocated bridge gateway from the manifest, so it uses the
	// documented coarse pool above; operator configuration still wins later in
	// the merge. The mesh range is deliberately absent.
	env["TRUSTED_PROXY_CIDRS"] = localProxyTrustCIDRs(deployMode)

	// 1. Auto-generated infrastructure env vars
	if pg := manifest.Infrastructure.Postgres; pg != nil && pg.Enabled {
		port := pg.EffectivePort()
		var pgHost string
		if pg.IsYugabyte() && len(pg.Nodes) > 0 {
			// Use first node for DATABASE_HOST (services need a single endpoint)
			pgHost = manifestMeshHostname(manifest, pg.Nodes[0].Host)
		} else {
			pgHost = manifestMeshHostname(manifest, pg.Host)
		}
		if pgHost != "" {
			env["DATABASE_HOST"] = pgHost
			env["DATABASE_PORT"] = strconv.Itoa(port)
		}
		for _, inst := range pg.Instances {
			instHost := manifestMeshHostname(manifest, inst.Host)
			if instHost == "" {
				continue
			}
			if strings.TrimSpace(inst.Host) == strings.TrimSpace(task.Host) {
				instHost = "127.0.0.1"
			}
			instPort := postgresInstancePort(&inst)
			prefix := fmt.Sprintf("POSTGRES_%s", envNameToken(inst.Name))
			env[prefix+"_HOST"] = instHost
			env[prefix+"_PORT"] = strconv.Itoa(instPort)
			env[prefix+"_ADDR"] = fmt.Sprintf("%s:%d", instHost, instPort)
			if inst.Password != "" {
				env[prefix+"_PASSWORD"] = inst.Password
			} else if password := strings.TrimSpace(sharedEnv[prefix+"_PASSWORD"]); password != "" {
				env[prefix+"_PASSWORD"] = password
			} else if password := strings.TrimSpace(sharedEnv["DATABASE_PASSWORD"]); password != "" {
				env[prefix+"_PASSWORD"] = password
			}
		}
	}

	if kafka := manifest.Infrastructure.Kafka; kafka != nil && kafka.Enabled {
		if err := validateAggregatorPinnedPlacement(manifest, task); err != nil {
			return nil, err
		}
		kc := kafkaClusterForServiceTask(manifest, task)
		var brokers []string
		for _, b := range kc.Brokers {
			brokerHost := manifestMeshHostname(manifest, b.Host)
			if brokerHost != "" {
				port := b.Port
				if port == 0 {
					port = servicedefs.KafkaBrokerPort
				}
				brokers = append(brokers, fmt.Sprintf("%s:%d", brokerHost, port))
			}
		}
		if len(brokers) > 0 {
			env["KAFKA_BROKERS"] = strings.Join(brokers, ",")
		}
		if kc.ClusterID != "" {
			env["KAFKA_CLUSTER_ID"] = kc.ClusterID
		}
		auth, err := kafkaClientAuthEnv(task.Type, kc, runtimeData, sharedEnv)
		if err != nil {
			return nil, fmt.Errorf("kafka client %s: %w", task.Name, err)
		}
		if len(auth) > 0 {
			env["KAFKA_BROKERS"] = kafkaSASLBootstrap(env["KAFKA_BROKERS"])
			maps.Copy(env, auth)
		}
	}

	if ch := manifest.Infrastructure.ClickHouse; ch != nil && ch.Enabled {
		if addr := buildClickHouseAddr(manifest, ch, task.ServiceID); addr != "" {
			env["CLICKHOUSE_ADDR"] = addr
			env["CLICKHOUSE_PORT"] = strconv.Itoa(ch.EffectivePort())
			env["CLICKHOUSE_DB"] = "periscope"
			env["CLICKHOUSE_USER"] = "frameworks"
			if len(ch.Databases) > 0 {
				env["CLICKHOUSE_DB"] = ch.Databases[0]
			}
		}
	}

	if redis := manifest.Infrastructure.Redis; redis != nil && redis.Enabled {
		// Per-instance Cluster scoping: an instance with Cluster set is only
		// visible under its Name to tasks whose ClusterID matches. Cluster-
		// scoped wins over cluster-empty when both exist with the same Name.
		// Without this, a single named "foghorn" instance would forcibly route
		// every regional Foghorn at one Redis (transatlantic for the wrong cell).
		selected := map[string]inventory.RedisInstance{}
		for _, inst := range redis.Instances {
			matchesCluster := inst.Cluster == "" || inst.Cluster == task.ClusterID
			if !matchesCluster {
				continue
			}
			key := strings.ToUpper(inst.Name)
			cur, ok := selected[key]
			if !ok {
				selected[key] = inst
				continue
			}
			if cur.Cluster == "" && inst.Cluster != "" {
				selected[key] = inst
			}
		}
		for _, inst := range selected {
			rHost := manifestMeshHostname(manifest, inst.Host)
			if rHost == "" {
				continue
			}
			port := inst.Port
			if port == 0 {
				port = servicedefs.RedisPort
			}
			if strings.TrimSpace(inst.Host) == strings.TrimSpace(task.Host) {
				rHost = "127.0.0.1"
				if task.ServiceID == "chatwoot" {
					if host, ok := manifest.GetHost(inst.Host); ok && strings.TrimSpace(host.WireguardIP) != "" {
						rHost = strings.TrimSpace(host.WireguardIP)
					}
				}
			}
			prefix := fmt.Sprintf("REDIS_%s", strings.ToUpper(inst.Name))
			env[prefix+"_ADDR"] = fmt.Sprintf("%s:%d", rHost, port)
			if inst.Password != "" {
				password, err := inventory.ResolveSharedEnvPlaceholder(inst.Password, sharedEnv)
				if err != nil {
					return nil, fmt.Errorf("redis %s password: %w", inst.Name, err)
				}
				env[prefix+"_PASSWORD"] = password
			} else if password := strings.TrimSpace(sharedEnv[prefix+"_PASSWORD"]); password != "" {
				env[prefix+"_PASSWORD"] = password
			}
			// Sentinel mode: surface the quorum addrs and master name so the
			// consumer dials through go-redis' Sentinel client (HA with
			// automatic failover on primary loss). Foghorn picks this up via
			// REDIS_MODE/REDIS_ADDRS/REDIS_MASTER_NAME in its config.Load.
			if strings.EqualFold(inst.Mode, "sentinel") && len(inst.Sentinels) > 0 {
				sentinelAddrs := make([]string, 0, len(inst.Sentinels))
				for _, sn := range inst.Sentinels {
					sp := sn.Port
					if sp == 0 {
						sp = servicedefs.RedisSentinelPort
					}
					sh := manifestMeshHostname(manifest, sn.Host)
					if sh == "" {
						continue
					}
					sentinelAddrs = append(sentinelAddrs, fmt.Sprintf("%s:%d", sh, sp))
				}
				if len(sentinelAddrs) > 0 {
					master := strings.TrimSpace(inst.MasterName)
					if master == "" {
						master = inst.Name
					}
					env[prefix+"_SENTINEL_ADDRS"] = strings.Join(sentinelAddrs, ",")
					env[prefix+"_MASTER_NAME"] = master
				}
			}
		}
	}

	// Backend dependencies use mesh-reachable DNS names (resolved by Privateer after mesh is up).
	// Public/external access is handled separately by service registration and edge provisioning.
	for _, grpc := range servicedefs.GRPCServices() {
		_, svc, ok := serviceConfigForDependency(manifest.Services, grpc.ServiceID, task.ClusterID, task.Host)
		if !ok || !svc.Enabled {
			continue
		}
		port := grpc.Port
		if svc.GRPCPort != 0 {
			port = svc.GRPCPort
		}
		alias := grpc.ServiceID
		if topology.ServiceDependencyScope(task.Type, grpc.ServiceID, grpc.EnvKey) == topology.DNSScopeAggregatorRegion {
			if regional := aggregatorRegionAlias(manifest, grpc.ServiceID); regional != "" {
				alias = regional
			}
		}
		env[grpc.EnvKey] = fmt.Sprintf("%s.internal:%d", alias, port)
	}

	// Per-binary env injection. Keys off task.Type (the deploy slug) so
	// multiple manifest entries that deploy the same binary against
	// different clusters (e.g. foghorn-eu + foghorn-us both deploy foghorn)
	// share the same env wiring.
	baseName := task.Type
	// Chandler no longer calls Foghorn: it serves thumbnails from a DETERMINISTIC static key, so it needs no
	// FOGHORN_INTERNAL_URL (docs/architecture/thumbnails.md).
	if baseName == "foghorn" {
		// The public HTTP and internal gRPC listeners bind BIND_ADDRS: the
		// local proxy fronts playback, and mesh peers dial the rest. The
		// external gRPC listener stays on every interface for edges.
		env["FOGHORN_INTERNAL_HTTP_BIND_ADDR"] = "127.0.0.1"
		env["GRPC_METADATA_POLICY"] = "deny"
		env["FOGHORN_INTERNAL_HTTP_PORT"] = strconv.Itoa(servicedefs.FoghornInternalHTTPPort)
		internalPort := servicedefs.FoghornInternalGRPCPort
		env["FOGHORN_INTERNAL_GRPC_BIND_ADDR"] = fmt.Sprintf(":%d", internalPort)
		env["FOGHORN_INTERNAL_GRPC_PORT"] = strconv.Itoa(internalPort)
		env["FOGHORN_EXTERNAL_GRPC_BIND_ADDR"] = fmt.Sprintf(":%d", servicedefs.FoghornExternalGRPCPort)
		if relayHost := manifestMeshHostname(manifest, task.Host); relayHost != "" {
			env["FOGHORN_RELAY_ADVERTISE_ADDR"] = fmt.Sprintf("%s:%d", relayHost, internalPort)
		}
		if chandlerSvc, ok := chandlerForCluster(manifest, task.ClusterID); ok {
			env["CHANDLER_INTERNAL_URL"] = strings.Join(chandlerInternalURLs(manifest, chandlerSvc), ",")
		}
		// Wire Redis for HA state sync. Sentinel mode (REDIS_FOGHORN_SENTINEL_ADDRS
		// set) takes precedence: the Foghorn binary's pkgredis.Config picks up
		// REDIS_MODE/REDIS_ADDRS/REDIS_MASTER_NAME and dials through the Sentinel
		// quorum with automatic failover. Otherwise we keep REDIS_URL for the
		// single-node path.
		if sentinels := env["REDIS_FOGHORN_SENTINEL_ADDRS"]; sentinels != "" {
			env["REDIS_MODE"] = "sentinel"
			env["REDIS_ADDRS"] = sentinels
			if master := env["REDIS_FOGHORN_MASTER_NAME"]; master != "" {
				env["REDIS_MASTER_NAME"] = master
			}
			if pw := env["REDIS_FOGHORN_PASSWORD"]; pw != "" {
				env["REDIS_PASSWORD"] = pw
				env["REDIS_SENTINEL_PASSWORD"] = pw
			}
		} else if addr := env["REDIS_FOGHORN_ADDR"]; addr != "" {
			env["REDIS_URL"] = redisURLWithOptionalPassword(addr, env["REDIS_FOGHORN_PASSWORD"])
		}
		// Instance ID for HA state sync — stable across restarts
		if env["FOGHORN_INSTANCE_ID"] == "" {
			if task.Host != "" {
				env["FOGHORN_INSTANCE_ID"] = fmt.Sprintf("foghorn-%s", task.Host)
			} else {
				env["FOGHORN_INSTANCE_ID"] = "foghorn-1"
			}
		}
		// Default storage base must match the edge role's native
		// HELMSMAN_STORAGE_LOCAL_PATH so Foghorn-issued DVR work never falls
		// back to MistServer's historical /data path.
		if env["FOGHORN_DEFAULT_STORAGE_BASE"] == "" {
			env["FOGHORN_DEFAULT_STORAGE_BASE"] = edgeNativeStorageDir
		}
	}
	if baseName == "navigator" {
		env["NAVIGATOR_PORT"] = strconv.Itoa(defaultPort("navigator"))
		env["NAVIGATOR_GRPC_PORT"] = strconv.Itoa(defaultGRPCPort("navigator"))
	}
	if baseName == "lookout" {
		env["LOOKOUT_PORT"] = strconv.Itoa(defaultPort("lookout"))
		env["LOOKOUT_GRPC_PORT"] = strconv.Itoa(defaultGRPCPort("lookout"))
	}
	if baseName == "bosun" {
		env["BOSUN_PORT"] = strconv.Itoa(defaultPort("bosun"))
		env["BOSUN_GRPC_PORT"] = strconv.Itoa(defaultGRPCPort("bosun"))
	}
	if baseName == "network-observer" {
		port := defaultPort(baseName)
		if _, svc, ok := serviceConfigForTask(manifest.Services, task); ok {
			resolved, err := resolvePort(task.ServiceID, svc)
			if err != nil {
				return nil, err
			}
			port = resolved
		}
		env["NETWORK_OBSERVER_PORT"] = strconv.Itoa(port)
	}
	if baseName == "bridge" {
		if skipper, ok := manifest.Services["skipper"]; ok && skipper.Enabled {
			port := skipper.Port
			if port == 0 {
				port = defaultPort("skipper")
			}
			env["SKIPPER_SPOKE_URL"] = fmt.Sprintf("http://skipper.internal:%d/mcp/spoke", port)
		}
		// Bridge subscribes to its own region's Signalman through mesh DNS. Each
		// regional Signalman consumes every other region's mirrored realtime
		// topics, so the local replicas carry the complete event set.
		if signalmanSvc, ok := manifest.Services["signalman"]; ok && signalmanSvc.Enabled {
			if env["SIGNALMAN_GRPC_ADDR"] == "" {
				port := signalmanSvc.GRPCPort
				if port == 0 {
					port = defaultGRPCPort("signalman")
				}
				env["SIGNALMAN_GRPC_ADDR"] = fmt.Sprintf("signalman.internal:%d", port)
			}
		}
	}
	if baseName == "skipper" {
		if manifestServiceEnabledForDeploy(manifest, "bridge") {
			urls := gatewayMCPURLs(manifest, task)
			if len(urls) == 0 {
				bridge := manifest.Services["bridge"]
				port := bridge.Port
				if port == 0 {
					port = defaultPort("bridge")
				}
				urls = []string{fmt.Sprintf("http://bridge.internal:%d/mcp", port)}
			}
			env["GATEWAY_MCP_URL"] = urls[0]
			env["GATEWAY_MCP_URLS"] = strings.Join(urls, ",")
		}
	}

	// Privateer reaches Navigator over the mesh for both internal mTLS and
	// public ingress TLS bundle sync. Default the address to navigator's mesh
	// hostname so the agent can run cert sync without operators having to
	// hand-set NAVIGATOR_GRPC_ADDR in env files. An explicit override still
	// wins because shared/per-service env files merge in later.
	if baseName == "privateer" {
		if navSvc, ok := manifest.Services["navigator"]; ok && navSvc.Enabled {
			if navHost := manifestMeshHostname(manifest, navSvc.Host); navHost != "" && env["NAVIGATOR_GRPC_ADDR"] == "" {
				env["NAVIGATOR_GRPC_ADDR"] = fmt.Sprintf("%s:%d", navHost, defaultGRPCPort("navigator"))
			}
		}
	}

	// Listmonk URL — self-hosted, address from manifest
	if listmonk, ok := manifest.Services["listmonk"]; ok && listmonk.Enabled {
		lmHost := listmonk.Host
		if lmHost == "" && len(listmonk.Hosts) > 0 {
			lmHost = listmonk.Hosts[0]
		}
		if lmInternalHost := manifestMeshHostname(manifest, lmHost); lmInternalHost != "" {
			lmPort := listmonk.Port
			if lmPort == 0 {
				lmPort = provisioner.ServicePorts["listmonk"]
			}
			env["LISTMONK_URL"] = fmt.Sprintf("http://%s:%d", lmInternalHost, lmPort)
		}
	}

	// Chatwoot host/port for deckhand — self-hosted, address from manifest
	if chatwoot, ok := manifest.Services["chatwoot"]; ok && chatwoot.Enabled {
		cwHost := chatwoot.Host
		if cwHost == "" && len(chatwoot.Hosts) > 0 {
			cwHost = chatwoot.Hosts[0]
		}
		if cwInternalHost := manifestMeshHostname(manifest, cwHost); cwInternalHost != "" {
			cwPort := chatwoot.Port
			if cwPort == 0 {
				cwPort = provisioner.ServicePorts["chatwoot"]
			}
			env["CHATWOOT_HOST"] = cwInternalHost
			env["CHATWOOT_PORT"] = strconv.Itoa(cwPort)
		}
	}

	// Ingest, Signalman, Bosun, and the network observer consume source-prefixed topic
	// copies MirrorMaker2 writes into the Kafka cluster they bind, so the
	// prefixes are the sources of the links into that cluster.
	if (baseName == "periscope-ingest" || baseName == "signalman" || baseName == "bosun" || baseName == "network-observer") && env["MIRROR_REGION_PREFIXES"] == "" {
		bound := kafkaClusterForServiceTask(manifest, task)
		if prefixes := mirroredSourceAliases(manifest, kafkaClusterAlias(manifest, bound)); len(prefixes) > 0 {
			env["MIRROR_REGION_PREFIXES"] = strings.Join(prefixes, ",")
		}
	}

	if topology.UsesSessionRevocationProjection(baseName) {
		env["AUTH_REVOCATION_KAFKA_BROKERS"] = env["KAFKA_BROKERS"]
		bound := kafkaClusterForServiceTask(manifest, task)
		env["AUTH_REVOCATION_MIRROR_REGION_PREFIXES"] = strings.Join(mirroredSourceAliases(manifest, kafkaClusterAlias(manifest, bound)), ",")
	}

	// Signalman is a broadcast consumer: N replicas per region, each receiving
	// every event. The provisioner owns the per-instance identity. Group is
	// keyed by host so a fresh replica gets a fresh group. reset=latest
	// prevents backlog replay to currently connected clients.
	if baseName == "signalman" && task.Host != "" {
		instance := "signalman-" + task.Host
		if env["KAFKA_GROUP_ID"] == "" {
			env["KAFKA_GROUP_ID"] = instance
		}
		if env["KAFKA_CLIENT_ID"] == "" {
			env["KAFKA_CLIENT_ID"] = instance
		}
		if env["KAFKA_CONSUME_RESET_OFFSET"] == "" {
			env["KAFKA_CONSUME_RESET_OFFSET"] = "latest"
		}
	}

	// Cluster and node identity
	if task.ClusterID != "" {
		env["CLUSTER_ID"] = task.ClusterID
	}
	if task.Host != "" {
		env["NODE_ID"] = task.Host
	}
	if region := manifestTaskRegion(manifest, task); region != "" && env["REGION"] == "" {
		env["REGION"] = region
	}
	if _, ok := manifest.Services["navigator"]; ok {
		env["GRPC_TLS_CA_PATH"] = "/etc/frameworks/pki/ca.crt"
	}
	if leafServiceName := internalGRPCLeafServiceName(task); leafServiceName != "" {
		env["GRPC_TLS_CERT_PATH"] = fmt.Sprintf("/etc/frameworks/pki/services/%s/tls.crt", leafServiceName)
		env["GRPC_TLS_KEY_PATH"] = fmt.Sprintf("/etc/frameworks/pki/services/%s/tls.key", leafServiceName)
	}

	// Service token
	if token, ok := runtimeData["service_token"].(string); ok && token != "" {
		env["SERVICE_TOKEN"] = token
	}

	// Enrollment token — per-cluster only
	if tokens, ok := runtimeData["enrollment_tokens"].(map[string]string); ok && task.ClusterID != "" {
		if token, ok := tokens[task.ClusterID]; ok {
			env["ENROLLMENT_TOKEN"] = token
		}
	}

	// One manifest switch opens every webhook dialer to private receivers, so
	// Bosun and both halves of playback-auth webhooks agree. Later layers
	// (env files, service config) still override it.
	if manifest.WebhooksAllowPrivateDestinations() {
		switch task.Type {
		case "bosun":
			env["BOSUN_ALLOW_PRIVATE_DESTINATIONS"] = "true"
		case "commodore", "foghorn":
			env["PLAYBACK_WEBHOOK_ALLOW_PRIVATE_DESTINATIONS"] = "true"
		}
	}

	// 2. Shared env (preloaded once per provision run from manifest env_files)
	for k, v := range sharedEnv {
		env[k] = v
	}
	removeBootstrapOnlyEnv(env)

	// 3. Cluster env_files (preloaded per cluster from ClusterConfig.EnvFiles).
	// Keyed by task.ClusterID so each (service, cluster) replica picks up only
	// its own cluster's env. Cluster env wins over shared so region-specific
	// values like STORAGE_S3_* can override platform defaults.
	if task.ClusterID != "" {
		if clusterEnv, ok := clusterEnvs[task.ClusterID]; ok {
			maps.Copy(env, clusterEnv)
		}
	}
	removeInfraOnlyEnv(env)

	// 4. Per-service env_file override
	if perServiceEnvFile != "" {
		if manifestDir != "" && filepath.IsAbs(perServiceEnvFile) {
			return nil, fmt.Errorf("service env_file: absolute path %q is not allowed — use a relative path from the manifest directory", perServiceEnvFile)
		}
		envPath := perServiceEnvFile
		if manifestDir != "" {
			envPath = filepath.Join(manifestDir, envPath)
		}
		if err := loadEnvFile(envPath, env); err != nil {
			return nil, fmt.Errorf("service env_file: %w", err)
		}
	}

	// 4. Inline config map from manifest service definition
	if _, svc, ok := serviceConfigForTask(manifest.Services, task); ok {
		for k, v := range svc.Config {
			env[k] = v
		}
	}
	if _, iface, ok := serviceConfigForTask(manifest.Interfaces, task); ok {
		for k, v := range iface.Config {
			env[k] = v
		}
	}
	if _, obs, ok := serviceConfigForTask(manifest.Observability, task); ok {
		for k, v := range obs.Config {
			env[k] = v
		}
	}
	// The system tenant is a Quartermaster-owned alias mapping, not a fixed
	// production UUID. Its resolved value overrides static env layers so a
	// control-plane reconciliation followed by service convergence cannot leave
	// services authenticating as an obsolete tenant.
	if id, ok := runtimeData["system_tenant_id"].(string); ok && strings.TrimSpace(id) != "" {
		env["SYSTEM_TENANT_ID"] = strings.TrimSpace(id)
	}
	if baseName == "network-observer" {
		if env["NETWORK_OBSERVER_TENANT_ID"] == "" {
			env["NETWORK_OBSERVER_TENANT_ID"] = env["SYSTEM_TENANT_ID"]
		}
		if env["NETWORK_OBSERVER_CLUSTER_ID"] == "" {
			env["NETWORK_OBSERVER_CLUSTER_ID"] = task.ClusterID
		}
		setEnvIfEmpty(env, "LIVEPEER_ETH_RPC_URL", "ARBITRUM_RPC_ENDPOINT")
		if err := renderNetworkObserverEnv(manifest, env); err != nil {
			return nil, err
		}
	}
	if baseName == "bridge" {
		if err := renderBridgeNetworkObservationEnv(manifest, env); err != nil {
			return nil, err
		}
	}
	if baseName == "commodore" && strings.TrimSpace(env["NETWORK_OBSERVER_URL"]) == "" {
		if name, observer, ok := declaredNetworkObserver(manifest); ok {
			// Only account erasures use it, and they report an observer that
			// Commodore has no address of.
			if observerURL, err := networkObserverMeshURL(manifest, name, observer); err == nil {
				env["NETWORK_OBSERVER_URL"] = observerURL
			}
		}
	}
	if baseName == "foghorn" || baseName == "vmauth" {
		if edgeTelemetryJWTRequired(manifest) || edgeTelemetryJWTMaterialPresent(runtimeData, env) {
			if err := ensureEdgeTelemetryJWTKeypair(runtimeData, env); err != nil {
				return nil, err
			}
		}
		if env["EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64"] == "" {
			if value, ok := runtimeData["edge_telemetry_jwt_private_key_pem_b64"].(string); ok {
				env["EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64"] = value
			}
		}
		if env["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"] == "" {
			if value, ok := runtimeData["edge_telemetry_jwt_public_key_pem_b64"].(string); ok {
				env["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"] = value
			}
		}
	}
	if baseName == "vmauth" && env["VMAUTH_UPSTREAM_WRITE_URL"] == "" {
		if url := defaultVictoriaMetricsWriteURL(manifest); url != "" {
			env["VMAUTH_UPSTREAM_WRITE_URL"] = url
		}
	}
	if vmObs, ok := manifest.Observability["victoriametrics"]; ok {
		if env["VM_HTTP_AUTH_USERNAME"] == "" {
			env["VM_HTTP_AUTH_USERNAME"] = vmObs.Config["VM_HTTP_AUTH_USERNAME"]
		}
		if env["VM_HTTP_AUTH_PASSWORD"] == "" {
			env["VM_HTTP_AUTH_PASSWORD"] = vmObs.Config["VM_HTTP_AUTH_PASSWORD"]
		}
	}

	if manifest.GeoIP != nil && manifest.GeoIP.Enabled {
		geoIPServices, err := geoIPTargetServiceNames(manifest, effectiveGeoIPServices(manifest, nil))
		if err != nil {
			return nil, err
		}
		if slices.Contains(geoIPServices, task.ServiceID) {
			if env["GEOIP_MMDB_PATH"] == "" {
				env["GEOIP_MMDB_PATH"] = effectiveGeoIPRemotePath(manifest, "")
			}
		}
	}

	// FrameWorks gateway telemetry context. The Livepeer gateway emits per-orch
	// discovery, state, and outcome events to Decklog (SendGatewayTelemetry RPC).
	// All events stamp cluster_owner_tenant_id from gitops; per-session events
	// also carry the stream's tenant via the extended Foghorn auth response.
	// See docs/architecture/orchestrator-visibility.md.
	if baseName == "livepeer-gateway" {
		if env["FRAMEWORKS_CLUSTER_ID"] == "" && task.ClusterID != "" {
			env["FRAMEWORKS_CLUSTER_ID"] = task.ClusterID
		}
		if env["FRAMEWORKS_GATEWAY_ID"] == "" && task.Host != "" {
			env["FRAMEWORKS_GATEWAY_ID"] = task.Host
		}
		if env["FRAMEWORKS_GATEWAY_REGION"] == "" {
			if region := manifestTaskRegion(manifest, task); region != "" {
				env["FRAMEWORKS_GATEWAY_REGION"] = region
			}
		}
		// Cluster owner tenant: resolved per-alias by the bootstrap step into
		// runtimeData["owner_tenant_ids_by_alias"]. Covers platform-official
		// clusters (alias "frameworks" → system tenant UUID) AND non-platform
		// clusters (private/customer/marketplace) so their gateway telemetry
		// attributes correctly. Empty alias is treated as "frameworks".
		if env["FRAMEWORKS_CLUSTER_OWNER_TENANT_ID"] == "" {
			ownerAlias := "frameworks"
			if cluster, ok := manifest.Clusters[task.ClusterID]; ok && strings.TrimSpace(cluster.OwnerTenant) != "" {
				ownerAlias = strings.TrimSpace(cluster.OwnerTenant)
			}
			if ownerMap, ok := runtimeData["owner_tenant_ids_by_alias"].(map[string]string); ok {
				if id, ok := ownerMap[ownerAlias]; ok && id != "" {
					env["FRAMEWORKS_CLUSTER_OWNER_TENANT_ID"] = id
				}
			}
			// The platform owner is the system tenant, which every
			// Quartermaster-backed render resolves even where the alias batch
			// did not run.
			if env["FRAMEWORKS_CLUSTER_OWNER_TENANT_ID"] == "" && ownerAlias == "frameworks" {
				if id, ok := runtimeData["system_tenant_id"].(string); ok && id != "" {
					env["FRAMEWORKS_CLUSTER_OWNER_TENANT_ID"] = id
				}
			}
		}
		// Durable, regionally-shared orchestrator health + performance scoring.
		// Point the gateway at its region-local Redis (the same instance Foghorn
		// uses for HA state — keys are namespaced under orchhealth:/orchperf: so
		// they never collide). Without this the gateway silently keeps suspension
		// and performance state in memory and forgets it on every restart.
		// Sentinel mode (when the instance runs Sentinel) survives a master
		// failover; the single-node URL is the fallback. Both are best-effort: the
		// gateway falls back to in-memory if Redis is unreachable.
		if sentinels := env["REDIS_FOGHORN_SENTINEL_ADDRS"]; sentinels != "" {
			if env["FRAMEWORKS_ORCH_HEALTH_REDIS_SENTINEL_ADDRS"] == "" {
				env["FRAMEWORKS_ORCH_HEALTH_REDIS_SENTINEL_ADDRS"] = sentinels
			}
			if master := env["REDIS_FOGHORN_MASTER_NAME"]; master != "" && env["FRAMEWORKS_ORCH_HEALTH_REDIS_MASTER_NAME"] == "" {
				env["FRAMEWORKS_ORCH_HEALTH_REDIS_MASTER_NAME"] = master
			}
			if pw := env["REDIS_FOGHORN_PASSWORD"]; pw != "" && env["FRAMEWORKS_ORCH_HEALTH_REDIS_PASSWORD"] == "" {
				env["FRAMEWORKS_ORCH_HEALTH_REDIS_PASSWORD"] = pw
			}
		}
		if env["FRAMEWORKS_ORCH_HEALTH_REDIS_URL"] == "" {
			if addr := env["REDIS_FOGHORN_ADDR"]; addr != "" {
				env["FRAMEWORKS_ORCH_HEALTH_REDIS_URL"] = redisURLWithOptionalPassword(addr, env["REDIS_FOGHORN_PASSWORD"])
			}
		}
		// Performance-dominant selection weights (stake demoted to a tie-break) so
		// the gateway prefers instances with a proven end-to-end round-trip-speed
		// EWMA. The go-livepeer binary reads these FRAMEWORKS_SELECT_* env
		// overrides; sum = 1.
		if env["FRAMEWORKS_SELECT_PERF_WEIGHT"] == "" {
			env["FRAMEWORKS_SELECT_PERF_WEIGHT"] = "0.5"
			env["FRAMEWORKS_SELECT_RAND_WEIGHT"] = "0.2"
			env["FRAMEWORKS_SELECT_STAKE_WEIGHT"] = "0.2"
			env["FRAMEWORKS_SELECT_PRICE_WEIGHT"] = "0.1"
		}
		decklogPort := defaultGRPCPort("decklog")
		if decklogSvc, ok := manifest.Services["decklog"]; ok && decklogSvc.GRPCPort != 0 {
			decklogPort = decklogSvc.GRPCPort
		}
		env["FRAMEWORKS_DECKLOG_GRPC_ADDR"] = fmt.Sprintf("decklog.internal:%d", decklogPort)
		// go-livepeer exits at startup when Decklog is configured without the
		// owner tenant, so an unresolved owner refuses the render instead of
		// deploying a gateway that crash-loops.
		if strings.TrimSpace(env["FRAMEWORKS_CLUSTER_OWNER_TENANT_ID"]) == "" {
			return nil, fmt.Errorf("service livepeer-gateway: the owner tenant of cluster %q is unresolved; the gateway refuses to start with FRAMEWORKS_DECKLOG_GRPC_ADDR and no FRAMEWORKS_CLUSTER_OWNER_TENANT_ID. Run with Quartermaster reachable so the CLI resolves it, or set FRAMEWORKS_CLUSTER_OWNER_TENANT_ID", task.ClusterID)
		}
		if env["FRAMEWORKS_DECKLOG_TLS_MODE"] == "" {
			if _, ok := manifest.Services["navigator"]; ok {
				env["FRAMEWORKS_DECKLOG_TLS_MODE"] = "mtls"
			} else {
				env["FRAMEWORKS_DECKLOG_TLS_MODE"] = "disabled"
			}
		}
		// Per-cluster Foghorn for the auth webhook. Job tokens are bound to the
		// gateway's cell, so the global `foghorn.internal` alias (whichever
		// Foghorn Privateer returns, possibly another cell's) would reject them
		// as invalid_token. An explicit auth_webhook_url / LIVEPEER_AUTH_WEBHOOK_URL
		// wins; otherwise a production gateway without a resolvable cell Foghorn
		// fails provisioning.
		if strings.TrimSpace(env["auth_webhook_url"]) == "" && strings.TrimSpace(env["LIVEPEER_AUTH_WEBHOOK_URL"]) == "" {
			authURL, fallbackURLs, authErr := livepeerGatewayAuthWebhookURLs(manifest, task.ClusterID, task.Host)
			switch {
			case authErr == nil:
				env["auth_webhook_url"] = authURL
				if len(fallbackURLs) > 0 {
					env["auth_webhook_fallback_urls"] = strings.Join(fallbackURLs, ",")
				}
			case !isDevProfile(manifest):
				return nil, authErr
			}
		}
	}

	if baseName == "victoriametrics" {
		if env["VM_RETENTION_PERIOD"] == "" {
			env["VM_RETENTION_PERIOD"] = "90d"
		}
	}

	if baseName == "vmagent" {
		if env["VMAGENT_REMOTE_WRITE_URL"] == "" {
			// Backend agents write through vmauth when present; Privateer DNS
			// resolves the service aliases on every generated vmagent host.
			if url := defaultVMAUTHWriteURL(manifest); url != "" {
				env["VMAGENT_REMOTE_WRITE_URL"] = url
			} else if url := defaultVictoriaMetricsWriteURL(manifest); url != "" {
				env["VMAGENT_REMOTE_WRITE_URL"] = url
				// Without vmauth the agent writes to VictoriaMetrics itself,
				// which takes its own credential, not vmauth's write-only one.
				if env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"] == "" {
					env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"] = credentials.VictoriaMetricsAuthUsername
				}
				if env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"] == "" {
					env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"] = env[credentials.VictoriaMetricsAuthPasswordKey]
				}
			}
		}
		// The agent scrapes VictoriaMetrics and Alertmanager on its own host,
		// and both require basic auth on every listener.
		if observabilityRunsOn(manifest, "victoriametrics", task.Host) {
			env["VMAGENT_SCRAPE_VICTORIAMETRICS_PASSWORD"] = env[credentials.VictoriaMetricsAuthPasswordKey]
		}
		if observabilityRunsOn(manifest, "alertmanager", task.Host) {
			env["VMAGENT_SCRAPE_ALERTMANAGER_PASSWORD"] = env[credentials.AlertmanagerAuthPasswordKey]
		}
		if env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"] == "" && env["VM_HTTP_AUTH_USERNAME"] != "" {
			env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"] = env["VM_HTTP_AUTH_USERNAME"]
		}
		if env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"] == "" && env["VM_HTTP_AUTH_PASSWORD"] != "" {
			env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"] = env["VM_HTTP_AUTH_PASSWORD"]
		}
		if env["VMAGENT_SCRAPE_INTERVAL"] == "" {
			env["VMAGENT_SCRAPE_INTERVAL"] = "30s"
		}
	}

	if baseName == "vmalert" {
		// vmalert queries VictoriaMetrics directly, as Grafana does, with
		// VictoriaMetrics' own credential; vmauth only fronts remote write.
		if env["VMALERT_DATASOURCE_URL"] == "" {
			if url := defaultObservabilityURL(manifest, "victoriametrics"); url != "" {
				env["VMALERT_DATASOURCE_URL"] = url
			}
		}
		if env["VMALERT_NOTIFIER_URL"] == "" {
			if url := defaultObservabilityURL(manifest, "alertmanager"); url != "" {
				env["VMALERT_NOTIFIER_URL"] = url
			}
		}
	}

	if baseName == "alertmanager" {
		// Check the pair while both credentials are available. The role
		// receives only the hash after the metrics credentials are scoped.
		if err := credentials.ValidateAlertmanagerAuth(env[credentials.AlertmanagerAuthPasswordKey], env[credentials.AlertmanagerAuthPasswordHashKey]); err != nil {
			return nil, err
		}
		if env["ALERTMANAGER_LOOKOUT_URL"] == "" {
			if url := lookoutAlertmanagerWebhookURL(manifest, task); url != "" {
				env["ALERTMANAGER_LOOKOUT_URL"] = url
			}
		}
	}

	// Stock Grafana installs plugins listed in GF_INSTALL_PLUGINS at
	// container start; both datasource plugins must be present before
	// `cluster grafana sync` can create the managed datasources.
	if baseName == "grafana" && env["GF_INSTALL_PLUGINS"] == "" {
		env["GF_INSTALL_PLUGINS"] = "grafana-clickhouse-datasource,victoriametrics-metrics-datasource"
	}
	if baseName != "navigator" {
		removeNavigatorInternalCAEnv(env)
	}
	if err := renderMediaAuthoritySealEnv(task, manifest, baseName, env); err != nil {
		return nil, err
	}
	restrictClusterAccessSecrets(baseName, env)
	restrictMetricsAuthSecrets(baseName, env)
	restrictBasemapCredentials(baseName, env)
	applyPublicAddresses(manifest, baseName, env)
	restrictMeteringSourceIdentity(baseName, env)

	applyProductionRuntimeDefaults(manifest, env)
	// Storage-backend agreement is enforced on the PROVISION path too (not only upgrade): a fresh or re-provisioned
	// S3-enabled Foghorn must not reach startup with an absent/inconsistent cluster descriptor and fail after
	// mutations have begun. baseName is the deploy name (gates on "foghorn"); task.ServiceID resolves cluster
	// membership; task.ClusterID is the effective (host-resolved) cluster.
	if err := validateStorageBackendAgreement(manifest, task.ServiceID, baseName, task.ClusterID, env); err != nil {
		return nil, err
	}

	if baseName == "livepeer-gateway" || baseName == "livepeer-signer" {
		applyLivepeerRPCPool(env, livepeerServiceHostIndex(task, manifest))
	}
	normalizeServiceEnvVars(baseName, env)
	if err := applyNetworkObservationNamespace(manifest, baseName, env); err != nil {
		return nil, err
	}
	if err := validateLivepeerProductionEnv(manifest, task, baseName, env); err != nil {
		return nil, err
	}

	// Shared platform secrets are validated (non-dev) or generated (dev) once
	// in runProvision before tasks run — not per-task.

	// 6. Derive COOKIE_DOMAIN from manifest root_domain
	if manifest.RootDomain != "" && env["COOKIE_DOMAIN"] == "" {
		env["COOKIE_DOMAIN"] = manifest.RootDomain
	}
	if manifest.RootDomain != "" && env["BRAND_DOMAIN"] == "" {
		env["BRAND_DOMAIN"] = manifest.RootDomain
	}
	applyCatalogPostgresDatabaseDefaults(task, env)
	if env["DATABASE_USER"] == "" {
		env["DATABASE_USER"] = strings.ReplaceAll(task.Type, "-", "_")
	}
	applyDeclaredPostgresDatabaseDefaults(task, manifest, env)

	// Construct DATABASE_URL from merged credentials (operator may have set
	// DATABASE_USER / DATABASE_PASSWORD in their env_file).
	// Skip if operator explicitly provided DATABASE_URL.
	if env["DATABASE_HOST"] != "" && env["DATABASE_URL"] == "" {
		dbUser := env["DATABASE_USER"]
		dbPass := env["DATABASE_PASSWORD"]
		dbPort := env["DATABASE_PORT"]
		if dbPort == "" {
			dbPort = "5432"
		}
		dbName := strings.ReplaceAll(task.Type, "-", "_")
		if env["DATABASE_NAME"] != "" {
			dbName = env["DATABASE_NAME"]
		}
		dsnManifest := manifest
		if inst, _, ok := declaredPostgresDatabaseForService(task, manifest, env); ok && inst != nil {
			view := *manifest
			view.Infrastructure.Postgres = &inventory.PostgresConfig{Engine: "postgres"}
			dsnManifest = &view
		}
		env["DATABASE_URL"] = buildDatabaseURL(dsnManifest, env["DATABASE_HOST"], dbPort, dbUser, dbPass, dbName)
	}

	// Final per-cell binding check for a clustered Foghorn: the EFFECTIVE database (from DATABASE_URL, or DATABASE_NAME)
	// must be this cell's own alias. This runs on EVERY deployment path that builds task env (provision, apply, diff,
	// dry-run), so an explicit DATABASE_URL/DATABASE_NAME — or a fallback to the shared deploy database — that points a
	// cell at the wrong (or shared) database is refused here, not discovered at boot.
	if err := validateServiceDatabaseDeploymentEnv(task, manifest, env); err != nil {
		return nil, err
	}
	if err := validateClusteredFoghornEffectiveDB(task, manifest, env); err != nil {
		return nil, err
	}

	return env, nil
}

// restrictClusterAccessSecrets keeps narrow signing authority out of unrelated
// workloads even when operators source all platform secrets from one env file.
// The shared SERVICE_TOKEN migration is tracked separately; these newer keys do
// not need to inherit that ambient distribution model.
// restrictMetricsAuthSecrets keeps the VictoriaMetrics and Alertmanager
// credentials on the components that present or check them; a vmagent gets
// the ones it needs under its own keys before this runs.
func restrictMetricsAuthSecrets(serviceID string, env map[string]string) {
	switch serviceID {
	case "victoriametrics", "vmauth", "vmalert":
	default:
		delete(env, credentials.VictoriaMetricsAuthPasswordKey)
	}
	if serviceID != "vmalert" {
		delete(env, credentials.AlertmanagerAuthPasswordKey)
	}
	if serviceID != "alertmanager" {
		delete(env, credentials.AlertmanagerAuthPasswordHashKey)
	}
}

// observabilityRunsOn reports whether the manifest places the observability
// component on hostName.
func observabilityRunsOn(manifest *inventory.Manifest, component, hostName string) bool {
	if manifest == nil || hostName == "" {
		return false
	}
	obs, ok := manifest.Observability[component]
	if !ok || !obs.Enabled {
		return false
	}
	return obs.Host == hostName || containsHost(obs.Hosts, hostName)
}

func restrictClusterAccessSecrets(serviceID string, env map[string]string) {
	if serviceID != "quartermaster" {
		delete(env, "CAPACITY_CONSENT_REVIEW_KEY_ID")
		delete(env, "CAPACITY_CONSENT_REVIEW_PRIVATE_KEY_PEM_B64")
	}
	if serviceID != "purser" {
		delete(env, "X402_GAS_WALLET_PRIVKEY")
	}
	if serviceID != "quartermaster" && serviceID != "purser" {
		delete(env, "CLUSTER_ACCESS_MATERIALIZATION_SECRET")
	}
	if serviceID != "foghorn" {
		delete(env, "FOGHORN_BALANCER_CAPABILITY_SECRET")
		delete(env, "FOGHORN_STATE_ENCRYPTION_KEY")
	}
	if serviceID != "network-observer" && serviceID != "bridge" && serviceID != "network-prober" {
		delete(env, credentials.NetworkObserverSecretKey)
	}
	if serviceID != "commodore" {
		delete(env, "MEDIA_AUTHORITY_SIGNING_KEY_ID")
		delete(env, "MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64")
		delete(env, "MEDIA_AUTHORITY_SEAL_RECIPIENTS")
	}
	if serviceID != "foghorn" {
		delete(env, "MEDIA_AUTHORITY_TRUST_SET")
		delete(env, "MEDIA_AUTHORITY_CELL_ID")
		delete(env, "MEDIA_AUTHORITY_SEAL_KEY_ID")
		delete(env, "MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64")
	}
	delete(env, "MEDIA_AUTHORITY_SEAL_ROOT_SECRET")
	if serviceID != "livepeer-gateway" && serviceID != "livepeer-signer" {
		delete(env, "LIVEPEER_ETH_KEYSTORE_B64")
		delete(env, "LIVEPEER_ETH_KEYSTORE_PASSWORD")
		delete(env, "keystore_path")
		delete(env, "eth_password")
		delete(env, "LIVEPEER_REMOTE_SIGNER_HEADERS")
		delete(env, "remote_signer_headers")
		delete(env, "LIVEPEER_REMOTE_SIGNER_WEBHOOK_URL")
		delete(env, "remote_signer_webhook_url")
		delete(env, "LIVEPEER_REMOTE_SIGNER_WEBHOOK_HEADERS")
		delete(env, "remote_signer_webhook_headers")
		delete(env, "remote_signer_allow_no_auth")
	}
}

// CARTO_BASEMAP_BROWSER_KEY is a browser credential, but it still has no
// business being delivered to backend services or to an interface configured
// for another provider. Runtime config exposes it only after this least-scope
// provisioning boundary has selected CARTO for Chartroom or Foredeck.
func restrictBasemapCredentials(serviceID string, env map[string]string) {
	if serviceID != "chartroom" && serviceID != "foredeck" {
		delete(env, "CARTO_BASEMAP_BROWSER_KEY")
		return
	}
	if strings.TrimSpace(env["BASEMAP_PROVIDER"]) != "carto" {
		delete(env, "CARTO_BASEMAP_BROWSER_KEY")
	}
}

func restrictMeteringSourceIdentity(serviceID string, env map[string]string) {
	if serviceID == "periscope-metering" {
		return
	}
	delete(env, "METERING_SOURCE_ID")
	delete(env, "METERING_SOURCE_REGION")
}

func renderMediaAuthoritySealEnv(task *orchestrator.Task, manifest *inventory.Manifest, serviceID string, env map[string]string) error {
	required := !isDevProfile(manifest) && (serviceID == "commodore" || serviceID == "foghorn")
	root := strings.TrimSpace(env["MEDIA_AUTHORITY_SEAL_ROOT_SECRET"])
	if root == "" {
		if required {
			return fmt.Errorf("service %s: non-dev deploy requires MEDIA_AUTHORITY_SEAL_ROOT_SECRET", task.Name)
		}
		return nil
	}
	cells := mediaAuthorityControlCells(manifest)
	if len(cells) == 0 {
		if required {
			return fmt.Errorf("service %s: non-dev media authority requires at least one declared control cell", task.Name)
		}
		return nil
	}
	if required {
		if err := validateMediaAuthorityRecipientCells(manifest, cells); err != nil {
			return err
		}
	}
	recipients, privateKeys, err := credentials.DeriveMediaAuthoritySealMaterial(root, cells)
	if err != nil {
		return err
	}
	if serviceID == "commodore" {
		env["MEDIA_AUTHORITY_SEAL_RECIPIENTS"] = recipients
	}
	if serviceID != "foghorn" {
		return nil
	}
	cellID := mediaAuthorityTaskControlCell(task, manifest, cells)
	if cellID == "" {
		return fmt.Errorf("service %s: cannot determine Foghorn control cell for media-authority seal key", task.Name)
	}
	material, ok := privateKeys[cellID]
	if !ok {
		return fmt.Errorf("service %s: no media-authority seal key derived for control cell %q", task.Name, cellID)
	}
	env["MEDIA_AUTHORITY_SEAL_KEY_ID"] = material.KeyID
	env["MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64"] = material.PrivateKeyPEMBase64
	env["MEDIA_AUTHORITY_CELL_ID"] = cellID
	stateKey, stateKeyErr := credentials.DeriveFoghornStateEncryptionKey(env["FOGHORN_STATE_ENCRYPTION_KEY"], cellID)
	if stateKeyErr != nil {
		return fmt.Errorf("service %s: %w", task.Name, stateKeyErr)
	}
	env["FOGHORN_STATE_ENCRYPTION_KEY"] = stateKey
	return nil
}

func validateMediaAuthorityRecipientCells(manifest *inventory.Manifest, cells []string) error {
	assignable := make(map[string]struct{})
	for clusterID, cluster := range manifest.Clusters {
		if _, ok := foghornForCluster(manifest, clusterID); !ok {
			continue
		}
		cellID := strings.TrimSpace(cluster.ControlCell)
		if cellID == "" {
			cellID = strings.TrimSpace(cluster.Cell)
		}
		if cellID == "" {
			cellID = strings.TrimSpace(clusterID)
		}
		if cellID != "" {
			assignable[cellID] = struct{}{}
		}
	}
	for _, cellID := range cells {
		if _, ok := assignable[cellID]; !ok {
			return fmt.Errorf("media-authority recipient cell %q has no enabled Foghorn deployment that can receive its private key", cellID)
		}
	}
	return nil
}

func mediaAuthorityControlCells(manifest *inventory.Manifest) []string {
	if manifest == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(manifest.Clusters))
	for clusterID, cluster := range manifest.Clusters {
		// A cluster's fallback cell is a recipient only when that cluster
		// actually deploys Foghorn. Edge-only and storage-only clusters are not
		// media-authority cells merely because they have a cluster ID.
		if _, ok := foghornForCluster(manifest, clusterID); ok {
			cellID := strings.TrimSpace(cluster.ControlCell)
			if cellID == "" {
				cellID = strings.TrimSpace(cluster.Cell)
			}
			if cellID == "" {
				cellID = strings.TrimSpace(clusterID)
			}
			if cellID != "" {
				seen[cellID] = struct{}{}
			}
		}
		for _, eligibleCellID := range cluster.EligibleServingCells {
			if eligibleCellID = strings.TrimSpace(eligibleCellID); eligibleCellID != "" {
				seen[eligibleCellID] = struct{}{}
			}
		}
	}
	result := make([]string, 0, len(seen))
	for cellID := range seen {
		result = append(result, cellID)
	}
	sort.Strings(result)
	return result
}

func mediaAuthorityTaskControlCell(task *orchestrator.Task, manifest *inventory.Manifest, cells []string) string {
	if task != nil && manifest != nil {
		taskClusterID := strings.TrimSpace(task.ClusterID)
		if cluster, ok := manifest.Clusters[taskClusterID]; ok {
			if value := strings.TrimSpace(cluster.ControlCell); value != "" {
				return value
			}
			if value := strings.TrimSpace(cluster.Cell); value != "" {
				return value
			}
			if value := strings.TrimSpace(task.ClusterID); value != "" {
				return value
			}
		} else if taskClusterID != "" {
			return ""
		}
	}
	if len(cells) == 1 {
		return cells[0]
	}
	return ""
}

// validateClusteredFoghornEffectiveDB fails when a CLUSTERED, ALIASED Foghorn's rendered env would connect to anything
// other than its own per-cell physical database. cell_storage_identity is a singleton, so a cell bound to the shared
// deploy database or another cell's database clashes at first boot. The planning-time validateClusteredFoghornDatabases
// proves the per-cell databases EXIST; this proves the effective DSN SELECTS the matching one.
func validateClusteredFoghornEffectiveDB(task *orchestrator.Task, manifest *inventory.Manifest, env map[string]string) error {
	if task == nil || manifest == nil || task.Type != "foghorn" {
		return nil
	}
	alias := strings.ReplaceAll(task.ServiceID, "-", "_")
	if alias == task.Type {
		return nil // a non-aliased single Foghorn binds its deploy database directly
	}
	svc, ok := manifest.Services[task.ServiceID]
	if !ok || strings.TrimSpace(svc.Cluster) == "" {
		return nil // not a cell (no cluster assignment)
	}
	// The invariant is about the RENDERED DSN, not whether THIS manifest provisions managed Postgres: a clustered
	// Foghorn can receive an explicit DATABASE_URL/DATABASE_NAME pointing at an externally managed database. So the
	// per-cell match is enforced whenever any database config is rendered, even with Postgres disabled or omitted.
	effective := effectiveDatabaseName(env)
	if effective == alias {
		return nil // the good case: the rendered env binds this cell's own per-cell database
	}
	// effective != alias — either the DSN names a different (shared/cross-cell) database, or it names none explicitly.
	// The ONLY safe skip is a manifest that renders NO database config at all AND provisions no managed Postgres (e.g.
	// a partial/TLS-only manifest): there is genuinely nothing to bind. Anything else must fail closed.
	hasDBConfig := strings.TrimSpace(env["DATABASE_URL"]) != "" || strings.TrimSpace(env["DATABASE_NAME"]) != ""
	pgEnabled := manifest.Infrastructure.Postgres != nil && manifest.Infrastructure.Postgres.Enabled
	if effective == "" && !hasDBConfig && !pgEnabled {
		return nil
	}
	if effective == "" {
		return fmt.Errorf("clustered Foghorn %q renders no explicit, canonical database; it must bind its own per-cell database %q with a canonical postgres URL (no dbname override, no whitespace/trailing-slash, no ambient PG* reliance)", task.ServiceID, alias)
	}
	return fmt.Errorf("clustered Foghorn %q would connect to database %q but must bind its own per-cell database %q (cell_storage_identity is singleton; a shared or cross-cell database clashes at boot). Fix the cell's DATABASE_URL/DATABASE_NAME", task.ServiceID, effective, alias)
}

// effectiveDatabaseName returns the database the rendered env EXPLICITLY names, WITHOUT consulting ambient PG* process
// environment (which pgx.ParseConfig would merge in). A DATABASE_URL is accepted only in a STRICT CANONICAL form (see
// canonicalDatabaseFromURL); anything outside that subset yields "" so the caller fails closed rather than guessing at
// libpq semantics a partial parser cannot reproduce. With no DATABASE_URL, DATABASE_NAME is the explicit database,
// taken VERBATIM (no trimming) so a whitespace-bearing name — a genuinely different database to the driver — is not
// normalized into a false match.
func effectiveDatabaseName(env map[string]string) string {
	raw := env["DATABASE_URL"]
	// TrimSpace is used ONLY to decide presence. The RAW value is validated byte-for-byte, because the runtime driver
	// parses the original string (withPgxExecMode → url.Parse), so a whitespace-wrapped " postgres://…/foghorn_eu " that
	// a trimmed check would accept fails at runtime. Passing the raw value keeps the fence and the runtime in agreement.
	if strings.TrimSpace(raw) != "" {
		if db, ok := canonicalDatabaseFromURL(raw); ok {
			return db
		}
		return "" // non-canonical DSN (including surrounding whitespace) → fail closed
	}
	return env["DATABASE_NAME"]
}

// canonicalDatabaseFromURL extracts the database from a STRICT CANONICAL postgres URL DSN. To avoid maintaining a
// partial libpq parser that could disagree with the runtime driver, it accepts ONLY the canonical rendered form and
// refuses everything else (ok=false, caller fails closed):
//   - the scheme must be postgres/postgresql (a keyword/value DSN, with its own quoting/escaping rules, is refused);
//   - a `dbname` query parameter is refused outright — pgx would let it override the path (including to EMPTY), and the
//     canonical rendered form never uses it, so its presence marks a non-canonical DSN we will not resolve;
//   - the database is the URL path minus its single leading slash, taken VERBATIM and matched byte-for-byte against how
//     pgx reads it; a trailing slash or embedded whitespace (which pgx PRESERVES) makes it non-canonical, so a database
//     containing '/', a space, or a tab is refused rather than normalized away; an empty database is refused too.
func canonicalDatabaseFromURL(dsn string) (string, bool) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", false
	}
	if u.Query().Has("dbname") {
		return "", false
	}
	db := strings.TrimPrefix(u.Path, "/")
	if db == "" || strings.ContainsAny(db, "/ \t") {
		return "", false
	}
	return db, true
}

// buildClickHouseAddr returns the comma-separated mesh host:port list consumed by
// serviceID as CLICKHOUSE_ADDR. clickhouse-go accepts a native address list directly,
// so — unlike the YugabyteDB DSN — no query params are needed. A read/write endpoint
// override (used during migration to keep a service on the old node) wins over Nodes
// and resolves to a single host; otherwise it's one entry per Replicated cluster node.
func buildClickHouseAddr(manifest *inventory.Manifest, ch *inventory.ClickHouseConfig, serviceID string) string {
	if ep := ch.EndpointFor(serviceID); ep != "" {
		host := manifestMeshHostname(manifest, ep)
		if host == "" {
			return ""
		}
		return fmt.Sprintf("%s:%d", host, ch.EffectivePort())
	}
	addrs := ch.AllAddrs(func(hostName string) string {
		return manifestMeshHostname(manifest, hostName)
	})
	return strings.Join(addrs, ",")
}

// clickhouseClusterNodes returns the remote_servers replica list (mesh host:port)
// for a Replicated cluster, or nil for a singleton (no Nodes).
func clickhouseClusterNodes(manifest *inventory.Manifest, ch *inventory.ClickHouseConfig) []map[string]any {
	if len(ch.Nodes) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(ch.Nodes))
	for _, n := range ch.Nodes {
		host := manifestMeshHostname(manifest, n.Host)
		if host == "" {
			continue
		}
		out = append(out, map[string]any{"host": host, "port": ch.EffectivePort()})
	}
	return out
}

// clickhouseKeeperNodes returns the Keeper ensemble (id, mesh host, client port).
// The port is the Keeper client port (ZooKeeper-compatible) used by the server's
// <zookeeper> config; the raft inter-server port is passed separately.
func clickhouseKeeperNodes(manifest *inventory.Manifest, ch *inventory.ClickHouseConfig) []map[string]any {
	if len(ch.Nodes) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(ch.Nodes))
	for _, n := range ch.Nodes {
		host := manifestMeshHostname(manifest, n.Host)
		if host == "" {
			continue
		}
		out = append(out, map[string]any{"id": n.ID, "host": host, "port": servicedefs.ClickHouseKeeperClientPort})
	}
	return out
}

// clickhouseClusterMetadata builds the ServiceConfig.Metadata that tells the
// clickhouse role this is a Replicated cluster. keeper_nodes being present is the
// trigger that makes init.yml create the Replicated database and migrate.yml use a
// ReplicatedReplacingMergeTree _migrations ledger. Shared by provision, init, and
// migrate so those paths cannot drift. replica/nodeID identify this node; pass
// nodeID 0 for coordinator-only ops (no server_id needed).
func clickhouseClusterMetadata(manifest *inventory.Manifest, ch *inventory.ClickHouseConfig, replica string, nodeID int, sharedEnv map[string]string) map[string]any {
	md := map[string]any{
		"cluster_name":  "periscope",
		"cluster_nodes": clickhouseClusterNodes(manifest, ch),
		"keeper_nodes":  clickhouseKeeperNodes(manifest, ch),
		"shard":         "1",
	}
	if len(ch.Nodes) > 0 {
		md["cluster_secret"] = sharedEnv[credentials.ClickHouseClusterSecretKey]
	}
	if replica != "" {
		md["replica"] = replica
	}
	if nodeID > 0 {
		md["node_id"] = nodeID
	}
	return md
}

// buildDatabaseURL assembles the DATABASE_URL consumed by the YugabyteDB smart
// driver. For a multi-node Yugabyte cluster it lists every tserver as a contact
// point and enables connection load balancing plus a bounded dial timeout, so a
// single dead node cannot take SQL ingress down (failover is connection-level).
// Single-host Postgres/Yugabyte keeps the original single-host form. The
// multi-node URL carries the pgx-only `load_balance` param, which is NOT
// libpq-safe; strip it before handing the URL to psql/ysqlsh (the cluster
// diagnose script does this). Multi-host URIs and connect_timeout are libpq-safe.
func buildDatabaseURL(manifest *inventory.Manifest, primaryHost, port, user, pass, dbName string) string {
	var userinfo *url.Userinfo
	if pass != "" {
		userinfo = url.UserPassword(user, pass)
	} else {
		userinfo = url.User(user)
	}
	q := url.Values{}
	q.Set("sslmode", "disable")
	host := net.JoinHostPort(primaryHost, port)

	if pg := manifest.Infrastructure.Postgres; pg != nil && pg.IsYugabyte() && len(pg.Nodes) > 1 {
		hosts := make([]string, 0, len(pg.Nodes))
		for _, n := range pg.Nodes {
			h := manifestMeshHostname(manifest, n.Host)
			if h == "" {
				continue
			}
			hosts = append(hosts, net.JoinHostPort(h, port))
		}
		if len(hosts) > 1 {
			host = strings.Join(hosts, ",")
			q.Set("load_balance", "true")
			q.Set("connect_timeout", "5")
		}
	}

	u := url.URL{
		Scheme:   "postgres",
		User:     userinfo,
		Host:     host,
		Path:     "/" + dbName,
		RawQuery: q.Encode(),
	}
	return u.String()
}

func applyCatalogPostgresDatabaseDefaults(task *orchestrator.Task, env map[string]string) {
	if task == nil {
		return
	}
	databaseName, ok := releases.ServiceDatabaseLookup(task.Type)
	if !ok || strings.TrimSpace(databaseName) == "" {
		return
	}
	// A deploy whose logical service owns a same-named database may be expanded
	// into a physical per-cell alias (for example foghorn-eu). Shared-database
	// consumers such as periscope-query and periscope-ingest instead retain the
	// catalogued `periscope` database even when their deployment is aliased.
	if task.ServiceID != task.Type && databaseName == task.Type {
		return
	}
	if env["DATABASE_USER"] == "" {
		env["DATABASE_USER"] = databaseName
	}
	if env["DATABASE_NAME"] == "" {
		env["DATABASE_NAME"] = databaseName
	}
}

func applyDeclaredPostgresDatabaseDefaults(task *orchestrator.Task, manifest *inventory.Manifest, env map[string]string) {
	if task == nil || manifest == nil || manifest.Infrastructure.Postgres == nil {
		return
	}
	if strings.TrimSpace(env["DATABASE_URL"]) != "" {
		return
	}
	inst, db, ok := declaredPostgresDatabaseForService(task, manifest, env)
	if !ok {
		return
	}

	owner := db.Owner
	if owner == "" {
		owner = db.Name
	}
	runtimeRole := owner
	usesRuntimeRole := len(pkgdatabase.CapabilitiesFor(task.Type, pkgdatabase.EnginePostgres)) > 0 && strings.TrimSpace(db.RuntimeRole) != ""
	if usesRuntimeRole {
		runtimeRole = strings.TrimSpace(db.RuntimeRole)
	}

	if inst == nil {
		// Top-level Yugabyte database: DATABASE_HOST/DATABASE_PORT were already derived from the
		// Yugabyte nodes (pg.Nodes + pg.EffectivePort) earlier in buildServiceEnvVars, exactly as for
		// the other top-level services (quartermaster/commodore/purser). Bind only the per-cell physical
		// name/owner here. The per-cluster DATABASE_PASSWORD merged from the cluster env_file already
		// matches this alias, so it is preserved unless a more specific POSTGRES_<db>_PASSWORD is declared.
		if db.Name != "" {
			env["DATABASE_NAME"] = db.Name
		}
		if runtimeRole != "" {
			env["DATABASE_USER"] = runtimeRole
		}
		if usesRuntimeRole {
			delete(env, "DATABASE_PASSWORD")
			if password := declaredPostgresRuntimePassword(env, "", db.Name, owner); password != "" {
				env["DATABASE_PASSWORD"] = password
			}
			return
		}
		for _, key := range declaredPostgresPasswordEnvKeys("", db.Name, owner) {
			if password := strings.TrimSpace(env[key]); password != "" {
				env["DATABASE_PASSWORD"] = password
				break
			}
		}
		return
	}

	prefix := "POSTGRES_" + envNameToken(inst.Name)
	if host := strings.TrimSpace(env[prefix+"_HOST"]); host != "" {
		env["DATABASE_HOST"] = host
	} else if host := manifestMeshHostname(manifest, inst.Host); host != "" {
		if strings.TrimSpace(inst.Host) == strings.TrimSpace(task.Host) {
			host = "127.0.0.1"
		}
		env["DATABASE_HOST"] = host
	}
	if port := strings.TrimSpace(env[prefix+"_PORT"]); port != "" {
		env["DATABASE_PORT"] = port
	} else {
		env["DATABASE_PORT"] = strconv.Itoa(postgresInstancePort(inst))
	}
	if db.Name != "" {
		env["DATABASE_NAME"] = db.Name
	}
	if runtimeRole != "" {
		env["DATABASE_USER"] = runtimeRole
	}
	if usesRuntimeRole {
		delete(env, "DATABASE_PASSWORD")
		if password := declaredPostgresRuntimePassword(env, prefix, db.Name, owner); password != "" {
			env["DATABASE_PASSWORD"] = password
		}
		return
	}
	for _, key := range declaredPostgresPasswordEnvKeys(prefix, db.Name, owner) {
		if password := strings.TrimSpace(env[key]); password != "" {
			env["DATABASE_PASSWORD"] = password
			return
		}
	}
	if password := strings.TrimSpace(inst.Password); password != "" {
		env["DATABASE_PASSWORD"] = password
	}
}

func declaredPostgresRuntimePassword(env map[string]string, instancePrefix, dbName, owner string) string {
	for _, key := range declaredPostgresRuntimePasswordEnvKeys(instancePrefix, dbName, owner) {
		if password := strings.TrimSpace(env[key]); password != "" {
			return password
		}
	}
	return strings.TrimSpace(env["DATABASE_RUNTIME_PASSWORD"])
}

func declaredPostgresRuntimePasswordEnvKeys(instancePrefix, dbName, owner string) []string {
	keys := []string{}
	seen := map[string]struct{}{}
	for _, prefix := range []string{
		"POSTGRES_" + envNameToken(dbName),
		"POSTGRES_" + envNameToken(owner),
		instancePrefix,
	} {
		if prefix == "" || prefix == "POSTGRES_" {
			continue
		}
		key := prefix + "_RUNTIME_PASSWORD"
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

func declaredPostgresPasswordEnvKeys(instancePrefix, dbName, owner string) []string {
	keys := []string{}
	seen := map[string]struct{}{}
	for _, prefix := range []string{
		"POSTGRES_" + envNameToken(dbName),
		"POSTGRES_" + envNameToken(owner),
		instancePrefix,
	} {
		if prefix == "" || prefix == "POSTGRES_" {
			continue
		}
		key := prefix + "_PASSWORD"
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

// declaredPostgresDatabaseForService resolves the physical database a task must bind. A nil
// *inventory.PostgresInstance with ok==true signals a TOP-LEVEL Yugabyte database (declared under
// pg.Databases, not an instances[] entry): its host/port come from the Yugabyte nodes, so the caller
// must not derive them from an instance.
func declaredPostgresDatabaseForService(task *orchestrator.Task, manifest *inventory.Manifest, env map[string]string) (*inventory.PostgresInstance, inventory.DatabaseConfig, bool) {
	if manifest.DatabaseDeployment != "" && manifest.ServiceDatabaseDeployment(task.ServiceID) != manifest.DatabaseDeployment {
		return nil, inventory.DatabaseConfig{}, false
	}
	pg := manifest.Infrastructure.Postgres
	if pg == nil {
		return nil, inventory.DatabaseConfig{}, false
	}
	// Resolve the declared database in PRECEDENCE order (first match wins):
	//   1. an operator-set DATABASE_NAME;
	//   2. the PER-ALIAS database (the manifest ServiceID, e.g. foghorn-eu → foghorn_eu);
	//   3. the DEPLOY-slug database (the deploy Type, e.g. foghorn) — ONLY for a NON-ALIASED service.
	// The deploy-slug fallback is deliberately EXCLUDED for an aliased deployment (ServiceID != Type): a clustered
	// foghorn-eu/foghorn-us must bind its OWN per-cell physical database and must NEVER silently share the deploy
	// database `foghorn`, because cell_storage_identity is a singleton and two cells on one database clash at first
	// boot. A non-aliased service (ServiceID == Type, e.g. quartermaster) still binds its deploy database directly.
	// The auto-derived DATABASE_USER (the deploy-name fallback set just before this) is deliberately NOT a candidate:
	// it would shadow a dedicated per-alias database with the deploy name.
	candidates := []string{
		strings.TrimSpace(env["DATABASE_NAME"]),
		strings.ReplaceAll(task.ServiceID, "-", "_"),
	}
	if task.ServiceID == task.Type {
		candidates = append(candidates, strings.ReplaceAll(task.Type, "-", "_"))
	}
	// Top-level Yugabyte databases are declared once per LOGICAL service (e.g. `foghorn`) and expanded to the
	// SAME per-cell physical aliases that provisioning creates. Reusing expandedYugabyteDatabaseConfigs (the exact
	// function the schema/migration path runs against) is what keeps provisioning and runtime DSN rendering from
	// drifting: for foghorn-eu the ServiceID candidate `foghorn_eu` matches the expanded physical alias, never the
	// nonexistent logical `foghorn`. For an un-clustered service (quartermaster) expansion is a no-op, so the deploy
	// slug still matches its top-level database.
	topLevel := expandedYugabyteDatabaseConfigs(pg.Databases, manifest)
	for _, want := range candidates {
		if want == "" {
			continue
		}
		for i := range pg.Instances {
			inst := &pg.Instances[i]
			for _, db := range inst.Databases {
				owner := db.Owner
				if owner == "" {
					owner = db.Name
				}
				if db.Name == want || owner == want {
					return inst, db, true
				}
			}
		}
		for _, db := range topLevel {
			owner := db.Owner
			if owner == "" {
				owner = db.Name
			}
			if db.Name == want || owner == want {
				return nil, db, true
			}
		}
	}
	return nil, inventory.DatabaseConfig{}, false
}

func isDevProfile(manifest *inventory.Manifest) bool {
	if manifest == nil {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(manifest.Profile))
	return p == "dev" || p == "development"
}

func applyProductionRuntimeDefaults(manifest *inventory.Manifest, env map[string]string) {
	if isDevProfile(manifest) {
		return
	}

	env["BUILD_ENV"] = "production"
	if strings.TrimSpace(env["GIN_MODE"]) == "" || strings.EqualFold(strings.TrimSpace(env["GIN_MODE"]), "debug") {
		env["GIN_MODE"] = "release"
	}

	env["GRPC_ALLOW_INSECURE"] = "false"
}

func validateProductionServiceEnv(manifest *inventory.Manifest, serviceID string, env map[string]string) error {
	if isDevProfile(manifest) {
		return nil
	}

	switch serviceID {
	case "chartroom", "foredeck":
		provider := strings.TrimSpace(env["BASEMAP_PROVIDER"])
		style := strings.TrimSpace(env["BASEMAP_STYLE"])
		switch {
		case provider == "carto" && style == "dark-matter":
			if strings.TrimSpace(env["CARTO_BASEMAP_BROWSER_KEY"]) == "" {
				return fmt.Errorf("service %s: non-dev deploy requires CARTO_BASEMAP_BROWSER_KEY for carto/dark-matter", serviceID)
			}
		case provider == "openfreemap" && style == "dark":
		default:
			return fmt.Errorf("service %s: non-dev deploy requires BASEMAP_PROVIDER/BASEMAP_STYLE to be carto/dark-matter or openfreemap/dark", serviceID)
		}
		return validateWebAppPublicAddresses(serviceID, env)
	case "logbook":
		return validateWebAppPublicAddresses(serviceID, env)
	case "bridge":
		if err := credentials.ValidateTelemetryTokenSecret(env["TELEMETRY_TOKEN_SECRET"]); err != nil {
			return fmt.Errorf("service bridge: non-dev deploy: %w", err)
		}
		return nil
	case "navigator":
		return validateNavigatorProductionEnv(env)
	case "periscope-metering":
		sourceID := strings.TrimSpace(env["METERING_SOURCE_ID"])
		if sourceID == "" {
			return fmt.Errorf("service periscope-metering: non-dev deploy requires METERING_SOURCE_ID")
		}
		if len(sourceID) > 128 || !meteringSourceIDPattern.MatchString(sourceID) {
			return fmt.Errorf("service periscope-metering: METERING_SOURCE_ID %q must match %s and be at most 128 characters", sourceID, meteringSourceIDPattern.String())
		}
		sourceRegion := strings.TrimSpace(env["METERING_SOURCE_REGION"])
		if sourceRegion == "" {
			return fmt.Errorf("service periscope-metering: non-dev deploy requires METERING_SOURCE_REGION")
		}
		if len(sourceRegion) > 64 || !meteringSourceIDPattern.MatchString(sourceRegion) {
			return fmt.Errorf("service periscope-metering: METERING_SOURCE_REGION %q must match %s and be at most 64 characters", sourceRegion, meteringSourceIDPattern.String())
		}
	case "quartermaster", "commodore", "purser":
		if strings.TrimSpace(env["DATABASE_HOST"]) == "" && !databaseURLHasHost(env["DATABASE_URL"]) {
			return fmt.Errorf("service %s: non-dev deploy requires DATABASE_HOST", serviceID)
		}
		if strings.TrimSpace(env["DATABASE_PASSWORD"]) == "" && !databaseURLHasPassword(env["DATABASE_URL"]) {
			return fmt.Errorf("service %s: non-dev deploy requires DATABASE_PASSWORD (or DATABASE_URL with embedded credentials)", serviceID)
		}
		if serviceID == "purser" {
			if missing := missingPurserSupplierIdentity(env); len(missing) > 0 {
				return fmt.Errorf("service purser: non-dev deploy requires the supplier identity every billing document states: %s (set them in the manifest's env files, e.g. gitops config/<cluster>.env)", strings.Join(missing, ", "))
			}
		}
		if serviceID == "purser" && truthyLivepeerSetting(env["LIVEPEER_DEPOSIT_MONITOR_ENABLED"]) {
			for _, key := range []string{"ARBITRUM_RPC_ENDPOINT", "X402_GAS_WALLET_ADDRESS", "X402_GAS_WALLET_PRIVKEY"} {
				if strings.TrimSpace(env[key]) == "" {
					return fmt.Errorf("service purser: enabled Livepeer deposit monitor requires %s", key)
				}
			}
		}
	}
	var requiredAuthority []string
	switch serviceID {
	case "commodore":
		requiredAuthority = []string{"MEDIA_AUTHORITY_SIGNING_KEY_ID", "MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64", "MEDIA_AUTHORITY_SEAL_RECIPIENTS"}
	case "foghorn":
		requiredAuthority = []string{"MEDIA_AUTHORITY_TRUST_SET", "MEDIA_AUTHORITY_CELL_ID", "MEDIA_AUTHORITY_SEAL_KEY_ID", "MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64", "FOGHORN_STATE_ENCRYPTION_KEY"}
	}
	for _, key := range requiredAuthority {
		if strings.TrimSpace(env[key]) == "" {
			return fmt.Errorf("service %s: non-dev deploy requires %s", serviceID, key)
		}
	}

	return nil
}

var meteringSourceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// missingPurserSupplierIdentity names the SUPPLIER_* keys Purser refuses to
// start without outside development: empty ones, and SUPPLIER_COUNTRY when it
// is not a two-letter ISO country code.
func missingPurserSupplierIdentity(env map[string]string) []string {
	var missing []string
	for _, key := range []string{"SUPPLIER_NAME", "SUPPLIER_ADDRESS", "SUPPLIER_VAT_NUMBER", "SUPPLIER_REGISTRATION_NUMBER"} {
		if strings.TrimSpace(env[key]) == "" {
			missing = append(missing, key)
		}
	}
	if !countries.IsValid(env["SUPPLIER_COUNTRY"]) {
		missing = append(missing, "SUPPLIER_COUNTRY")
	}
	return missing
}

// databaseURLHasPassword reports whether a PostgreSQL connection string
// embeds a non-empty password, in URL form (postgres://user:pass@host/db,
// including multi-host lists) or key/value form (password=...). The
// provisioner builds DATABASE_URL from DATABASE_HOST even without a password,
// so a URL's presence alone does not prove credentials.
func databaseURLHasPassword(raw string) bool {
	raw = strings.TrimSpace(raw)
	scheme := strings.Index(raw, "://")
	if scheme < 0 {
		for _, field := range strings.Fields(raw) {
			if value, ok := strings.CutPrefix(field, "password="); ok && strings.Trim(value, `'`) != "" {
				return true
			}
		}
		return false
	}
	authority := raw[scheme+3:]
	if end := strings.IndexAny(authority, "/?"); end >= 0 {
		authority = authority[:end]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return false
	}
	_, password, ok := strings.Cut(authority[:at], ":")
	return ok && password != ""
}

// databaseURLHasHost reports whether a PostgreSQL connection string names a
// server, in URL form (postgres://user@host/db) or key/value form (host=...).
// The service process reads only DATABASE_URL, so the final env proves its
// database endpoint through the URL.
func databaseURLHasHost(raw string) bool {
	raw = strings.TrimSpace(raw)
	scheme := strings.Index(raw, "://")
	if scheme < 0 {
		for _, field := range strings.Fields(raw) {
			if value, ok := strings.CutPrefix(field, "host="); ok && strings.Trim(value, `'`) != "" {
				return true
			}
		}
		return false
	}
	authority := raw[scheme+3:]
	if end := strings.IndexAny(authority, "/?"); end >= 0 {
		authority = authority[:end]
	}
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	}
	if bracketed, ok := strings.CutPrefix(authority, "["); ok {
		host, _, _ := strings.Cut(bracketed, "]")
		return host != ""
	}
	host, _, _ := strings.Cut(authority, ":")
	return host != ""
}

func validateNavigatorProductionEnv(env map[string]string) error {
	fileKeys := []string{
		"NAVIGATOR_INTERNAL_CA_ROOT_CERT_FILE",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_FILE",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_FILE",
	}
	b64Keys := []string{
		"NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64",
	}

	allFileKeysPresent := true
	for _, key := range fileKeys {
		if strings.TrimSpace(env[key]) == "" {
			allFileKeysPresent = false
			break
		}
	}
	if allFileKeysPresent {
		return nil
	}

	allB64KeysPresent := true
	for _, key := range b64Keys {
		if strings.TrimSpace(env[key]) == "" {
			allB64KeysPresent = false
			break
		}
	}
	if allB64KeysPresent {
		return nil
	}

	return fmt.Errorf(
		"service navigator: non-dev deploy requires managed internal CA env vars via either files (%s) or base64 PEM envs (%s)",
		strings.Join(fileKeys, ", "),
		strings.Join(b64Keys, ", "),
	)
}

func normalizeServiceEnvVars(serviceID string, env map[string]string) {
	switch serviceID {
	case "livepeer-gateway":
		normalizeLivepeerEnvVars(env)
		applyLivepeerGatewayRuntimeDefaults(env)
		setEnvIfEmpty(env, "auth_webhook_url", "LIVEPEER_AUTH_WEBHOOK_URL")
		// Reached empty only on a development profile: production resolves the
		// gateway's cell Foghorn in buildServiceEnvVars or fails.
		if strings.TrimSpace(env["auth_webhook_url"]) == "" {
			env["auth_webhook_url"] = defaultLivepeerGatewayAuthWebhookURL
		}
	case "livepeer-signer":
		normalizeLivepeerEnvVars(env)
		applyLivepeerSignerRuntimeDefaults(env)
	}
}

func missingRequiredGeneratedEnv(manifest *inventory.Manifest, serviceID string, env map[string]string) []string {
	if isDevProfile(manifest) {
		return nil
	}
	requirements := topology.RequiredServiceEnv(serviceID)
	if len(requirements) == 0 {
		return nil
	}
	missing := make([]string, 0, len(requirements))
	for _, req := range requirements {
		if req.TargetServiceID != "" && !manifestServiceEnabledForDeploy(manifest, req.TargetServiceID) {
			continue
		}
		if strings.TrimSpace(env[req.EnvKey]) == "" {
			missing = append(missing, req.EnvKey)
		}
	}
	return missing
}

func manifestServiceEnabledForDeploy(manifest *inventory.Manifest, deploy string) bool {
	if manifest == nil || deploy == "" {
		return false
	}
	for _, configs := range []map[string]inventory.ServiceConfig{manifest.Services, manifest.Interfaces, manifest.Observability} {
		for name, svc := range configs {
			if serviceDeployMatches(name, svc, deploy) && svc.Enabled {
				return true
			}
		}
	}
	return false
}

// livepeerControllerByChainID holds the Livepeer Controller contract each chain
// resolves its protocol contracts through, keyed by chain ID. The addresses are
// go-livepeer's own network defaults (cmd/livepeer/starter configOptions for
// mainnet and arbitrum-one-mainnet); a chain without a protocol deployment there
// has no default.
var livepeerControllerByChainID = map[string]string{
	"1":     "0xf96d54e490317c557a967abfa5d6e33006be69b3",
	"42161": "0xD8E8328501E9645d16Cf49539efC04f734606ee4",
}

// renderNetworkObserverEnv derives the observer settings the platform already
// determines: the Controller of its chain, and trust in the Bridge hosts that
// relay external probers and forward each prober's source address. Explicit
// values win.
func renderNetworkObserverEnv(manifest *inventory.Manifest, env map[string]string) error {
	if strings.TrimSpace(env["LIVEPEER_CONTROLLER"]) == "" {
		chainID := strings.TrimSpace(env["LIVEPEER_NETWORK_ID"])
		if chainID == "" {
			chainID = networkObserverSchemaDefault("LIVEPEER_NETWORK_ID")
		}
		controller, ok := livepeerControllerByChainID[chainID]
		if !ok {
			return fmt.Errorf("service network-observer: Livepeer chain %q has no known Controller address; set LIVEPEER_CONTROLLER", chainID)
		}
		env["LIVEPEER_CONTROLLER"] = controller
	}
	if strings.TrimSpace(env["NETWORK_OBSERVER_TRUSTED_PROXY_CIDRS"]) == "" {
		if relays := bridgeMeshCIDRs(manifest); len(relays) > 0 {
			env["NETWORK_OBSERVER_TRUSTED_PROXY_CIDRS"] = strings.Join(relays, ",")
		}
	}
	if !isDevProfile(manifest) {
		if err := credentials.ValidateNetworkObserverSecret(env[credentials.NetworkObserverSecretKey]); err != nil {
			return fmt.Errorf("service network-observer: %w", err)
		}
	}
	return nil
}

// renderBridgeNetworkObservationEnv points Bridge at the manifest's observer:
// its mesh URL, its secret and namespace, and its tenant as the published
// scope. The observer records platform inventory, prober results and gateway
// telemetry under the cluster owner tenant, so its own tenant is the
// platform-operated dataset; tenant-owned clusters' gateways stay unpublished.
// Explicit Bridge values win.
func renderBridgeNetworkObservationEnv(manifest *inventory.Manifest, env map[string]string) error {
	name, observer, ok := declaredNetworkObserver(manifest)
	if !ok {
		return nil
	}
	for _, key := range []string{credentials.NetworkObserverSecretKey, "LIVEPEER_NETWORK_ID", "NETWORK_OBSERVER_ENVIRONMENT"} {
		if strings.TrimSpace(env[key]) == "" {
			if value := strings.TrimSpace(observer.Config[key]); value != "" {
				env[key] = value
			}
		}
	}
	if strings.TrimSpace(env["NETWORK_PUBLIC_TENANT_IDS"]) == "" {
		for _, tenant := range []string{observer.Config["NETWORK_OBSERVER_TENANT_ID"], env["NETWORK_OBSERVER_TENANT_ID"], env["SYSTEM_TENANT_ID"]} {
			if tenant = strings.TrimSpace(tenant); tenant != "" {
				env["NETWORK_PUBLIC_TENANT_IDS"] = tenant
				break
			}
		}
	}
	if strings.TrimSpace(env["NETWORK_OBSERVER_URL"]) == "" {
		observerURL, err := networkObserverMeshURL(manifest, name, observer)
		if err != nil {
			return fmt.Errorf("service bridge: %w", err)
		}
		env["NETWORK_OBSERVER_URL"] = observerURL
	}
	if !isDevProfile(manifest) {
		if err := credentials.ValidateNetworkObserverSecret(env[credentials.NetworkObserverSecretKey]); err != nil {
			return fmt.Errorf("service bridge: %w", err)
		}
	}
	return nil
}

// networkObserverMeshURL is the observer's address for mesh callers: its
// registered service alias, in the aggregator region it is pinned to, on the
// internal-CA HTTPS listener. Bridge verifies the leaf as
// network-observer.internal; the alias is only the route. Without the internal
// CA (a development manifest with no Navigator) only the plain listener exists.
func networkObserverMeshURL(manifest *inventory.Manifest, name string, observer inventory.ServiceConfig) (string, error) {
	alias := "network-observer"
	if topology.ServiceDependencyScope("bridge", "network-observer", "NETWORK_OBSERVER_URL") == topology.DNSScopeAggregatorRegion {
		if regional := aggregatorRegionAlias(manifest, "network-observer"); regional != "" {
			alias = regional
		}
	}
	if navigator, ok := manifest.Services["navigator"]; ok && navigator.Enabled {
		port := strings.TrimSpace(observer.Config["NETWORK_OBSERVER_INTERNAL_PORT"])
		if port == "" {
			port = networkObserverSchemaDefault("NETWORK_OBSERVER_INTERNAL_PORT")
		}
		return fmt.Sprintf("https://%s.internal:%s", alias, port), nil
	}
	port, err := resolvePort(name, observer)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("http://%s.internal:%d", alias, port), nil
}

// bridgeMeshCIDRs lists the mesh address of every host running Bridge, the
// peers the observer sees for relayed prober requests.
func bridgeMeshCIDRs(manifest *inventory.Manifest) []string {
	if manifest == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	for name, svc := range manifest.Services {
		if !svc.Enabled || !serviceDeployMatches(name, svc, "bridge") {
			continue
		}
		for _, hostName := range serviceHosts(svc) {
			host, ok := manifest.GetHost(hostName)
			if !ok || strings.TrimSpace(host.WireguardIP) == "" {
				continue
			}
			cidr := strings.TrimSpace(host.WireguardIP) + "/32"
			if _, dup := seen[cidr]; !dup {
				seen[cidr] = struct{}{}
				out = append(out, cidr)
			}
		}
	}
	sort.Strings(out)
	return out
}

// declaredNetworkObserver returns the manifest's enabled observer service.
// Every observer of one manifest serves the same namespace, so the first by
// name stands for all of them.
func declaredNetworkObserver(manifest *inventory.Manifest) (string, inventory.ServiceConfig, bool) {
	if manifest == nil {
		return "", inventory.ServiceConfig{}, false
	}
	names := make([]string, 0, len(manifest.Services))
	for name, svc := range manifest.Services {
		if svc.Enabled && serviceDeployMatches(name, svc, "network-observer") {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "", inventory.ServiceConfig{}, false
	}
	sort.Strings(names)
	return names[0], manifest.Services[names[0]], true
}

func networkObserverSchemaDefault(key string) string {
	schema, err := configschema.Load()
	if err != nil {
		return ""
	}
	value, _ := schema.Default("network-observer", key)
	return value
}

// applyNetworkObservationNamespace renders the network-observation namespace
// every producer and reader of one deployment must share. The environment is
// the manifest profile, so a staging cluster's gateways, coordinator and Bridge
// keep their observations apart from production's. A gateway's network is the
// chain ID of the Livepeer network it runs on (its `network` flag); offchain
// gateways observe no chain and report chain ID 0, as go-livepeer records for
// an offchain node. Values already set by an env file or service config win.
func applyNetworkObservationNamespace(manifest *inventory.Manifest, serviceID string, env map[string]string) error {
	switch serviceID {
	case "network-observer", "bridge":
		if strings.TrimSpace(env["NETWORK_OBSERVER_ENVIRONMENT"]) == "" {
			env["NETWORK_OBSERVER_ENVIRONMENT"] = networkObservationEnvironment(manifest)
		}
	case "livepeer-gateway":
		if strings.TrimSpace(env["FRAMEWORKS_ENVIRONMENT"]) == "" {
			env["FRAMEWORKS_ENVIRONMENT"] = networkObservationEnvironment(manifest)
		}
		if strings.TrimSpace(env["FRAMEWORKS_NETWORK_ID"]) == "" {
			chainID, ok := livepeerNetworkChainID(env["network"])
			if !ok {
				return fmt.Errorf("service livepeer-gateway: Livepeer network %q has no known chain ID for gateway telemetry; set FRAMEWORKS_NETWORK_ID to the chain ID of its eth_url", env["network"])
			}
			env["FRAMEWORKS_NETWORK_ID"] = chainID
		}
	}
	return nil
}

func networkObservationEnvironment(manifest *inventory.Manifest) string {
	profile := ""
	if manifest != nil {
		profile = strings.ToLower(strings.TrimSpace(manifest.Profile))
	}
	switch profile {
	case "":
		return "production"
	case "dev":
		return "development"
	default:
		return profile
	}
}

// livepeerNetworkChainID maps the go-livepeer network names the gateway can
// run on to their chain IDs. An empty network flag is not rendered, and
// go-livepeer then runs offchain.
func livepeerNetworkChainID(network string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(network)) {
	case "arbitrum-one-mainnet":
		return "42161", true
	case "arbitrum-sepolia":
		return "421614", true
	case "mainnet":
		return "1", true
	case "", "offchain":
		return "0", true
	default:
		return "", false
	}
}

func applyLivepeerGatewayRuntimeDefaults(env map[string]string) {
	defaults := map[string]string{
		"network":             "arbitrum-one-mainnet",
		"http_addr":           loopbackAddr(servicedefs.Services["livepeer-gateway"].DefaultPort),
		"http_ingest":         "true",
		"cli_addr":            loopbackAddr(servicedefs.LivepeerGatewayCLIPort),
		"trusted_proxy_cidrs": "127.0.0.1/32,::1/128",
		// go-livepeer normalizes an empty RTMP address to 127.0.0.1:1935.
		// Mist owns 1935 on media nodes, so keep the gateway's unused RTMP
		// listener on a separate loopback-only port.
		"rtmp_addr":              loopbackAddr(servicedefs.LivepeerGatewayRTMPPort),
		"max_sessions":           "500",
		"max_price_per_unit":     "1200",
		"pixels_per_unit":        "1",
		"max_ticket_ev":          "3000000000000",
		"deposit_multiplier":     "1",
		"block_polling_interval": "20",
		"monitor":                "true",
	}
	for key, value := range defaults {
		if _, ok := env[key]; !ok {
			env[key] = value
		}
	}
}

func applyLivepeerSignerRuntimeDefaults(env map[string]string) {
	if _, ok := env["cli_addr"]; !ok {
		env["cli_addr"] = loopbackAddr(servicedefs.LivepeerSignerCLIPort)
	}
}

// loopbackAddr is 127.0.0.1:port.
func loopbackAddr(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

func applyLivepeerRPCPool(env map[string]string, index int) {
	if strings.TrimSpace(env["eth_url"]) != "" || strings.TrimSpace(env["LIVEPEER_ETH_URL"]) != "" {
		return
	}
	for _, key := range livepeerRPCPoolEnvKeys(env) {
		urls := splitLivepeerRPCURLs(env[key])
		if len(urls) == 0 {
			continue
		}
		if index < 0 {
			index = 0
		}
		env["eth_url"] = urls[index%len(urls)]
		return
	}
}

func livepeerRPCPoolEnvKeys(env map[string]string) []string {
	keys := []string{"eth_urls", "LIVEPEER_ETH_URLS"}
	switch strings.ToLower(strings.TrimSpace(env["network"])) {
	case "", "arbitrum", "arbitrum-mainnet", "arbitrum-one-mainnet":
		return append(keys, "ARBITRUM_RPC_ENDPOINTS")
	case "arbitrum-sepolia":
		return append(keys, "ARBITRUM_SEPOLIA_RPC_ENDPOINTS")
	case "base", "base-mainnet":
		return append(keys, "BASE_RPC_ENDPOINTS")
	case "base-sepolia":
		return append(keys, "BASE_SEPOLIA_RPC_ENDPOINTS")
	case "ethereum", "ethereum-mainnet", "mainnet":
		return append(keys, "ETH_RPC_ENDPOINTS")
	default:
		return keys
	}
}

func splitLivepeerRPCURLs(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == '\t' || r == ' '
	})
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if value := strings.TrimSpace(field); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func livepeerServiceHostIndex(task *orchestrator.Task, manifest *inventory.Manifest) int {
	if task == nil || manifest == nil {
		return 0
	}
	svc, ok := manifest.Services[task.ServiceID]
	if !ok {
		return 0
	}
	for i, host := range serviceHosts(svc) {
		if host == task.Host {
			return i
		}
	}
	return 0
}

func removeNavigatorInternalCAEnv(env map[string]string) {
	for key := range env {
		if strings.HasPrefix(key, "NAVIGATOR_INTERNAL_CA_") {
			delete(env, key)
		}
	}
}

// removeInfraOnlyEnv drops the shared secrets that configure data-plane
// infrastructure, so a service host never holds the material to authenticate
// as another principal.
func removeInfraOnlyEnv(env map[string]string) {
	for key := range env {
		if credentials.IsInfraOnlySecret(key) {
			delete(env, key)
		}
	}
}

func removeBootstrapOnlyEnv(env map[string]string) {
	for _, key := range []string{
		"PLATFORM_ADMIN_PASSWORD",
		"BOOTSTRAP_ADMIN_PASSWORD",
		"ADMIN_PASSWORD",
	} {
		delete(env, key)
	}
}

func manifestTaskRegion(manifest *inventory.Manifest, task *orchestrator.Task) string {
	if manifest == nil || task == nil {
		return ""
	}
	if task.Host != "" {
		if region := manifestHostRegion(manifest, task.Host); region != "" {
			return region
		}
	}
	if task.ClusterID != "" {
		if cluster, ok := manifest.Clusters[task.ClusterID]; ok {
			return strings.TrimSpace(cluster.Region)
		}
	}
	return ""
}

func manifestHostRegion(manifest *inventory.Manifest, hostName string) string {
	if manifest == nil || hostName == "" {
		return ""
	}
	host, ok := manifest.Hosts[hostName]
	if !ok {
		return ""
	}
	if region := strings.TrimSpace(host.Labels["region"]); region != "" {
		return region
	}
	clusterID := strings.TrimSpace(host.Cluster)
	if clusterID == "" {
		return ""
	}
	if cluster, ok := manifest.Clusters[clusterID]; ok {
		return strings.TrimSpace(cluster.Region)
	}
	return ""
}

var defaultLivepeerGatewayAuthWebhookURL = "http://" + net.JoinHostPort("foghorn.internal", strconv.Itoa(servicedefs.Services["foghorn"].DefaultPort)) + "/webhooks/livepeer/auth"

// servicesByDeploy returns every Services entry whose Deploy slug matches,
// including entries that omit Deploy and rely on the manifest key being the
// canonical slug (foghorn, chandler, ...).
func servicesByDeploy(manifest *inventory.Manifest, slug string) []inventory.ServiceConfig {
	if manifest == nil {
		return nil
	}
	out := []inventory.ServiceConfig{}
	for name, svc := range manifest.Services {
		if svc.Deploy == slug || (svc.Deploy == "" && name == slug) {
			out = append(out, svc)
		}
	}
	return out
}

func serviceConfigForTask(configs map[string]inventory.ServiceConfig, task *orchestrator.Task) (string, inventory.ServiceConfig, bool) {
	if task == nil {
		return "", inventory.ServiceConfig{}, false
	}
	if svc, ok := configs[task.ServiceID]; ok {
		return task.ServiceID, svc, true
	}
	return serviceConfigForDeploy(configs, task.Type, task.ClusterID, task.Host)
}

func serviceConfigForDeploy(configs map[string]inventory.ServiceConfig, deploy, clusterID, hostName string) (string, inventory.ServiceConfig, bool) {
	bestName := ""
	bestScore := -1
	var best inventory.ServiceConfig
	for name, svc := range configs {
		if !serviceDeployMatches(name, svc, deploy) {
			continue
		}
		score, ok := servicePlacementScore(svc, clusterID, hostName)
		if !ok {
			continue
		}
		if score > bestScore || (score == bestScore && (bestName == "" || name < bestName)) {
			bestName = name
			best = svc
			bestScore = score
		}
	}
	if bestScore < 0 {
		return "", inventory.ServiceConfig{}, false
	}
	return bestName, best, true
}

func serviceConfigForDependency(configs map[string]inventory.ServiceConfig, deploy, clusterID, hostName string) (string, inventory.ServiceConfig, bool) {
	if name, svc, ok := serviceConfigForDeploy(configs, deploy, clusterID, hostName); ok {
		if svc.Enabled {
			return name, svc, true
		}
	}

	bestName := ""
	bestScore := -1
	var best inventory.ServiceConfig
	for name, svc := range configs {
		if !serviceDeployMatches(name, svc, deploy) || !svc.Enabled {
			continue
		}
		score := 0
		if svc.Cluster == "" && len(svc.Clusters) == 0 {
			score += 20
		}
		if len(serviceHosts(svc)) == 0 {
			score += 10
		}
		if score > bestScore || (score == bestScore && (bestName == "" || name < bestName)) {
			bestName = name
			best = svc
			bestScore = score
		}
	}
	if bestScore < 0 {
		return "", inventory.ServiceConfig{}, false
	}
	return bestName, best, true
}

func serviceDeployMatches(name string, svc inventory.ServiceConfig, deploy string) bool {
	return svc.Deploy == deploy || (svc.Deploy == "" && name == deploy)
}

func servicePlacementScore(svc inventory.ServiceConfig, clusterID, hostName string) (int, bool) {
	score := 0
	if clusterID != "" {
		if svc.Cluster == clusterID {
			score += 20
		} else if slices.Contains(svc.Clusters, clusterID) {
			score += 19
		} else if svc.Cluster != "" || len(svc.Clusters) > 0 {
			return 0, false
		}
	}
	hosts := serviceHosts(svc)
	if hostName != "" && len(hosts) > 0 {
		if slices.Contains(hosts, hostName) {
			score += 10
		} else {
			return 0, false
		}
	}
	return score, true
}

// foghornForCluster returns the Foghorn service entry assigned to the given
// media cluster, or false when none matches. With M:N service split each
// regional Foghorn (foghorn-eu / foghorn-us) deploys the same binary against
// a different cluster, so the lookup keys on Cluster/Clusters.
func foghornForCluster(manifest *inventory.Manifest, clusterID string) (inventory.ServiceConfig, bool) {
	if manifest == nil {
		return inventory.ServiceConfig{}, false
	}
	_, svc, ok := serviceConfigForDeploy(manifest.Services, "foghorn", clusterID, "")
	if !ok || !svc.Enabled {
		return inventory.ServiceConfig{}, false
	}
	return svc, true
}

// livepeerGatewayAuthWebhookURLs returns the auth webhook of the Foghorn
// serving the gateway's own cluster, addressed by the mesh name of one Foghorn
// replica, and the cell's other replicas as the webhooks go-livepeer asks when
// that one gives no answer. A gateway on a host that runs a replica uses that
// replica first, so the gateway and its webhook share one failure domain. A
// replica is addressed by its own host name because go-livepeer dials the
// webhook with a 2 s budget, which Go spends on the first A record of a
// multi-record name, and Privateer service names are static and span every
// cell; the ordered list, not a shared name, carries the failover.
func livepeerGatewayAuthWebhookURLs(manifest *inventory.Manifest, clusterID, gatewayHost string) (string, []string, error) {
	foghornSvc, ok := foghornForCluster(manifest, clusterID)
	if !ok {
		return "", nil, fmt.Errorf("service livepeer-gateway: no enabled Foghorn serves cluster %q, so its auth webhook cannot be resolved; set auth_webhook_url explicitly", clusterID)
	}
	hostNames := foghornReplicasForGateway(foghornSvc, gatewayHost)
	if len(hostNames) == 0 {
		return "", nil, fmt.Errorf("service livepeer-gateway: the Foghorn serving cluster %q has no host", clusterID)
	}
	port := foghornSvc.Port
	if port == 0 {
		port = defaultPort("foghorn")
	}
	urls := make([]string, 0, len(hostNames))
	for _, hostName := range hostNames {
		meshHost := manifestMeshHostname(manifest, hostName)
		if meshHost == "" {
			return "", nil, fmt.Errorf("service livepeer-gateway: Foghorn host %q for cluster %q is not a manifest host with a mesh name", hostName, clusterID)
		}
		urls = append(urls, fmt.Sprintf("http://%s:%d/webhooks/livepeer/auth", meshHost, port))
	}
	return urls[0], urls[1:], nil
}

// foghornReplicasForGateway orders the Foghorn hosts a gateway on gatewayHost
// calls: first the replica on that host when there is one, otherwise a replica
// chosen by a hash of the gateway host, then the others in manifest order from
// there. Renders are stable, and gateways on different hosts spread both their
// first and their later choices across the replicas.
func foghornReplicasForGateway(foghornSvc inventory.ServiceConfig, gatewayHost string) []string {
	var hosts []string
	for _, h := range serviceHosts(foghornSvc) {
		if h != "" && !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	first := slices.Index(hosts, gatewayHost)
	if first < 0 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(gatewayHost))
		first = int(h.Sum32() % uint32(len(hosts)))
	}
	return append(slices.Clone(hosts[first:]), hosts[:first]...)
}

// chandlerForCluster returns the Chandler service entry assigned to the
// given media cluster, or false when none matches.
func chandlerForCluster(manifest *inventory.Manifest, clusterID string) (inventory.ServiceConfig, bool) {
	if manifest == nil {
		return inventory.ServiceConfig{}, false
	}
	_, svc, ok := serviceConfigForDeploy(manifest.Services, "chandler", clusterID, "")
	if !ok || !svc.Enabled {
		return inventory.ServiceConfig{}, false
	}
	return svc, true
}

func anyClusterRunsLivepeerGateway(manifest *inventory.Manifest) bool {
	return len(servicesByDeploy(manifest, "livepeer-gateway")) > 0
}

func normalizeLivepeerEnvVars(env map[string]string) {
	setEnvIfEmpty(env, "eth_url", livepeerRPCEnvKeys(env)...)
	setEnvIfEmpty(env, "eth_acct_addr", "LIVEPEER_ETH_ACCT_ADDR")
	setEnvIfEmpty(env, "orch_webhook_url", "LIVEPEER_ORCH_WEBHOOK_URL")
	setEnvIfEmpty(env, "remote_signer_url", "LIVEPEER_REMOTE_SIGNER_URL")
	setEnvIfEmpty(env, "remote_signer_headers", "LIVEPEER_REMOTE_SIGNER_HEADERS")
	setEnvIfEmpty(env, "remote_signer_webhook_url", "LIVEPEER_REMOTE_SIGNER_WEBHOOK_URL")
	setEnvIfEmpty(env, "remote_signer_webhook_headers", "LIVEPEER_REMOTE_SIGNER_WEBHOOK_HEADERS")
	setEnvIfEmpty(env, "auth_webhook_url", "LIVEPEER_AUTH_WEBHOOK_URL")
	setEnvIfEmpty(env, "trusted_proxy_cidrs", "LIVEPEER_TRUSTED_PROXY_CIDRS")
	setEnvIfEmpty(env, "enable_cli_tx_routes", "LIVEPEER_ENABLE_CLI_TX_ROUTES")
}

func validateLivepeerProductionEnv(manifest *inventory.Manifest, task *orchestrator.Task, serviceID string, env map[string]string) error {
	if isDevProfile(manifest) || (serviceID != "livepeer-gateway" && serviceID != "livepeer-signer") {
		return nil
	}
	for _, key := range []string{"cli_addr"} {
		if !isLoopbackBindAddress(env[key]) {
			return fmt.Errorf("service %s: non-dev deploy requires %s to bind loopback", serviceID, key)
		}
	}
	if serviceID == "livepeer-signer" {
		if strings.TrimSpace(env["keystore_path"]) == "" && strings.TrimSpace(env["LIVEPEER_ETH_KEYSTORE_B64"]) == "" {
			return fmt.Errorf("service livepeer-signer: non-dev deploy requires a local keystore")
		}
		if strings.TrimSpace(env["eth_password"]) == "" && strings.TrimSpace(env["LIVEPEER_ETH_KEYSTORE_PASSWORD"]) == "" {
			return fmt.Errorf("service livepeer-signer: non-dev deploy requires a keystore password")
		}
		if strings.TrimSpace(env["eth_url"]) == "" {
			return fmt.Errorf("service livepeer-signer: non-dev deploy requires eth_url")
		}
		if truthyLivepeerSetting(env["remote_signer_allow_no_auth"]) {
			return fmt.Errorf("service livepeer-signer: remote_signer_allow_no_auth is forbidden")
		}
		httpHost, _, err := net.SplitHostPort(strings.TrimSpace(env["http_addr"]))
		if err != nil || net.ParseIP(strings.Trim(httpHost, "[]")) == nil || net.ParseIP(strings.Trim(httpHost, "[]")).IsUnspecified() {
			return fmt.Errorf("service livepeer-signer: non-dev deploy requires http_addr to bind an explicit address")
		}
		if strings.TrimSpace(env["remote_signer_webhook_url"]) == "" {
			if task == nil || task.Host == "" {
				return fmt.Errorf("service livepeer-signer: cannot verify http_addr without an assigned host")
			}
			host, ok := manifest.GetHost(task.Host)
			if !ok || strings.TrimSpace(host.WireguardIP) == "" || strings.Trim(httpHost, "[]") != strings.TrimSpace(host.WireguardIP) {
				return fmt.Errorf("service livepeer-signer: http_addr must bind the assigned host wireguard_ip unless remote_signer_webhook_url is configured")
			}
		}
		return nil
	}
	if !isLoopbackBindAddress(env["http_addr"]) {
		return fmt.Errorf("service livepeer-gateway: non-dev deploy requires http_addr to bind loopback behind the media_ingest proxy")
	}
	if strings.TrimSpace(env["eth_acct_addr"]) == "" {
		return fmt.Errorf("service livepeer-gateway: non-dev deploy requires eth_acct_addr")
	}
	if strings.TrimSpace(env["keystore_path"]) == "" && strings.TrimSpace(env["LIVEPEER_ETH_KEYSTORE_B64"]) == "" {
		return fmt.Errorf("service livepeer-gateway: non-dev deploy requires a local keystore")
	}
	if strings.TrimSpace(env["remote_signer_url"]) != "" {
		return fmt.Errorf("service livepeer-gateway: remote_signer_url is not supported for transcode gateways until remote ticket-batch signing is implemented")
	}
	if strings.TrimSpace(env["auth_webhook_url"]) == "" {
		return fmt.Errorf("service livepeer-gateway: non-dev deploy requires auth_webhook_url")
	}
	if truthyLivepeerSetting(env["remote_signer_allow_no_auth"]) {
		return fmt.Errorf("service livepeer-gateway: remote_signer_allow_no_auth is forbidden")
	}
	for _, cidr := range strings.Split(env["trusted_proxy_cidrs"], ",") {
		_, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
		if err != nil || network == nil || !network.IP.IsLoopback() {
			return fmt.Errorf("service livepeer-gateway: trusted_proxy_cidrs must contain only loopback proxies")
		}
	}
	return nil
}

func isLoopbackBindAddress(value string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	host = strings.Trim(host, "[]")
	return strings.EqualFold(host, "localhost") || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
}

func truthyLivepeerSetting(value string) bool {
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	return err == nil && parsed
}

func validateGatewayMeshCoverage(manifest *inventory.Manifest) error {
	services := append(servicesByDeploy(manifest, "livepeer-gateway"), servicesByDeploy(manifest, "livepeer-signer")...)
	if len(services) == 0 {
		return nil
	}

	privateerSvc, ok := manifest.Services["privateer"]
	if !ok || !privateerSvc.Enabled {
		return fmt.Errorf("livepeer services require privateer coverage")
	}

	privateerHosts := make(map[string]struct{})
	for _, hostName := range orchestrator.EffectivePrivateerHostsForManifest(privateerSvc, manifest) {
		privateerHosts[hostName] = struct{}{}
	}

	for _, livepeerSvc := range services {
		if !livepeerSvc.Enabled {
			continue
		}
		var serviceHosts []string
		if len(livepeerSvc.Hosts) > 0 {
			serviceHosts = livepeerSvc.Hosts
		} else if livepeerSvc.Host != "" {
			serviceHosts = []string{livepeerSvc.Host}
		}
		for _, hostName := range serviceHosts {
			if _, ok := privateerHosts[hostName]; !ok {
				return fmt.Errorf("livepeer service host %q is not covered by privateer", hostName)
			}
		}
	}

	return nil
}

func validateInternalGRPCTLSCoverage(manifest *inventory.Manifest) error {
	internalHosts := make(map[string][]string)
	for serviceName, svc := range manifest.Services {
		if !svc.Enabled || !usesInternalGRPCLeaf(serviceName) {
			continue
		}
		for _, hostName := range serviceHosts(svc) {
			internalHosts[hostName] = append(internalHosts[hostName], serviceName)
		}
	}
	if len(internalHosts) == 0 {
		return nil
	}

	navigatorSvc, ok := manifest.Services["navigator"]
	if !ok || !navigatorSvc.Enabled {
		return fmt.Errorf("internal gRPC TLS requires navigator to issue CA bundles and service leaf certificates")
	}

	privateerSvc, ok := manifest.Services["privateer"]
	if !ok || !privateerSvc.Enabled {
		return fmt.Errorf("internal gRPC TLS requires privateer so nodes receive /etc/frameworks/pki materials")
	}

	privateerHosts := make(map[string]struct{})
	for _, hostName := range orchestrator.EffectivePrivateerHostsForManifest(privateerSvc, manifest) {
		privateerHosts[hostName] = struct{}{}
	}

	for hostName, services := range internalHosts {
		if _, ok := privateerHosts[hostName]; ok {
			continue
		}
		sort.Strings(services)
		return fmt.Errorf("host %q runs internal gRPC services %s but is not covered by privateer", hostName, strings.Join(services, ", "))
	}

	return nil
}

func serviceHosts(svc inventory.ServiceConfig) []string {
	if len(svc.Hosts) > 0 {
		return svc.Hosts
	}
	if svc.Host != "" {
		return []string{svc.Host}
	}
	return nil
}

func chandlerInternalURLs(manifest *inventory.Manifest, svc inventory.ServiceConfig) []string {
	port := svc.Port
	if port == 0 {
		port = defaultPort("chandler")
	}

	hosts := serviceHosts(svc)
	if len(hosts) == 0 {
		return []string{fmt.Sprintf("http://chandler.internal:%d", port)}
	}

	urls := make([]string, 0, len(hosts))
	seen := make(map[string]bool, len(hosts))
	for _, hostName := range hosts {
		meshHost := manifestMeshHostname(manifest, hostName)
		if meshHost == "" {
			continue
		}
		url := fmt.Sprintf("http://%s:%d", meshHost, port)
		if seen[url] {
			continue
		}
		seen[url] = true
		urls = append(urls, url)
	}
	if len(urls) == 0 {
		return []string{fmt.Sprintf("http://chandler.internal:%d", port)}
	}
	return urls
}

func gatewayMCPURLs(manifest *inventory.Manifest, task *orchestrator.Task) []string {
	if manifest == nil {
		return nil
	}
	type candidate struct {
		url    string
		region string
	}
	var candidates []candidate
	for _, svc := range servicesByDeploy(manifest, "bridge") {
		if !svc.Enabled {
			continue
		}
		port := svc.Port
		if port == 0 {
			port = defaultPort("bridge")
		}
		for _, hostName := range serviceHosts(svc) {
			if hostName != "" {
				candidates = append(candidates, candidate{
					url:    fmt.Sprintf("http://%s.internal:%d/mcp", hostName, port),
					region: manifestHostRegion(manifest, hostName),
				})
			}
		}
	}
	preferredRegion := manifestTaskRegion(manifest, task)
	sort.SliceStable(candidates, func(i, j int) bool {
		iPreferred := preferredRegion != "" && candidates[i].region == preferredRegion
		jPreferred := preferredRegion != "" && candidates[j].region == preferredRegion
		if iPreferred != jPreferred {
			return iPreferred
		}
		return candidates[i].url < candidates[j].url
	})
	urls := make([]string, 0, len(candidates))
	for _, c := range candidates {
		urls = append(urls, c.url)
	}
	return sortedUniqueStringsPreservingOrder(urls)
}

func sortedUniqueStringsPreservingOrder(values []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func portFromBindAddr(raw string, fallback int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if strings.HasPrefix(raw, ":") {
		if port, err := strconv.Atoi(strings.TrimPrefix(raw, ":")); err == nil && port > 0 {
			return port
		}
		return fallback
	}
	if _, portStr, err := net.SplitHostPort(raw); err == nil {
		if port, convErr := strconv.Atoi(portStr); convErr == nil && port > 0 {
			return port
		}
	}
	if port, err := strconv.Atoi(raw); err == nil && port > 0 {
		return port
	}
	return fallback
}

func livepeerRPCEnvKeys(env map[string]string) []string {
	keys := []string{"LIVEPEER_ETH_URL"}

	switch strings.ToLower(strings.TrimSpace(env["network"])) {
	case "", "arbitrum", "arbitrum-mainnet", "arbitrum-one-mainnet":
		return append(keys, "ARBITRUM_RPC_ENDPOINT")
	case "arbitrum-sepolia":
		return append(keys, "ARBITRUM_SEPOLIA_RPC_ENDPOINT")
	case "base", "base-mainnet":
		return append(keys, "BASE_RPC_ENDPOINT")
	case "base-sepolia":
		return append(keys, "BASE_SEPOLIA_RPC_ENDPOINT")
	case "ethereum", "ethereum-mainnet", "mainnet":
		return append(keys, "ETH_RPC_ENDPOINT")
	default:
		return keys
	}
}

func setEnvIfEmpty(env map[string]string, target string, sourceKeys ...string) {
	if strings.TrimSpace(env[target]) != "" {
		return
	}

	for _, key := range sourceKeys {
		if v := strings.TrimSpace(env[key]); v != "" {
			env[target] = v
			return
		}
	}
}

func firstNonEmptyEnv(env map[string]string, keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(env[key]); v != "" {
			return v
		}
	}
	return ""
}

func envNameToken(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(name)) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('_')
	}
	return strings.Trim(b.String(), "_")
}

// loadEnvFile reads a KEY=VALUE env file and merges values into the target map.
// Lines starting with # and empty lines are skipped. Later values overwrite earlier ones.
// SOPS-encrypted files are decrypted transparently using age keys.
func loadEnvFile(path string, target map[string]string) error {
	data, err := fwsops.DecryptFileIfEncrypted(path, "")
	if err != nil {
		return fmt.Errorf("env file %s: %w", path, err)
	}

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k := strings.TrimSpace(key)
		v := strings.TrimSpace(value)
		if prev, exists := target[k]; exists && prev != v {
			fmt.Printf("    env override: %s changed by %s\n", k, filepath.Base(path))
		}
		target[k] = v
	}
	return nil
}

// verifyMeshHealth checks that Privateer is running and the rendered mesh
// policy was actually applied on privateer hosts.
// Called as a gate between Privateer provisioning and application service provisioning.
func verifyMeshHealth(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, pool *ssh.Pool, privateerHosts []string) error {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "  Verifying mesh health on %d privateer host(s)...\n", len(privateerHosts))

	base := provisioner.NewBaseProvisioner("mesh-verify", pool)
	meshIPs := make(map[string]string, len(privateerHosts))
	for _, hostName := range privateerHosts {
		if ip := manifest.MeshAddress(hostName); net.ParseIP(ip) != nil {
			meshIPs[hostName] = ip
		}
	}

	// Every host answers the whole gate in one command (mesh_health.go), and
	// the hosts are asked at once.
	type hostResult struct {
		resolved string
		problems []string
	}
	results := make([]hostResult, len(privateerHosts))
	slots := make(chan struct{}, meshProbeConcurrency)
	var wg sync.WaitGroup
	for i, hostName := range privateerHosts {
		hostInfo, ok := manifest.Hosts[hostName]
		if !ok {
			results[i].problems = []string{fmt.Sprintf("%s: not found in manifest", hostName)}
			continue
		}
		expectedPeers := privateerExpectedPeerIPs(manifest, hostName)
		routedPeers := make(map[string]string, len(meshIPs))
		for peerName, peerIP := range meshIPs {
			if peerName != hostName {
				routedPeers[peerName] = peerIP
			}
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			script := meshProbeScript(len(expectedPeers) > 0, slices.Sorted(maps.Values(routedPeers)))
			result, err := base.RunCommand(ctx, hostInfo, script)
			if err != nil {
				results[i].problems = []string{fmt.Sprintf("%s: SSH failed: %v", hostName, err)}
				return
			}
			probe := parseMeshProbe(result.Stdout)
			results[i] = hostResult{resolved: probe.Resolved, problems: meshProbeProblems(hostName, probe, expectedPeers, routedPeers)}
		})
	}
	wg.Wait()

	var failures []string
	for i, hostName := range privateerHosts {
		fmt.Fprintf(out, "    Checking %s (%s)...\n", hostName, manifest.Hosts[hostName].ExternalIP)
		if len(results[i].problems) > 0 {
			failures = append(failures, results[i].problems...)
			continue
		}
		ux.Success(out, fmt.Sprintf("privateer active, system resolver maps quartermaster.internal to %s", results[i].resolved))
	}

	if len(failures) > 0 {
		return fmt.Errorf("mesh health check failed on %d host(s):\n  %s", len(failures), strings.Join(failures, "\n  "))
	}

	ux.Success(out, "Mesh healthy on all privateer hosts")
	return nil
}

func meshAllowedIPsCommand() string {
	return `if [ "$(id -u)" = 0 ]; then wg show wg0 allowed-ips; else sudo -n wg show wg0 allowed-ips; fi`
}

func privateerExpectedPeerIPs(manifest *inventory.Manifest, hostName string) map[string]string {
	out := map[string]string{}
	for _, peer := range buildPrivateerStaticPeers(manifest, hostName) {
		name, nameOK := peer["name"].(string)
		allowed, allowedOK := peer["allowed_ips"].([]string)
		if !nameOK || !allowedOK {
			continue
		}
		if name == "" || len(allowed) == 0 {
			continue
		}
		ip := strings.TrimSuffix(allowed[0], "/32")
		if net.ParseIP(ip) == nil {
			continue
		}
		out[name] = ip
	}
	return out
}

func verifyQuartermasterMeshReachability(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, pool *ssh.Pool) error {
	privateerSvc, ok := manifest.Services["privateer"]
	if !ok || !privateerSvc.Enabled {
		return nil
	}
	qmSvc, ok := manifest.Services["quartermaster"]
	if !ok || !qmSvc.Enabled {
		return nil
	}
	qmPort := defaultGRPCPort("quartermaster")
	if qmSvc.GRPCPort != 0 {
		qmPort = qmSvc.GRPCPort
	}
	// Privateer fails over across every replica, so each one must be reachable
	// from every mesh host, or a replica outage strands the hosts that can
	// only reach it.
	var qmIPs []string
	for _, qmHostName := range orchestrator.ServiceHosts(qmSvc) {
		qmIP := manifest.MeshAddress(qmHostName)
		if net.ParseIP(qmIP) == nil {
			return fmt.Errorf("quartermaster host %q has no mesh IP", qmHostName)
		}
		qmIPs = append(qmIPs, qmIP)
	}
	if len(qmIPs) == 0 {
		return fmt.Errorf("quartermaster has no host in the manifest")
	}

	hosts := orchestrator.EffectivePrivateerHostsForManifest(privateerSvc, manifest)
	fmt.Fprintf(cmd.OutOrStdout(), "  Verifying Quartermaster mesh reachability (%d replica(s)) on %d privateer host(s)...\n", len(qmIPs), len(hosts))
	base := provisioner.NewBaseProvisioner("quartermaster-mesh-verify", pool)
	var failures []string
	for index, hostName := range hosts {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("quartermaster mesh reachability timed out after checking %d of %d privateer hosts: %w", index, len(hosts), err)
		}
		hostInfo, ok := manifest.Hosts[hostName]
		if !ok {
			failures = append(failures, fmt.Sprintf("%s: not found in manifest", hostName))
			continue
		}
		for _, qmIP := range qmIPs {
			cmdText := fmt.Sprintf("if command -v nc >/dev/null 2>&1; then nc -vz -w 3 %[1]s %[2]d; elif command -v timeout >/dev/null 2>&1 && command -v bash >/dev/null 2>&1; then timeout 4 bash -c 'cat < /dev/null > /dev/tcp/%[1]s/%[2]d'; else echo 'missing TCP probe tool: install nc or provide bash+timeout'; exit 127; fi", qmIP, qmPort)
			hostCtx, hostCancel := context.WithTimeout(ctx, 10*time.Second)
			result, err := base.RunCommand(hostCtx, hostInfo, cmdText)
			hostCancel()
			if err != nil {
				detail := strings.TrimSpace(routeResultOutput(result))
				if detail == "" {
					detail = err.Error()
				}
				failures = append(failures, fmt.Sprintf("%s: cannot reach quartermaster %s:%d over mesh: %s", hostName, qmIP, qmPort, detail))
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d check(s) failed:\n  %s", len(failures), strings.Join(failures, "\n  "))
	}
	ux.Success(cmd.OutOrStdout(), fmt.Sprintf("Quartermaster reachable at %s (port %d) from all privateer hosts", strings.Join(qmIPs, ", "), qmPort))
	return nil
}

func verifyKafkaControllerMesh(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, pool *ssh.Pool) error {
	if manifest == nil || manifest.Infrastructure.Kafka == nil || !manifest.Infrastructure.Kafka.Enabled || len(manifest.Infrastructure.Kafka.Controllers) == 0 {
		return nil
	}
	controllers := manifest.Infrastructure.Kafka.Controllers
	fmt.Fprintf(cmd.OutOrStdout(), "  Verifying Kafka controller mesh on %d controller(s)...\n", len(controllers))

	base := provisioner.NewBaseProvisioner("kafka-controller-mesh-verify", pool)
	var failures []string
	for _, source := range controllers {
		sourceHost, ok := manifest.Hosts[source.Host]
		if !ok {
			failures = append(failures, fmt.Sprintf("%s: source host not found", source.Host))
			continue
		}
		for _, target := range controllers {
			if source.Host == target.Host {
				continue
			}
			targetIP := manifest.MeshAddress(target.Host)
			targetPort := target.Port
			if targetPort == 0 {
				targetPort = servicedefs.KafkaControllerPort
			}
			checkCmd := fmt.Sprintf("timeout 3 bash -lc ':</dev/tcp/%s/%d'", targetIP, targetPort)
			result, err := base.RunCommand(ctx, sourceHost, checkCmd)
			if err != nil {
				detail := strings.TrimSpace(routeResultOutput(result))
				if detail == "" {
					detail = err.Error()
				}
				failures = append(failures, fmt.Sprintf("%s -> %s (%s:%d): %s", source.Host, target.Host, targetIP, targetPort, detail))
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("controller overlay TCP failed:\n  %s", strings.Join(failures, "\n  "))
	}
	ux.Success(cmd.OutOrStdout(), "Kafka controllers reachable over mesh")
	return nil
}

func routeResultOutput(result *ssh.CommandResult) string {
	if result == nil {
		return ""
	}
	return strings.TrimSpace(strings.Join([]string{result.Stdout, result.Stderr}, "\n"))
}
