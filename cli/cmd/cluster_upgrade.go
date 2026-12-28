package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/watchdog"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	fwversion "github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	"github.com/spf13/cobra"
)

// copyMetadata shallow-copies the metadata map so rollback can mutate its
// own version/mode without leaking into the forward-upgrade config.
func copyMetadata(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

// newClusterUpgradeCmd creates the upgrade command
func newClusterUpgradeCmd() *cobra.Command {
	var version string
	var dryRun bool
	var skipValidation bool
	var yes bool
	var noRollback bool
	var all bool
	var skipMigrationCheck bool
	var skipDataMigrationCheck bool

	cmd := &cobra.Command{
		Use:   "upgrade [service]",
		Short: "Upgrade a service (or all services) to a new version",
		Long: `Upgrade a service to a new version using GitOps release manifests.

The upgrade process:
  1. Detect current version and mode (Docker or native)
  2. Fetch new version from GitOps manifest
  3. Stop the service
  4. Pull new image (Docker) or download new binary (native)
  5. Start the service with new version
  6. Validate health (unless --skip-validation)
  7. On health failure, rollback to previous version (unless --no-rollback)

Version defaults to the cluster's configured channel (set with
'frameworks cluster set-channel'). If no channel is set, defaults to stable.

Version can be:
  - Specific version: v0.0.0-rc1, v1.2.3
  - Channel: stable, candidate, rc (uses latest from channel)
  - Default: cluster channel (or stable)

Use --all to upgrade all enabled services in dependency order.

Before upgrading services that depend on PostgreSQL/YugabyteDB schema changes,
run expand-compatible migrations with 'frameworks cluster migrate'. Service
rollback does not undo schema or data migrations, so destructive contract steps
and required data migrations must follow the target release notes.`,
		Example: `  frameworks cluster upgrade quartermaster
  frameworks cluster upgrade commodore --version v0.0.0-rc2
  frameworks cluster upgrade bridge --version candidate --dry-run
  frameworks cluster upgrade --all --yes`,
		Args: func(cmd *cobra.Command, args []string) error {
			if all && len(args) > 0 {
				return fmt.Errorf("--all and a service name are mutually exclusive")
			}
			if !all && len(args) != 1 {
				return fmt.Errorf("requires exactly 1 service name (or use --all)")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if spaceErr := checkLocalSpace(cmd.OutOrStdout()); spaceErr != nil {
				return spaceErr
			}
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			if all {
				return runUpgradeAll(cmd, rc, version, dryRun, skipValidation, yes, noRollback, skipMigrationCheck, skipDataMigrationCheck)
			}
			version = resolveUpgradeVersion(cmd, rc.Manifest, version)
			_, err = runUpgrade(cmd, rc, args[0], version, dryRun, skipValidation, yes, noRollback, skipMigrationCheck, skipDataMigrationCheck, false)
			return err
		},
	}

	cmd.Flags().StringVar(&version, "version", "", "Version to upgrade to (stable, candidate, rc, v1.2.3); defaults to cluster channel")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be upgraded without executing")
	cmd.Flags().BoolVar(&skipValidation, "skip-validation", false, "Skip health validation after upgrade")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation prompt")
	cmd.Flags().BoolVar(&noRollback, "no-rollback", false, "Skip automatic rollback on health check failure")
	cmd.Flags().BoolVar(&all, "all", false, "Upgrade all enabled services in dependency order")
	cmd.Flags().BoolVar(&skipMigrationCheck, "skip-migration-check", false, "DANGEROUS: skip pre-deploy schema migration gate (expand + prior postdeploy)")
	cmd.Flags().BoolVar(&skipDataMigrationCheck, "skip-data-migration-check", false, "DANGEROUS: skip pre-deploy data migration gate (prior required data migrations)")
	cmd.Flags().Bool(unsafeCLIFloorFlag, false, "UNSAFE: let a non-concrete (dev/unversioned) CLI bypass the release's min_cli_version floor")

	cmd.AddCommand(newClusterUpgradePlanCmd())

	return cmd
}

func newClusterUpgradePlanCmd() *cobra.Command {
	var version string

	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Show an upgrade plan without changing the cluster",
		Long: `Show a non-mutating upgrade plan for the selected release.

The plan includes service rollout order and embedded PostgreSQL/YugabyteDB
migrations grouped by phase. Upgrade gates use the embedded release catalog,
live applied migration state, and service-owned data-migration state before
rollout.`,
		Example: `  frameworks cluster upgrade plan
  frameworks cluster upgrade plan --version v0.3.0`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			return runUpgradePlan(cmd, rc, version)
		},
	}

	cmd.Flags().StringVar(&version, "version", "", "Version to plan for (stable, candidate, rc, v1.2.3); defaults to cluster channel")
	return cmd
}

// resolveUpgradeVersion defaults to the cluster's channel when no explicit --version is given.
// Warns if the requested version is outside what the manifest's channel follows.
// Call it once per operator-supplied selector; internal callers that pass an
// already-pinned tag use defaultUpgradeVersion so the check is not repeated per service.
func resolveUpgradeVersion(cmd *cobra.Command, manifest *inventory.Manifest, version string) string {
	version = defaultUpgradeVersion(manifest, version)
	clusterChannel := manifest.ResolvedChannel()
	requestedChannel, _ := gitops.ResolveVersion(version)
	if !releaseChannelAccepts(clusterChannel, requestedChannel) {
		fmt.Fprintf(cmd.OutOrStderr(), "Warning: cluster channel is %q but upgrading from %q channel\n", clusterChannel, requestedChannel)
	}
	return version
}

func defaultUpgradeVersion(manifest *inventory.Manifest, version string) string {
	if version == "" {
		return manifest.ResolvedChannel()
	}
	return version
}

// releaseChannelAccepts reports whether a cluster following clusterChannel
// takes releases from requestedChannel. Concrete tags classify as stable or rc;
// candidate follows the newest release of either kind.
func releaseChannelAccepts(clusterChannel, requestedChannel string) bool {
	if clusterChannel == requestedChannel {
		return true
	}
	return clusterChannel == string(fwversion.ChannelCandidate) &&
		(requestedChannel == string(fwversion.ChannelStable) || requestedChannel == string(fwversion.ChannelRC))
}

func resolveUpgradePlanTarget(rc *resolvedCluster, version string) (string, error) {
	channel, resolvedVersion := gitops.ResolveVersion(version)
	gitopsManifest, err := gitops.FetchFromRepositories(gitops.FetchOptions{}, rc.ReleaseRepos, channel, resolvedVersion)
	if err != nil {
		return "", fmt.Errorf("resolve upgrade plan target from %s/%s: %w", channel, resolvedVersion, err)
	}
	target := strings.TrimSpace(gitopsManifest.PlatformVersion)
	if !isConcreteVersion(target) {
		return "", fmt.Errorf("selected release manifest has non-concrete platform_version %q; expected vX.Y.Z", target)
	}
	return target, nil
}

func runUpgradePlan(cmd *cobra.Command, rc *resolvedCluster, version string) error {
	manifest := rc.Manifest
	version = resolveUpgradeVersion(cmd, manifest, version)

	target, err := resolveUpgradePlanTarget(rc, version)
	if err != nil {
		return err
	}

	planner := orchestrator.NewPlanner(manifest)
	plan, err := planner.Plan(context.Background(), orchestrator.ProvisionOptions{
		Phase: orchestrator.PhaseAll,
	})
	if err != nil {
		return fmt.Errorf("build service rollout plan: %w", err)
	}
	services := collectUpgradeableServices(plan)

	ux.Heading(cmd.OutOrStdout(), fmt.Sprintf("Upgrade plan (channel: %s, version: %s)", manifest.ResolvedChannel(), version))
	if len(services) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "Services: none found in manifest")
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "Services: %s\n", strings.Join(services, " -> "))
	}

	if err := printUpgradePlanTargetIdentities(cmd, rc, version, services); err != nil {
		// Identity rendering is informational — a fetch failure here shouldn't
		// abort the plan output; surface a warning and continue.
		fmt.Fprintf(cmd.OutOrStderr(), "\nWarning: could not render target identities: %v\n", err)
	}

	dbNames := postgresDatabaseNames(manifest)
	switch {
	case len(dbNames) == 0:
		fmt.Fprintln(cmd.OutOrStdout(), "\nPostgreSQL/YugabyteDB migrations: postgres not enabled")
	case target == "":
		fmt.Fprintln(cmd.OutOrStdout(), "\nPostgreSQL/YugabyteDB migrations: skipped (target version unresolved)")
	default:
		fmt.Fprintf(cmd.OutOrStdout(), "\nPostgreSQL/YugabyteDB migrations (up to %s):\n", target)
		for _, phase := range []string{"expand", "postdeploy", "contract"} {
			items, itemErr := provisioner.BuildMigrationItems(dbNames, phase, target)
			if itemErr != nil {
				return fmt.Errorf("collect %s migrations: %w", phase, itemErr)
			}
			printMigrationPlanPhase(cmd, phase, items)
		}
	}

	fmt.Fprintln(cmd.OutOrStdout(), "\nPlanner state:")
	fmt.Fprintln(cmd.OutOrStdout(), "  target version: from selected GitOps/release manifest")
	fmt.Fprintln(cmd.OutOrStdout(), "  current service versions: detected per host by upgrade and release apply")
	fmt.Fprintf(cmd.OutOrStdout(), "  source floor: %s\n", describeSourceFloor(target))
	fmt.Fprintln(cmd.OutOrStdout(), "  embedded SQL migrations: available")
	fmt.Fprintln(cmd.OutOrStdout(), "  embedded release catalog: available")
	fmt.Fprintln(cmd.OutOrStdout(), "  applied SQL migration query: checked by upgrade gates")
	fmt.Fprintln(cmd.OutOrStdout(), "  service data migration state: checked by data-migration gates")
	fmt.Fprintln(cmd.OutOrStdout(), "\nSuggested flow:")
	fmt.Fprintln(cmd.OutOrStdout(), "  frameworks cluster migrate --phase expand --dry-run")
	fmt.Fprintln(cmd.OutOrStdout(), "  frameworks cluster migrate --phase expand")
	fmt.Fprintf(cmd.OutOrStdout(), "  frameworks cluster upgrade --all --version %s --dry-run\n", version)
	fmt.Fprintf(cmd.OutOrStdout(), "  frameworks cluster upgrade --all --version %s --yes\n", version)
	fmt.Fprintln(cmd.OutOrStdout(), "  frameworks cluster status")
	return nil
}

// printUpgradePlanTargetIdentities renders the target Docker and native
// identities each service would resolve to in the selected release. The
// upgrade-plan command is cluster-wide and doesn't know each node's
// deploy_mode, so we show both modes per service.
func printUpgradePlanTargetIdentities(cmd *cobra.Command, rc *resolvedCluster, version string, services []string) error {
	if len(services) == 0 {
		return nil
	}
	channel, resolvedVersion := gitops.ResolveVersion(version)
	gitopsManifest, err := gitops.FetchFromRepositories(gitops.FetchOptions{}, rc.ReleaseRepos, channel, resolvedVersion)
	if err != nil {
		return fmt.Errorf("fetch gitops manifest: %w", err)
	}

	fmt.Fprintln(cmd.OutOrStdout(), "\nTarget identities (per service, both modes):")
	for _, svcName := range services {
		// Plan service IDs may not match the manifest's deploy names
		// (e.g. periscope vs periscope-ingest). When lookup fails we
		// surface a "not in release manifest" note rather than aborting
		// — operators still get the plan's main output even if a
		// renamed service slips this view.
		info, lookupErr := gitopsManifest.GetServiceInfo(svcName)
		if lookupErr != nil || info == nil {
			fmt.Fprintf(cmd.OutOrStdout(), "  %-20s not in release manifest\n", svcName)
			continue
		}
		dockerIdentity := info.Image
		if info.Digest != "" {
			dockerIdentity = info.FullImage
		}
		nativeIdentity := "no native binary"
		if bin, ok := info.Binaries["linux-amd64"]; ok && bin.URL != "" {
			nativeIdentity = fmt.Sprintf("%s (%s)", bin.URL, bin.Checksum)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "  %-20s docker: %s\n", svcName, dockerIdentity)
		fmt.Fprintf(cmd.OutOrStdout(), "  %-20s native: %s\n", "", nativeIdentity)
	}
	return nil
}

func postgresDatabaseNames(manifest *inventory.Manifest) []string {
	pg := manifest.Infrastructure.Postgres
	if pg == nil || !pg.Enabled {
		return nil
	}
	dbNames := make([]string, 0, len(pg.Databases))
	for _, db := range pg.Databases {
		dbNames = append(dbNames, db.Name)
	}
	return dbNames
}

func printMigrationPlanPhase(cmd *cobra.Command, phase string, items []map[string]any) {
	if len(items) == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  %s: none\n", phase)
		return
	}
	fmt.Fprintf(cmd.OutOrStdout(), "  %s:\n", phase)
	for _, item := range items {
		tx := "tx"
		if transactional, ok := item["transactional"].(bool); ok && !transactional {
			tx = "notx"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "    - %s/%s/%s (%s)\n",
			item["db"], item["version"], item["filename"], tx)
	}
}

// preflightReleaseTransitionBlockers refuses a direct `cluster upgrade --all` up front — before any confirmation or
// deployment — if ANY service in the list sits on the downstream side (BeforeServices) of a required release
// transition. Direct upgrade neither runs nor verifies transitions, so a transition-gated service must go through
// `release apply`; checking the whole list here (not per-service inside the deploy loop) is what guarantees zero
// mutation when the command is refused. Pure over the provided inputs (no SSH/deploy), so it is unit-testable.
func preflightReleaseTransitionBlockers(manifest *inventory.Manifest, platformVersion string, services []string) error {
	transitions, err := selectReleaseTransitions(platformVersion)
	if err != nil {
		return err
	}
	for _, svc := range services {
		deploy := releaseDeployName(manifest, svc)
		for _, t := range transitions {
			if stringInSlice(deploy, t.BeforeServices()) {
				return fmt.Errorf("cluster upgrade --all cannot proceed: %s (deploy %q) is gated by required release transition %q (%s), which `cluster upgrade` does not run or verify — use `frameworks cluster release apply` so the transition runs first", svc, deploy, t.ID(), t.Title())
			}
		}
	}
	return nil
}

// runUpgrade executes the upgrade command against an already-resolved manifest.
type upgradeResult struct {
	changed   bool
	installed bool
}

// upgradeInitializeNeeded reports whether the upgrade must run the role's init
// tag after deploying. It trusts the init check-mode precheck only where
// `cluster provision` does: roles whose init is not deferred to a cluster-wide
// step and whose check mode can prove initialized state (not PostgreSQL). A
// precheck that cannot run falls back to initializing.
func upgradeInitializeNeeded(ctx context.Context, out io.Writer, prov provisioner.Provisioner, deployName string, host inventory.Host, config provisioner.ServiceConfig) bool {
	if deferInfrastructureInitialize(deployName) || !infrastructureInitializePrecheckReliable(deployName) {
		return true
	}
	if _, ok := prov.(provisioner.ChangePlanner); !ok {
		return true
	}
	wouldChange, err := provisionWouldChange(ctx, prov, host, config, []string{"init"})
	if err != nil {
		fmt.Fprintf(out, "    initialize precheck failed (%v); running initialize\n", err)
		return true
	}
	if !wouldChange {
		fmt.Fprintf(out, "    %s init state already matches; skipping initialize\n", deployName)
	}
	return wouldChange
}

func classifyUpgradeFirstInstall(state *detect.ServiceState, withinRelease bool, serviceName, host string) (bool, error) {
	if state == nil {
		return false, fmt.Errorf("service %s detection returned no state for %s", serviceName, host)
	}
	if state.Exists {
		return false, nil
	}
	if !withinRelease {
		return false, fmt.Errorf("service %s does not exist on %s (cannot upgrade non-existent service; use `cluster release apply` to reconcile a release that introduces or relocates it)", serviceName, host)
	}
	return true, nil
}

func runUpgrade(cmd *cobra.Command, rc *resolvedCluster, serviceName, version string, dryRun, skipValidation, yes, noRollback, skipMigrationCheck, skipDataMigrationCheck, withinRelease bool) (result upgradeResult, err error) {
	if (serviceName == "yugabyte" || serviceName == "postgres") && hasUnscopedDatabaseDeployments(rc.Manifest) {
		var combined upgradeResult
		deploymentsErr := forEachDatabaseDeployment(rc.Manifest, func(view *inventory.Manifest) error {
			if (serviceName == "yugabyte") != view.Infrastructure.Postgres.IsYugabyte() {
				return nil
			}
			viewResult, viewErr := runUpgrade(cmd, rc.withDatabaseManifest(view), serviceName, version, dryRun, skipValidation, yes, noRollback, skipMigrationCheck, skipDataMigrationCheck, withinRelease)
			combined.changed = combined.changed || viewResult.changed
			combined.installed = combined.installed || viewResult.installed
			return viewErr
		})
		return combined, deploymentsErr
	}
	manifest := rc.Manifest
	manifestPath := rc.ManifestPath
	version = defaultUpgradeVersion(manifest, version)

	if serviceName == "redis" {
		return result, runUpgradeRedis(cmd, rc, version, dryRun, yes)
	}

	// Resolve deploy name (services/interfaces) or use serviceName for infrastructure
	deployName := serviceName
	if svcCfg, ok := manifest.Services[serviceName]; ok {
		deployName, err = resolveDeployName(serviceName, svcCfg)
		if err != nil {
			return result, err
		}
	} else if ifaceCfg, ok := manifest.Interfaces[serviceName]; ok {
		deployName, err = resolveDeployName(serviceName, ifaceCfg)
		if err != nil {
			return result, err
		}
	} else if obsCfg, ok := manifest.Observability[serviceName]; ok {
		deployName, err = resolveDeployName(serviceName, obsCfg)
		if err != nil {
			return result, err
		}
	}

	// Resolve EVERY host the upgrade must touch. Infrastructure services resolve
	// to their single documented primary host; application services, interfaces,
	// and observability components resolve to all hosts they run on so HA
	// replicas move together. Persisting the manifest version is deferred until
	// every replica succeeds (below).
	hosts, found := resolveUpgradeHosts(manifest, serviceName)
	if !found || len(hosts) == 0 {
		return result, fmt.Errorf("service %s not found or not enabled in manifest", serviceName)
	}

	ux.Heading(cmd.OutOrStdout(), fmt.Sprintf("Reconciling %s (%d host(s)) to version: %s", serviceName, len(hosts), version))

	// The upgrade is bounded by silence, not by a total that grows with the replica count: every role output line and
	// every Yugabyte node that finished its roll is progress. The window covers the longest silent stretch of one
	// host: its provision and health cycle, a Yugabyte node waiting for the masters to confirm it can go down and then
	// for its own recovery, and a Foghorn cell waiting for its tenants' schema-2 authority (gatedMediaCellWaves).
	stall := 10 * time.Minute
	if serviceName == "yugabyte" {
		stall += 2*yugabyteRollRecoveryTimeout + 5*time.Minute
	}
	if deployName == "foghorn" {
		stall += mediaCellGateStallWindow
	}
	// The cluster survey of a release that drives this upgrade answers its replica questions.
	ctx, progress := watchdog.Start(withConvergeSurvey(context.Background(), convergeSurveyFrom(cmd.Context())), "upgrade "+serviceName, stall)
	defer progress.Stop()
	defer func() { err = progress.Err(err) }()

	// Create SSH pool
	sshKey := stringFlag(cmd, "ssh-key").Value
	sshPool := ssh.NewPool(30*time.Second, sshKey)
	defer sshPool.Close()

	// At SERVING time Chandler has no runtime dependency on Foghorn's version: it serves thumbnails from a
	// DETERMINISTIC static key with no per-request Foghorn resolver call. The planner does impose an INSTALL-time
	// order (Chandler after the in-cell Foghorn, which establishes Chandler's /ready sentinel) — a deploy-order edge,
	// not request-time coupling (see docs/architecture/thumbnails.md).

	// Fetch GitOps manifest once — the target version is cluster-wide.
	fmt.Fprintf(cmd.OutOrStdout(), "\n[1/4] Fetching GitOps manifest...\n")
	channel, resolvedVersion := gitops.ResolveVersion(version)
	fmt.Fprintf(cmd.OutOrStdout(), "  Channel: %s, Version: %s\n", channel, resolvedVersion)

	gitopsManifest, err := gitops.FetchFromRepositories(gitops.FetchOptions{}, rc.ReleaseRepos, channel, resolvedVersion)
	if err != nil {
		return result, fmt.Errorf("failed to fetch gitops manifest: %w", err)
	}

	// Fail closed BEFORE the migration gate / deploy if the FETCHED metadata says this CLI is too old or is missing a
	// required reconciliation transition — an outdated CLI must not proceed on stale embedded knowledge.
	if compatErr := validateFetchedReleaseCompatibility(cmd.ErrOrStderr(), gitopsManifest, unsafeCLIFloor(cmd)); compatErr != nil {
		return result, compatErr
	}

	// Every running replica must be within the release floor of this move before anything is deployed. `release
	// apply` checks the whole cluster once in its preflight.
	if !withinRelease {
		if floorErr := enforceSourceFloor(ctx, cmd.OutOrStdout(), rc, sshPool, gitopsManifest.PlatformVersion); floorErr != nil {
			return result, floorErr
		}
		if rollbackErr := enforceRollbackBoundaries(ctx, cmd.OutOrStdout(), sshPool, manifest, []serviceMove{{deployName, gitopsManifest.PlatformVersion}}); rollbackErr != nil {
			return result, rollbackErr
		}
	}

	// Required release transitions are executed and VERIFIED only by `release apply`, which interleaves them with the
	// dependency-ordered upgrades. A DIRECT `cluster upgrade` (including `--all`) neither runs nor proves them, so
	// deploying a service that sits on a transition's downstream side (BeforeServices) here could start it before its
	// required invariant is established and then fail its live-state boot check. Refuse and route to `release apply`, which
	// runs the transition first. Skipped when this upgrade is already being driven BY `release apply` (withinRelease),
	// which owns the ordering itself.
	if !withinRelease {
		transitions, tErr := selectReleaseTransitions(gitopsManifest.PlatformVersion)
		if tErr != nil {
			return result, tErr
		}
		for _, t := range transitions {
			if stringInSlice(deployName, t.BeforeServices()) {
				return result, fmt.Errorf("%s (deploy %q) is gated by required release transition %q (%s), which `cluster upgrade` does not run or verify — use `frameworks cluster release apply` so the transition runs before this service deploys", serviceName, deployName, t.ID(), t.Title())
			}
		}
	}

	svcInfo, err := upgradeReleaseInfo(gitopsManifest, deployName)
	if err != nil {
		return result, fmt.Errorf("service %s not found in GitOps manifest: %w", deployName, err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "  New version: %s\n", upgradeTargetLabel(svcInfo))

	// The fetched release manifest may list this service under rollback_disabled: its readiness contract changed such
	// that a restored previous binary cannot pass the current gate, so automatic rollback is unsafe for this upgrade
	// and is turned off from release data (not a permanent code exception — a release that omits the entry keeps
	// ordinary rollback). This composes with the operator's --no-rollback.
	if !noRollback && gitopsManifest.IsRollbackDisabled(deployName) {
		fmt.Fprintf(cmd.OutOrStdout(), "  NOTE: this release disables automatic rollback for %s (readiness-contract change); on a health failure recover by redeploy/forward-fix.\n", deployName)
		noRollback = true
	}

	// Pre-deploy gate once: schema + prior data migrations are cluster-level, not per-replica. Runs in dry-run too —
	// fail-closed semantics matter most when about to commit.
	fmt.Fprintf(cmd.OutOrStdout(), "\n[2/4] Pre-deploy gate (schema + data migrations)...\n")
	// Migration completeness is proven SOLELY from the migration ledgers plus target-relative catalog metadata: the
	// prior-postdeploy scan reads EVERY catalog release below the target from the ledger, so a skewed/unreadable replica
	// version after an interrupted HA rollout can neither block nor narrow the gate — the gate reads no running-service
	// version at all. Release floors between running and target versions are the separate source-floor check above
	// (catalog min_source_version); a DB-less service's own cross-version contract, such as Chandler's /ready
	// sentinel, is enforced at deploy by install ordering, the readiness gate, and rollback_disabled.
	if gateErr := runUpgradePreDeployGate(ctx, cmd, rc, sshPool, manifest, gitopsManifest.PlatformVersion, serviceName, deployName, skipMigrationCheck, skipDataMigrationCheck); gateErr != nil {
		return result, gateErr
	}
	upgradeRuntimeData, runtimeErr := rc.RuntimeData(ctx, sshKey)
	if runtimeErr != nil {
		return result, fmt.Errorf("prepare service upgrade runtime data: %w", runtimeErr)
	}

	// Confirmation once, before touching any replica.
	if !dryRun && !yes {
		fmt.Fprintf(os.Stderr, "\nUpgrade %s (%d host(s)) to %s? [y/N]: ", serviceName, len(hosts), svcInfo.Version)
		reader := bufio.NewReader(os.Stdin)
		response, errRead := reader.ReadString('\n')
		if errRead != nil {
			return result, fmt.Errorf("failed to read confirmation: %w", errRead)
		}
		response = strings.TrimSpace(strings.ToLower(response))
		if response != "y" && response != "yes" {
			fmt.Fprintln(cmd.OutOrStdout(), "Cancelled")
			return result, nil
		}
	}

	// Upgrade the replicas in criticality waves (upgradeReplicaWaves). A per-host
	// failure starts no further replica — the manifest version is NOT advanced,
	// so a partial rollout never advertises a version the pool is not fully
	// running.
	fmt.Fprintf(cmd.OutOrStdout(), "\n[3/4] Deploying to %d host(s)...\n", len(hosts))
	// Yugabyte nodes change one at a time through the roll: each serving node only once the masters confirm the
	// universe survives losing it, and the next only after it has recovered.
	var ybRoll *yugabyteRoll
	if serviceName == "yugabyte" && !dryRun {
		ybRoll = newYugabyteGate(cmd.OutOrStdout(), manifest, sshPool)
		if ybRoll != nil {
			names := make([]string, 0, len(hosts))
			for _, host := range hosts {
				ybRoll.serving[host.Name] = ybRoll.u.ServesYSQL(ctx, host)
				names = append(names, host.Name)
			}
			ybRoll.setOrder(names)
			ordered := make([]inventory.Host, 0, len(hosts))
			for _, name := range ybRoll.order {
				for _, host := range hosts {
					if host.Name == name {
						ordered = append(ordered, host)
					}
				}
			}
			hosts = ordered
			if err := ybRoll.beginEngineUpgrade(ctx, svcInfo.Version); err != nil {
				return result, err
			}
		}
	}
	hostNames := make([]string, 0, len(hosts))
	hostByName := make(map[string]inventory.Host, len(hosts))
	replicaIndex := make(map[string]int, len(hosts))
	for i, host := range hosts {
		hostNames = append(hostNames, host.Name)
		hostByName[host.Name] = host
		replicaIndex[host.Name] = i + 1
	}
	waves := []rolloutWave{{Name: "yugabyte roll", Lanes: [][]string{hostNames}, Limit: 1}}
	var afterWave func(rolloutWave) error
	if serviceName != "yugabyte" {
		var cellGate *mediaCellGate
		if deployName == "foghorn" && !dryRun {
			cellGate = newMediaCellGate(cmd.OutOrStdout(), rc, sshPool, sshKey)
		}
		waves, afterWave = upgradeRolloutWaves(ctx, manifest, serviceName, deployName, hostNames, cellGate)
	}
	var (
		resultMu    sync.Mutex
		anyUpgraded bool
	)
	upgradeHost := func(ctx context.Context, name string, out io.Writer) error {
		host := hostByName[name]
		if len(hosts) > 1 {
			fmt.Fprintf(out, "\n--- Replica %d/%d: %s ---\n", replicaIndex[name], len(hosts), host.ExternalIP)
		}
		hostCmd := cmd
		if out != cmd.OutOrStdout() {
			hostCmd = hostOutputCommand(cmd, out)
		}
		var hostResult upgradeResult
		upgrade := func() error {
			var upgradeErr error
			hostResult, upgradeErr = upgradeServiceOnHost(ctx, hostCmd, rc, sshPool, manifest, host, serviceName, deployName, svcInfo, maps.Clone(upgradeRuntimeData), dryRun, skipValidation, noRollback, withinRelease)
			return upgradeErr
		}
		var hostErr error
		if ybRoll != nil {
			hostErr = ybRoll.changeMaster(ctx, host, func(gate func() error) error {
				if gateErr := gate(); gateErr != nil {
					return gateErr
				}
				return upgrade()
			})
		} else {
			hostErr = upgrade()
		}
		if hostErr != nil {
			return hostErr
		}
		resultMu.Lock()
		defer resultMu.Unlock()
		anyUpgraded = anyUpgraded || hostResult.changed
		result.installed = result.installed || hostResult.installed
		return nil
	}
	if err := runRolloutWaves(ctx, cmd.OutOrStdout(), waves, upgradeHost, afterWave); err != nil {
		return result, err
	}

	if dryRun {
		fmt.Fprintln(cmd.OutOrStdout(), "\nDry-run complete. Use without --dry-run to execute.")
		return result, nil
	}
	if ybRoll != nil {
		// The install pass above restarted only masters; the rest of the ordered upgrade is shared with release apply.
		if err := ybRoll.completeEngineUpgrade(ctx, svcInfo.Version, yugabyteEngineNodeOps{
			Restart: func(ctx context.Context, host inventory.Host, scope string) error {
				return restartYugabyteProcess(ctx, rc, sshPool, manifest, host, serviceName, deployName, svcInfo.Version, upgradeRuntimeData, scope)
			},
			Complete: func(ctx context.Context, host inventory.Host) error {
				return completeYugabyteUpgradeHost(ctx, rc, sshPool, manifest, host, serviceName, deployName, svcInfo.Version, upgradeRuntimeData)
			},
		}); err != nil {
			return result, err
		}
	}

	// Record the deployed version on the in-memory manifest for this run's remaining steps only. It is deliberately NOT
	// written to the local manifest, and this CLI does not persist a completed-release record anywhere: the OBSERVED
	// version lives in actual-state stores — edge nodes self-report per-component versions into foghorn.node_components
	// (scraped by Foghorn's reconciler) and control-plane hosts expose it via disk-local state (detect.NewDetector) —
	// while GitOps carries DESIRED release data. Serializing the resolved manifest would also leak decrypted host
	// inventory (see saveUpgradedVersion). So this advance is an in-session note, not a disk write or an authority.
	fmt.Fprintf(cmd.OutOrStdout(), "\n[4/4] Noting deployed version for this session (observed state lives in node self-report/host detection; local manifest not modified)...\n")
	if anyUpgraded {
		saveUpgradedVersion(manifest, serviceName, svcInfo.Version, manifestPath, cmd)
	}
	ux.Success(cmd.OutOrStdout(), fmt.Sprintf("%s reconciled to %s across %d host(s)", serviceName, svcInfo.Version, len(hosts)))

	result.changed = anyUpgraded
	return result, nil
}

// runUpgradeRedis converges every Redis server and Sentinel through the Redis
// stage of `release apply` host convergence, which keeps a primary serving
// (replicas, then Sentinels, then the live primary after a failover). Redis is
// not a release artifact, so there is no version detection or rollback: each
// host's role precheck decides whether it changes.
const redisUpgradeStallWindow = 10 * time.Minute

func runUpgradeRedis(cmd *cobra.Command, rc *resolvedCluster, version string, dryRun, yes bool) error {
	out := cmd.OutOrStdout()
	plan, err := orchestrator.NewPlanner(rc.Manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		return fmt.Errorf("plan Redis: %w", err)
	}
	var tasks []*orchestrator.Task
	for _, task := range plan.AllTasks {
		if task != nil && task.Type == releaseHostStepRedis {
			tasks = append(tasks, task)
		}
	}
	if len(tasks) == 0 {
		return fmt.Errorf("service redis not found or not enabled in manifest")
	}
	platformVersion, err := resolveReleasePlatformVersion(rc, version)
	if err != nil {
		return fmt.Errorf("resolve target platform version: %w", err)
	}
	steps := planRedisConvergenceSteps(tasks)
	ux.Heading(out, fmt.Sprintf("Converging Redis (%d host step(s)) for %s", len(steps), platformVersion))
	writeRedisConvergencePlan(out, steps)

	if !dryRun && !yes {
		fmt.Fprintf(os.Stderr, "\nConverge Redis? [y/N]: ")
		response, readErr := bufio.NewReader(os.Stdin).ReadString('\n')
		if readErr != nil {
			return fmt.Errorf("failed to read confirmation: %w", readErr)
		}
		if r := strings.TrimSpace(strings.ToLower(response)); r != "y" && r != "yes" {
			fmt.Fprintln(out, "Cancelled")
			return nil
		}
	}

	sshPool := ssh.NewPool(30*time.Second, stringFlag(cmd, "ssh-key").Value)
	defer sshPool.Close()
	convergence, err := releaseNewHostConvergenceFn(cmd, rc, platformVersion, sshPool)
	if err != nil {
		return err
	}
	// Each Redis step's role output is progress, so the run is bounded by a silent step, not by the step count.
	ctx, progress := watchdog.Start(context.Background(), "redis upgrade", redisUpgradeStallWindow)
	defer progress.Stop()
	if err := convergence.runRedis(ctx, steps, dryRun); err != nil {
		return progress.Err(err)
	}
	if dryRun {
		fmt.Fprintln(out, "\nDry-run complete. Use without --dry-run to execute.")
		return nil
	}
	ux.Success(out, "Redis converged")
	return nil
}

// Database initialization and whole-node validation require YSQL, so they run only after both process phases.
func completeYugabyteUpgradeHost(ctx context.Context, rc *resolvedCluster, sshPool *ssh.Pool, manifest *inventory.Manifest, host inventory.Host, serviceName, deployName, version string, runtimeData map[string]any) error {
	config, _, err := buildUpgradeTaskConfig(rc, manifest, host, serviceName, deployName, runtimeData)
	if err != nil {
		return err
	}
	config.Version = version
	rc.applyReleaseMetadata(config.Metadata)
	prov, err := provisioner.GetProvisioner(deployName, sshPool)
	if err != nil {
		return err
	}
	return initializeAndValidateYugabyteNode(ctx, sshPool, manifest, host, prov, config)
}

// initializeAndValidateYugabyteNode creates the node's missing databases and validates the whole node, once both of its
// processes run the engine an upgrade installed.
func initializeAndValidateYugabyteNode(ctx context.Context, sshPool *ssh.Pool, manifest *inventory.Manifest, host inventory.Host, prov provisioner.Provisioner, config provisioner.ServiceConfig) error {
	if err := initializeOutsideRelayout(ctx, sshPool, host, manifest.Infrastructure.Postgres, func() error { return prov.Initialize(ctx, host, config) }); err != nil {
		return fmt.Errorf("initialize Yugabyte on %s: %w", host.Name, err)
	}
	if err := prov.Validate(ctx, host, config); err != nil {
		return fmt.Errorf("validate Yugabyte on %s: %w", host.Name, err)
	}
	return nil
}

// upgradeReleaseInfo returns the release data an upgrade deploys for deployName: its service, interface, or native
// binary entry, or else its infrastructure entry. Infrastructure components such as Yugabyte and Kafka are listed
// under infrastructure in a release.
func upgradeReleaseInfo(release *gitops.Manifest, deployName string) (*gitops.ServiceInfo, error) {
	info, err := release.GetServiceInfo(deployName)
	if err == nil {
		return info, nil
	}
	infra := release.GetInfrastructure(deployName)
	if infra == nil {
		return nil, err
	}
	info = &gitops.ServiceInfo{Name: infra.Name, Version: infra.Version, Image: infra.Image, Digest: infra.Digest, Binaries: map[string]gitops.Artifact{}}
	if infra.Image != "" && infra.Digest != "" {
		info.FullImage = infra.Image + "@" + infra.Digest
	}
	for _, artifact := range infra.Artifacts {
		info.Binaries[artifact.Arch] = artifact
	}
	return info, nil
}

// restartYugabyteProcess restarts only scope (master or tserver) on host through the role's restart tag, with the
// configuration the upgrade deploys.
func restartYugabyteProcess(ctx context.Context, rc *resolvedCluster, sshPool *ssh.Pool, manifest *inventory.Manifest, host inventory.Host, serviceName, deployName, version string, runtimeData map[string]any, scope string) error {
	config, _, err := buildUpgradeTaskConfig(rc, manifest, host, serviceName, deployName, runtimeData)
	if err != nil {
		return err
	}
	config.Version = version
	rc.applyReleaseMetadata(config.Metadata)
	if config.Metadata == nil {
		config.Metadata = map[string]any{}
	}
	config.Metadata["restart_scope"] = scope
	prov, err := provisioner.GetProvisioner(deployName, sshPool)
	if err != nil {
		return fmt.Errorf("get provisioner: %w", err)
	}
	restarter, ok := prov.(provisioner.Restarter)
	if !ok {
		return fmt.Errorf("the %s provisioner cannot restart a single process", deployName)
	}
	return restarter.Restart(ctx, host, config)
}

// resolveUpgradeHosts returns every host an upgrade must touch for serviceName.
//
// Most infrastructure services resolve to their single documented primary host
// (Kafka KRaft and ClickHouse target the coordinator/first node). Yugabyte
// resolves to every node, because a node left on the old binary would stay
// behind; the upgrade loop changes them one at a time through the Yugabyte roll.
// Application services, interfaces, and observability components resolve to
// ALL hosts they run on so HA replicas are upgraded together rather than
// leaving stale replicas behind. Redis does not resolve here: runUpgradeRedis
// converges every server and Sentinel instead.
func resolveUpgradeHosts(manifest *inventory.Manifest, serviceName string) ([]inventory.Host, bool) {
	switch serviceName {
	case "postgres":
		if pg := manifest.Infrastructure.Postgres; pg != nil && pg.Enabled {
			if host, ok := manifest.GetHost(pg.Host); ok {
				return []inventory.Host{host}, true
			}
		}
		return nil, false
	case "yugabyte":
		if pg := manifest.Infrastructure.Postgres; pg != nil && pg.Enabled && pg.IsYugabyte() && len(pg.Nodes) > 0 {
			hosts := postgresCandidateHosts(manifest, pg)
			return hosts, len(hosts) == len(pg.Nodes)
		}
		return nil, false
	case "kafka":
		if k := manifest.Infrastructure.Kafka; k != nil && k.Enabled && len(k.Brokers) > 0 {
			if host, ok := manifest.GetHost(k.Brokers[0].Host); ok {
				return []inventory.Host{host}, true
			}
		}
		return nil, false
	case "kafka-controller":
		if k := manifest.Infrastructure.Kafka; k != nil && k.Enabled && len(k.Controllers) > 0 {
			if host, ok := manifest.GetHost(k.Controllers[0].Host); ok {
				return []inventory.Host{host}, true
			}
		}
		return nil, false
	case "clickhouse":
		if ch := manifest.Infrastructure.ClickHouse; ch != nil && ch.Enabled {
			if host, ok := manifest.GetHost(ch.CoordinatorHost()); ok {
				return []inventory.Host{host}, true
			}
		}
		return nil, false
	}

	// Application services / interfaces / observability — every enabled host.
	var svc inventory.ServiceConfig
	var ok bool
	if s, found := manifest.Services[serviceName]; found {
		svc, ok = s, true
	} else if s, found := manifest.Interfaces[serviceName]; found {
		svc, ok = s, true
	} else if s, found := manifest.Observability[serviceName]; found {
		svc, ok = s, true
	}
	if !ok || !svc.Enabled {
		return nil, false
	}
	hostNames := serviceHosts(svc)
	if serviceName == "privateer" {
		hostNames = orchestrator.EffectivePrivateerHostsForManifest(svc, manifest)
	}
	var hosts []inventory.Host
	for _, name := range hostNames {
		if host, hostOK := manifest.GetHost(name); hostOK {
			hosts = append(hosts, host)
		}
	}
	if len(hosts) == 0 {
		return nil, false
	}
	return hosts, true
}

// upgradeServiceOnHost runs the detect → build → deploy → health → rollback
// cycle for one replica. It returns whether the host was actually upgraded
// (false when already at target or in dry-run) so the caller can decide whether
// to advance the manifest version. GitOps fetch, the pre-deploy gate, and the
// operator confirmation are performed once by the caller, not per host.
func upgradeServiceOnHost(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, sshPool *ssh.Pool, manifest *inventory.Manifest, host inventory.Host, serviceName, deployName string, svcInfo *gitops.ServiceInfo, runtimeData map[string]any, dryRun, skipValidation, noRollback, withinRelease bool) (upgradeResult, error) {
	var result upgradeResult
	// Detect current state on this replica.
	fmt.Fprintf(cmd.OutOrStdout(), "  [detect] %s...\n", host.ExternalIP)
	state, err := detectUpgradeReplica(ctx, sshPool, host, deployName)
	if err != nil {
		return result, fmt.Errorf("failed to detect service on %s: %w", host.ExternalIP, err)
	}
	firstInstall, err := classifyUpgradeFirstInstall(state, withinRelease, serviceName, host.ExternalIP)
	if err != nil {
		return result, err
	}

	previousVersion := state.Version
	previousMode := state.Mode
	canRollback := !firstInstall && upgradeRollbackSupported(previousVersion, previousMode)
	rollbackDisabledReason := ""
	if firstInstall {
		rollbackDisabledReason = "new installation has no previous deployment"
	} else if !canRollback {
		rollbackDisabledReason = fmt.Sprintf("current version/mode is incomplete (version=%q mode=%q)", previousVersion, previousMode)
	}
	if firstInstall {
		fmt.Fprintln(cmd.OutOrStdout(), "    Current: not installed")
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "    Current: %s (mode: %s, running: %v)\n", state.Version, state.Mode, state.Running)
	}
	if !firstInstall && !canRollback {
		fmt.Fprintf(cmd.OutOrStderr(), "    WARNING: automatic rollback disabled: %s\n", rollbackDisabledReason)
	}
	if state.Mode == "docker" {
		fmt.Fprintf(cmd.OutOrStdout(), "    New image: %s\n", svcInfo.FullImage)
	}

	config, prov, err := renderUpgradeReplica(rc, sshPool, manifest, host, serviceName, deployName, svcInfo, runtimeData, state, firstInstall)
	if err != nil {
		return result, err
	}

	// A Docker tag is not an artifact identity. Release manifests pin an OCI digest, so a corrected image under the
	// same version must still reconcile. A replica already on the target artifact converges only when the role's
	// check-mode precheck finds its rendered config (env, secrets, role files) differs, so a rerun applies config
	// fixes without redeploying unchanged replicas. The precheck is itself check mode, so a dry run makes the same
	// decision and reports a converged replica as one the release skips.
	onTarget := deployedArtifactMatches(state, svcInfo)
	needed, precheckErr := replicaNeedsUpgrade(onTarget, func() (bool, error) {
		return currentArtifactNeedsConvergence(ctx, cmd.OutOrStdout(), prov, host, config, svcInfo.Version)
	})
	if precheckErr != nil {
		return result, fmt.Errorf("%s on %s: %w", serviceName, host.ExternalIP, precheckErr)
	}
	if !needed {
		return result, nil
	}
	if onTarget {
		canRollback = false
		rollbackDisabledReason = "the host already runs this version; only its configuration changed"
	}

	if dryRun {
		if firstInstall {
			fmt.Fprintf(cmd.OutOrStdout(), "    [DRY-RUN] Would install %s at %s (mode: %s)\n", host.ExternalIP, svcInfo.Version, config.Mode)
			result.installed = true
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "    [DRY-RUN] Would upgrade %s from %s to %s (mode: %s)\n", host.ExternalIP, state.Version, upgradeTargetLabel(svcInfo), state.Mode)
		}
		checker, ok := prov.(provisioner.CheckDiffer)
		if !ok {
			fmt.Fprintln(cmd.OutOrStdout(), "    (provisioner does not support --check --diff; preview above is the summary)")
			return result, nil
		}
		fmt.Fprintln(cmd.OutOrStdout(), "    Running ansible-playbook --check --diff against the target...")
		// A release's replica survey ran this preview with every other replica's; print what it printed.
		if survey := convergeSurveyFrom(ctx); survey != nil {
			if printed, ok := survey.diff(ctx, prov, host, config); ok {
				_, writeErr := io.WriteString(cmd.OutOrStdout(), printed)
				return result, writeErr
			}
		}
		if checkErr := checker.CheckDiff(ctx, host, config); checkErr != nil {
			return result, fmt.Errorf("dry-run: %w", checkErr)
		}
		return result, nil
	}

	// Role-backed services handle stop/restart via handlers notified on
	// binary/config change — explicit stop between install phases would
	// only duplicate work the role already does.
	//
	// DEPLOY WITHOUT validating (pull image / download binary + start). Validation is a SEPARATE step below so a
	// readiness failure lands in the health-check rollback block rather than returning here — Provision bundles the
	// validate tag, which would abort before rollback. Deploy is part of the Provisioner contract.
	if err := prov.Deploy(ctx, host, config); err != nil {
		return result, fmt.Errorf("failed to provision new version on %s: %w", host.ExternalIP, err)
	}
	if serviceName == "yugabyte" {
		fmt.Fprintf(cmd.OutOrStdout(), "    Installed %s; master recovery and the tserver phase are checked by the upgrade coordinator\n", svcInfo.Version)
		return upgradeResult{changed: true, installed: firstInstall}, nil
	}
	if upgradeInitializeNeeded(ctx, cmd.OutOrStdout(), prov, deployName, host, config) {
		if err := prov.Initialize(ctx, host, config); err != nil {
			return result, fmt.Errorf("failed to initialize %s on %s: %w", serviceName, host.ExternalIP, err)
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "    ✓ Deployed %s\n", svcInfo.Version)

	// Validate health
	if !skipValidation {
		if err := waitForHealth(ctx, func() error {
			return prov.Validate(ctx, host, config)
		}, 5*time.Second, provisioner.RolloutReadinessTimeout); err != nil {
			fmt.Fprintf(cmd.OutOrStderr(), "    ✗ Health check failed on %s: %v\n", host.ExternalIP, err)

			// Attempt rollback unless --no-rollback is set
			if !noRollback && canRollback {
				fmt.Fprintf(cmd.OutOrStdout(), "    [ROLLBACK] Reverting %s to previous version %s...\n", host.ExternalIP, previousVersion)

				// Rollback uses the same config surface but pinned to the
				// previous version/mode the host was running before upgrade.
				rollbackConfig := config
				rollbackConfig.Version = previousVersion
				rollbackConfig.Mode = previousMode
				rollbackConfig.Force = true
				rollbackConfig.Metadata = copyMetadata(config.Metadata)
				rc.applyReleaseMetadata(rollbackConfig.Metadata)

				if cleanupErr := prov.Cleanup(ctx, host, rollbackConfig); cleanupErr != nil {
					fmt.Fprintf(cmd.OutOrStderr(), "    ⚠ Rollback cleanup warning: %v\n", cleanupErr)
				}

				if rollbackErr := prov.Deploy(ctx, host, rollbackConfig); rollbackErr != nil {
					fmt.Fprintf(cmd.OutOrStderr(), "    ✗ Rollback failed: %v\n", rollbackErr)
					fmt.Fprintln(cmd.OutOrStderr(), "\nCRITICAL: Service may be in broken state!")
					fmt.Fprintln(cmd.OutOrStderr(), "Manual intervention required. Check logs with: frameworks cluster logs "+serviceName)
					return result, fmt.Errorf("upgrade failed and rollback failed on %s: %w", host.ExternalIP, rollbackErr)
				}

				if err := prov.Initialize(ctx, host, rollbackConfig); err != nil {
					fmt.Fprintf(cmd.OutOrStderr(), "    ✗ Rollback initialization failed: %v\n", err)
					return result, fmt.Errorf("upgrade failed, rollback initialization failed on %s: %w", host.ExternalIP, err)
				}

				// rollbackConfig carries the restored release version, so the gate probes that binary's readiness
				// path: /health for a release that predates /ready.
				if err := waitForHealth(ctx, func() error {
					return prov.Validate(ctx, host, rollbackConfig)
				}, 5*time.Second, provisioner.RolloutReadinessTimeout); err != nil {
					fmt.Fprintf(cmd.OutOrStderr(), "    ✗ Rollback health check failed: %v\n", err)
					return result, fmt.Errorf("upgrade failed, rollback health check failed on %s: %w", host.ExternalIP, err)
				}

				fmt.Fprintf(cmd.OutOrStdout(), "    ✓ Rolled back to %s\n", previousVersion)
				return result, fmt.Errorf("upgrade failed on %s, rolled back to %s", host.ExternalIP, previousVersion)
			}
			if !noRollback && !canRollback {
				fmt.Fprintln(cmd.OutOrStderr(), "\nWARNING: Service upgraded but health check failed and automatic rollback is unavailable.")
				fmt.Fprintf(cmd.OutOrStderr(), "Reason: %s\n", rollbackDisabledReason)
				fmt.Fprintln(cmd.OutOrStderr(), "Recover manually: redeploy the previous version or clean-redeploy this service, then check logs with: frameworks cluster logs "+serviceName)
				return result, fmt.Errorf("health validation failed on %s; automatic rollback unavailable (%s)", host.ExternalIP, rollbackDisabledReason)
			}

			fmt.Fprintln(cmd.OutOrStderr(), "\nWARNING: Service upgraded but health check failed!")
			fmt.Fprintln(cmd.OutOrStderr(), "Check service logs with: frameworks cluster logs "+serviceName)
			return result, fmt.Errorf("health validation failed on %s", host.ExternalIP)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "    ✓ Healthy\n")
	}

	if firstInstall {
		ux.Success(cmd.OutOrStdout(), fmt.Sprintf("  %s installed at %s", host.ExternalIP, upgradeTargetLabel(svcInfo)))
	} else {
		ux.Success(cmd.OutOrStdout(), fmt.Sprintf("  %s upgraded from %s to %s", host.ExternalIP, previousVersion, upgradeTargetLabel(svcInfo)))
	}
	return upgradeResult{changed: true, installed: firstInstall}, nil
}

// detectUpgradeReplica reads the installed state of a platform service replica,
// from the cluster survey in ctx when that still holds (converge_survey.go).
func detectUpgradeReplica(ctx context.Context, sshPool *ssh.Pool, host inventory.Host, deployName string) (*detect.ServiceState, error) {
	if survey := convergeSurveyFrom(ctx); survey != nil {
		if state, ok := survey.stateByKey(surveyServiceStateKey(host.Name, deployName), host.Name, deployName, surveyLivenessMaxAge); ok {
			return state, nil
		}
	}
	return newServiceDetectorFn(sshPool, host).Detect(ctx, deployName)
}

// renderUpgradeReplica renders what an upgrade deploys to one replica whose
// detected state is state: the ServiceConfig pinned to the release artifact
// and the role that applies it. It refuses an env that fails the schema
// contract, lacks required operator input, or names a storage backend other
// than the cluster's.
func renderUpgradeReplica(rc *resolvedCluster, sshPool *ssh.Pool, manifest *inventory.Manifest, host inventory.Host, serviceName, deployName string, svcInfo *gitops.ServiceInfo, runtimeData map[string]any, state *detect.ServiceState, firstInstall bool) (provisioner.ServiceConfig, provisioner.Provisioner, error) {
	config, task, err := buildUpgradeTaskConfig(rc, manifest, host, serviceName, deployName, runtimeData)
	if err != nil {
		return config, nil, err
	}
	if validateErr := validateTaskServiceEnvContract(manifest, task, config); validateErr != nil {
		return config, nil, fmt.Errorf("upgrade target %s: %w", deployName, validateErr)
	}
	if missing := missingRequiredExternalEnv(deployName, config.EnvVars); len(missing) > 0 {
		return config, nil, requiredEnvPreflightError([]requiredEnvGap{{Target: fmt.Sprintf("%s on %s", serviceName, host.Name), Missing: missing}})
	}
	// Foghorn's S3 descriptor env must agree with the cluster row Quartermaster persists and Chandler serves from —
	// catch a divergent/repointed backend before deploying, not at Foghorn's crash-on-boot immutability guard.
	if agreeErr := validateStorageBackendAgreement(manifest, serviceName, deployName, task.ClusterID, config.EnvVars); agreeErr != nil {
		return config, nil, fmt.Errorf("upgrade target %s: %w", deployName, agreeErr)
	}
	// Use the concrete artifact version from the selected GitOps release; selectors such as "stable" are not
	// installable service versions. The image is resolved from this version by the provisioner
	// (resolveGenericImage → selectedReleaseImage), which is REGISTRY-AWARE (honors image_registry /
	// FRAMEWORKS_IMAGE_REGISTRY) and digest-pinned — so we do NOT pin config.Image here. Pinning it to the target
	// digest would (a) ignore the selected registry and (b) leak into the rollback config below, "restoring" the
	// failed target image instead of the previous one; leaving Version to drive resolution restores the correct
	// image for whichever version is being deployed (forward or rollback). Interfaces still pin by digest because
	// their config.Version is now a real version (GetServiceInfo stamps service_version / platform version).
	config.Version = svcInfo.Version
	if !firstInstall {
		config.Mode = state.Mode
	}
	rc.applyReleaseMetadata(config.Metadata)
	if serviceName == "yugabyte" {
		// The install pass of the ordered engine upgrade restarts only the master; every tserver keeps its running
		// binary until all masters run the new one. The role refuses to change the engine of a node that already joined
		// the universe unless the ordered upgrade allows it.
		if config.Metadata == nil {
			config.Metadata = map[string]any{}
		}
		config.Metadata["restart_scope"] = "master"
		config.Metadata["allow_engine_change"] = true
	}

	prov, err := taskProvisioner(deployName, sshPool)
	if err != nil {
		return config, nil, fmt.Errorf("failed to get provisioner: %w", err)
	}
	return config, prov, nil
}

// upgradeTargetLabel names what an upgrade deployed. A carried-forward
// artifact keeps the build label of the release that built it, which alone
// reads as if an older or different release was deployed; the label names the
// release being applied and the unchanged build.
func upgradeTargetLabel(info *gitops.ServiceInfo) string {
	if info == nil {
		return ""
	}
	release := strings.TrimSpace(info.ReleaseVersion)
	if strings.TrimSpace(info.CarriedFrom) == "" || release == "" || info.Version == release {
		return info.Version
	}
	return fmt.Sprintf("release %s (build %s, unchanged since)", release, info.Version)
}

// currentArtifactNeedsConvergence runs the role's check-mode precheck for a replica that already runs the target
// artifact and reports whether its rendered configuration differs, naming the role tasks that would change. A
// precheck that cannot run fails the replica rather than leaving a configuration fix unapplied.
// replicaNeedsUpgrade reports whether a replica takes part in the upgrade: one not on the target artifact always does,
// one already on it only when precheck finds its configuration changed.
func replicaNeedsUpgrade(onTarget bool, precheck func() (bool, error)) (bool, error) {
	if !onTarget {
		return true, nil
	}
	return precheck()
}

func currentArtifactNeedsConvergence(ctx context.Context, out io.Writer, prov provisioner.Provisioner, host inventory.Host, config provisioner.ServiceConfig, version string) (bool, error) {
	inspection, err := provisionInspectChanges(ctx, prov, host, config, nil)
	if err != nil {
		return false, fmt.Errorf("precheck of the running %s: %w", version, err)
	}
	if !inspection.Changed {
		ux.Success(out, fmt.Sprintf("  %s already at version %s and converged, nothing to do", host.ExternalIP, version))
		return false, nil
	}
	fmt.Fprintf(out, "    already at version %s; the role check reports configuration changes, converging\n", version)
	writeProvisionChangeTasks(out, "      ", inspection.Tasks)
	return true, nil
}

// buildUpgradeTaskConfig renders the ServiceConfig an upgrade deploys to one replica through renderTaskConfig, the
// render `cluster provision` uses, for the planner's own task for that replica. The planner task carries the
// replica's effective cluster (so the cluster's env_files, with regional STORAGE_S3_* credentials, layer in), its
// instance identity (a Yugabyte node's placement zone comes from its node id), and its phase (an infrastructure task
// renders with the shared database credentials). It also returns that task.
func buildUpgradeTaskConfig(rc *resolvedCluster, manifest *inventory.Manifest, host inventory.Host, serviceName, deployName string, runtimeData map[string]any) (provisioner.ServiceConfig, *orchestrator.Task, error) {
	task, err := plannedUpgradeTask(manifest, serviceName, deployName, host.Name)
	if err != nil {
		return provisioner.ServiceConfig{}, nil, err
	}
	manifestDir := filepath.Dir(rc.ManifestPath)
	sharedEnv, envErr := rc.PreparedSharedEnv()
	if envErr != nil {
		return provisioner.ServiceConfig{}, nil, fmt.Errorf("load manifest env_files: %w", envErr)
	}
	clusterEnvs, clusterEnvsErr := rc.ClusterEnvs()
	if clusterEnvsErr != nil {
		return provisioner.ServiceConfig{}, nil, fmt.Errorf("load cluster env_files: %w", clusterEnvsErr)
	}
	config, err := renderTaskConfig(task, manifest, true, runtimeData, manifestDir, sharedEnv, clusterEnvs, rc.ReleaseRepos)
	if err != nil {
		return provisioner.ServiceConfig{}, nil, fmt.Errorf("build upgrade config: %w", err)
	}
	return config, task, nil
}

// plannedServiceTasks returns the planner's tasks that deploy deployName on hostName, narrowed to serviceName's own
// tasks when the host carries several (two aliases of one deploy, or several instances of one infrastructure
// service). Each task carries what provision renders with: the effective cluster, the instance identity and the phase.
func plannedServiceTasks(manifest *inventory.Manifest, serviceName, deployName, hostName string) ([]*orchestrator.Task, error) {
	plan, err := orchestrator.NewPlanner(manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		return nil, fmt.Errorf("plan %s on %s: %w", serviceName, hostName, err)
	}
	var onHost []*orchestrator.Task
	for _, task := range plan.AllTasks {
		if task != nil && task.Host == hostName && task.Type == deployName {
			onHost = append(onHost, task)
		}
	}
	if len(onHost) > 1 {
		var byService []*orchestrator.Task
		for _, task := range onHost {
			if task.ServiceID == serviceName {
				byService = append(byService, task)
			}
		}
		onHost = byService
	}
	return onHost, nil
}

// plannedUpgradeTask returns the planner's task that deploys deployName for serviceName on hostName.
func plannedUpgradeTask(manifest *inventory.Manifest, serviceName, deployName, hostName string) (*orchestrator.Task, error) {
	onHost, err := plannedServiceTasks(manifest, serviceName, deployName, hostName)
	if err != nil {
		return nil, err
	}
	switch len(onHost) {
	case 1:
		return onHost[0], nil
	case 0:
		return nil, fmt.Errorf("the manifest plans no %s (%s) task on %s", serviceName, deployName, hostName)
	default:
		names := make([]string, 0, len(onHost))
		for _, task := range onHost {
			names = append(names, task.Name)
		}
		return nil, fmt.Errorf("the manifest plans several %s (%s) tasks on %s (%s); upgrade them through `cluster release apply`", serviceName, deployName, hostName, strings.Join(names, ", "))
	}
}

func deployedArtifactMatches(state *detect.ServiceState, target *gitops.ServiceInfo) bool {
	if state == nil || target == nil || state.Version != target.Version {
		return false
	}
	if state.Mode != "docker" || target.Digest == "" {
		return true
	}
	return dockerImageDigest(state.Metadata["image"]) == target.Digest
}

func dockerImageDigest(image string) string {
	_, digest, ok := strings.Cut(strings.TrimSpace(image), "@")
	if !ok {
		return ""
	}
	return strings.TrimSpace(digest)
}

// saveUpgradedVersion records the deployed version on the IN-MEMORY manifest only, for the rest of this run's steps. It
// does NOT write the manifest to disk: the RESOLVED manifest carries host inventory decrypted+merged from the encrypted
// hosts file, so serializing it would materialize external IPs / SSH users / key-file metadata into plaintext
// cluster.yaml (and clobber comments/order). No completed-release record is persisted anywhere: GitOps holds DESIRED
// release data, and the OBSERVED version lives in actual-state stores (edge node self-report in foghorn.node_components,
// control-plane disk-local detection) — not written by this function.
func saveUpgradedVersion(manifest *inventory.Manifest, serviceName, newVersion, _ string, _ *cobra.Command) {
	if svc, ok := manifest.Services[serviceName]; ok {
		svc.Version = newVersion
		manifest.Services[serviceName] = svc
	} else if iface, ok := manifest.Interfaces[serviceName]; ok {
		iface.Version = newVersion
		manifest.Interfaces[serviceName] = iface
	} else if obs, ok := manifest.Observability[serviceName]; ok {
		obs.Version = newVersion
		manifest.Observability[serviceName] = obs
	}
}

// runUpgradeAll upgrades all enabled services in dependency order.
func runUpgradeAll(cmd *cobra.Command, rc *resolvedCluster, version string, dryRun, skipValidation, yes, noRollback, skipMigrationCheck, skipDataMigrationCheck bool) error {
	manifest := rc.Manifest
	var err error
	version = resolveUpgradeVersion(cmd, manifest, version)

	// Pin the channel to ONE concrete platform version before the loop. `--all` upgrades many services in sequence; if
	// `version` is a moving channel (e.g. "stable"), each per-service runUpgrade re-resolves it independently, so a
	// release published mid-run would tear the cluster across two platform versions. Fetch the release manifest once
	// here, pin that exact tag for every service, and reuse the manifest for the preflight below.
	pinChannel, pinResolved := gitops.ResolveVersion(version)
	gm, err := gitops.FetchFromRepositories(gitops.FetchOptions{}, rc.ReleaseRepos, pinChannel, pinResolved)
	if err != nil {
		return fmt.Errorf("fetch release manifest for --all: %w", err)
	}
	pinnedVersion := strings.TrimSpace(gm.PlatformVersion)
	if !isConcreteVersion(pinnedVersion) {
		return fmt.Errorf("selected release manifest has non-concrete platform_version %q; expected vX.Y.Z", pinnedVersion)
	}
	version = pinnedVersion

	// Build dependency-ordered execution plan
	planner := orchestrator.NewPlanner(manifest)
	plan, err := planner.Plan(context.Background(), orchestrator.ProvisionOptions{
		Phase: orchestrator.PhaseAll,
	})
	if err != nil {
		return fmt.Errorf("failed to build execution plan: %w", err)
	}

	// Same fail-closed classification `release apply` uses: skip pinned provision-only roles (nginx/observability) so
	// `--all` cannot abort after partially upgrading applications, while a missing FrameWorks artifact still fails
	// closed in runUpgrade.
	services, err := classifyUpgradeableServices(cmd, manifest, collectUpgradeableServices(plan))
	if err != nil {
		return err
	}

	// Preflight: every planned artifact must resolve in the fetched manifest BEFORE upgrading any service (image digest
	// for docker; per-host arch binary for native, detected read-only over SSH), so a missing artifact aborts while the
	// cluster is still untouched rather than mid-sequence after earlier services moved.
	preflightPool := ssh.NewPool(30*time.Second, stringFlag(cmd, "ssh-key").Value)
	defer preflightPool.Close()
	archResolver := progressArchResolver(cmd.OutOrStdout(), provisioner.NewBaseProvisioner("preflight", preflightPool).DetectRemoteArch)
	if resolveErr := ensurePlannedArtifactsResolvable(cmd.Context(), gm, manifest, services, archResolver); resolveErr != nil {
		return resolveErr
	}

	if len(services) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No upgradeable services found in manifest.")
		return nil
	}

	// Preflight transition blockers across the WHOLE list BEFORE any confirmation or mutation. The per-service refusal
	// inside runUpgrade would otherwise let predecessors (e.g. Quartermaster) deploy before a later gated service
	// (Foghorn/Chandler) aborts the sequence — a partial deploy. Refuse the entire command up front and route to
	// `release apply`, which runs the transition. (Same reason the artifact preflight above runs before any mutation.)
	if blockErr := preflightReleaseTransitionBlockers(manifest, gm.PlatformVersion, services); blockErr != nil {
		return blockErr
	}
	// Checked for every service up front, so a later service's refusal cannot leave earlier ones moved.
	if rollbackErr := enforceRollbackBoundaries(cmd.Context(), cmd.OutOrStdout(), preflightPool, manifest, releaseServiceMoves(manifest, services, gm.PlatformVersion)); rollbackErr != nil {
		return rollbackErr
	}

	ux.Heading(cmd.OutOrStdout(), fmt.Sprintf("Upgrading %d services (channel: %s, version: %s)", len(services), manifest.ResolvedChannel(), version))
	fmt.Fprintf(cmd.OutOrStdout(), "Order: %s\n\n", strings.Join(services, " -> "))

	if dryRun {
		fmt.Fprintln(cmd.OutOrStdout(), "Dry-run mode: checking each service gate without applying changes.")
	}

	if !dryRun && !yes {
		fmt.Fprintf(os.Stderr, "Upgrade %d services to %s? [y/N]: ", len(services), version)
		reader := bufio.NewReader(os.Stdin)
		response, readErr := reader.ReadString('\n')
		if readErr != nil {
			return fmt.Errorf("failed to read confirmation: %w", readErr)
		}
		response = strings.TrimSpace(strings.ToLower(response))
		if response != "y" && response != "yes" {
			fmt.Fprintln(cmd.OutOrStdout(), "Cancelled")
			return nil
		}
	}

	var succeeded, failed []string
	for i, svc := range services {
		fmt.Fprintf(cmd.OutOrStdout(), "\n[%d/%d] Upgrading %s...\n", i+1, len(services), svc)
		if _, err := runUpgrade(cmd, rc, svc, version, dryRun, skipValidation, true, noRollback, skipMigrationCheck, skipDataMigrationCheck, false); err != nil {
			fmt.Fprintf(cmd.OutOrStderr(), "  ✗ %s failed: %v\n", svc, err)
			failed = append(failed, svc)
			fmt.Fprintf(cmd.OutOrStderr(), "\nStopping upgrade sequence. Succeeded: %v, Failed: %v, Remaining: %v\n",
				succeeded, failed, services[i+1:])
			return fmt.Errorf("upgrade --all stopped: %s failed", svc)
		}
		succeeded = append(succeeded, svc)
	}

	if dryRun {
		ux.Success(cmd.OutOrStdout(), fmt.Sprintf("Dry-run complete: %d service(s) passed upgrade gates", len(succeeded)))
		return nil
	}

	return finishUpgradeAll(cmd, rc, version, len(succeeded))
}

// finishUpgradeAll points the edge targets at the exact version the services
// were upgraded to.
func finishUpgradeAll(cmd *cobra.Command, rc *resolvedCluster, version string, upgraded int) error {
	ux.Heading(cmd.OutOrStdout(), "Syncing edge release target")
	channel, _ := gitops.ResolveVersion(version)
	if err := syncClusterEdgeReleaseTargetPinned(cmd, rc, channel, version, nil); err != nil {
		return fmt.Errorf("the services were already upgraded, but the edge release target sync stopped: %w", err)
	}

	ux.Success(cmd.OutOrStdout(), fmt.Sprintf("All %d services upgraded", upgraded))
	ux.PrintNextSteps(cmd.OutOrStdout(), []ux.NextStep{
		{Cmd: "frameworks cluster status", Why: "Verify deployed versions match the target channel."},
	})
	return nil
}

func waitForHealth(ctx context.Context, check func() error, interval, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastErr error
	for {
		if err := check(); err == nil {
			return nil
		} else {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return lastErr
		case <-ticker.C:
		}
	}
}

func upgradeRollbackSupported(version, mode string) bool {
	version = strings.TrimSpace(version)
	mode = strings.TrimSpace(mode)
	return version != "" && (mode == "docker" || mode == "native")
}

// collectUpgradeableServices extracts deduplicated service IDs from app and
// interface plan tasks. Mesh and infrastructure phases have role/fanout
// semantics and are not valid inputs to runUpgrade's single-service loop.
func collectUpgradeableServices(plan *orchestrator.ExecutionPlan) []string {
	seen := make(map[string]bool)
	var services []string
	for _, batch := range plan.Batches {
		for _, task := range batch {
			if task.Phase == orchestrator.PhaseMesh || task.Phase == orchestrator.PhaseInfrastructure {
				continue
			}
			svcID := task.ServiceID
			if svcID == "privateer" {
				continue
			}
			if !seen[svcID] {
				seen[svcID] = true
				services = append(services, svcID)
			}
		}
	}
	return services
}

// classifyUpgradeableServices is the SHARED, FAIL-CLOSED classification both `release apply` and `upgrade --all` run
// before any mutation. It executes only platform artifacts; managed dependencies and host infrastructure have their
// own lifecycle and are reported explicitly. Everything else is treated as an EXPECTED FrameWorks artifact and
// kept; whether each kept service's image actually resolves in the fetched release manifest is verified separately by
// ensurePlannedArtifactsResolvable (also before mutation), so a missing artifact aborts the release up front rather
// than mid-rollout. A deploy-name that cannot be resolved is a hard error here, not an ignored skip. Alias-aware.
type releaseServiceClasses struct {
	Platform []string
	// ReleasePinned are managed dependencies whose artifact the platform
	// release manifest pins (its external_dependencies, such as go-livepeer),
	// so `release apply` converges them to the target release.
	ReleasePinned  []string
	Dependencies   []string
	Infrastructure []string
}

func classifyReleaseServices(manifest *inventory.Manifest, services []string) (releaseServiceClasses, error) {
	var classes releaseServiceClasses
	for _, svcID := range services {
		deployName, err := classificationDeployName(manifest, svcID)
		if err != nil {
			return releaseServiceClasses{}, fmt.Errorf("cannot classify %q for release: %w", svcID, err)
		}
		switch servicedefs.DeliveryClassFor(deployName) {
		case servicedefs.DeliveryManagedDependency:
			if provisioner.ExternalDependencyForService(deployName) != "" {
				classes.ReleasePinned = append(classes.ReleasePinned, svcID)
			} else {
				classes.Dependencies = append(classes.Dependencies, svcID)
			}
			continue
		case servicedefs.DeliveryHostInfrastructure:
			classes.Infrastructure = append(classes.Infrastructure, svcID)
			continue
		}
		classes.Platform = append(classes.Platform, svcID)
	}
	return classes, nil
}

func classifyUpgradeableServices(cmd *cobra.Command, manifest *inventory.Manifest, services []string) ([]string, error) {
	classes, err := classifyReleaseServices(manifest, services)
	if err != nil {
		return nil, err
	}
	if len(classes.ReleasePinned) > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  release-pinned managed dependencies (artifact pinned by the platform release; `release apply` converges them after the platform services): %s\n", strings.Join(classes.ReleasePinned, ", "))
	}
	if len(classes.Dependencies) > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  managed dependencies (independent pins; inspect with `cluster diff`): %s\n", strings.Join(classes.Dependencies, ", "))
	}
	if len(classes.Infrastructure) > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  host infrastructure (OS/data lifecycle; not release-upgraded): %s\n", strings.Join(classes.Infrastructure, ", "))
	}
	return classes.Platform, nil
}

// ensurePlannedArtifactsResolvable verifies that EVERY classified service actually RESOLVES to a deployable artifact in
// the already-fetched release manifest BEFORE any mutation (migration expand, service upgrade, reconciliation), using
// the service's EFFECTIVE MODE — the manifest's declared mode, or "docker" when omitted, exactly as buildTaskConfig
// resolves it at deploy — not a bare entry-presence check and not a guess from the artifacts present:
//   - native mode: the manifest must carry native binaries and every declared arch must have BOTH a download URL and a
//     checksum (the full identity the deploy-time native provisioner requires). Production control services run mode:
//     native, so checking the image here would validate an unused artifact and miss the binary the deploy installs.
//   - docker mode: provisioner.SelectedReleaseImage must resolve — it applies the registry selector (image_registry /
//     FRAMEWORKS_IMAGE_REGISTRY) and requires a digest, catching a missing selected-registry entry or absent digest
//     that GetServiceInfo alone would pass.
//
// For native services the PER-HOST-ARCHITECTURE binary is also resolved: archResolver detects each planned host's
// OS/arch — the SAME DetectRemoteArch the provisioner uses at deploy — read-only, before any mutation, and the release
// must carry a binary for it (svc.GetBinary), so an arm64-only release can no longer pass preflight for an amd64 host
// and tear the rollout later. Detection is cached per host. A nil archResolver skips only the per-host check (the
// well-formed binary check still runs). All failures are AGGREGATED so one run reports every problem and the whole
// release fails closed while the cluster is untouched. Registry metadata mirrors deploy: image_registry is env-driven,
// so an empty map selects identically.
func ensurePlannedArtifactsResolvable(ctx context.Context, gm *gitops.Manifest, manifest *inventory.Manifest, services []string, archResolver hostArchResolver) error {
	var problems []string
	archCache := map[string]detectedArch{}
	for _, svcID := range services {
		deployName, err := classificationDeployName(manifest, svcID)
		if err != nil {
			return fmt.Errorf("cannot resolve deploy name for planned service %q: %w", svcID, err)
		}
		svc, err := gm.GetServiceInfo(deployName)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s (%s): %v", svcID, deployName, err))
			continue
		}
		// Resolve the SAME effective mode buildTaskConfig deploys with: the manifest's declared mode, or "docker" when
		// omitted (buildTaskConfig's default). Guessing from the available artifacts would let a binaries-only entry with
		// no declared mode pass here as native and then fail at deploy, which defaults it to docker and finds no image.
		mode := plannedServiceMode(manifest, svcID)
		if mode == "" {
			mode = "docker"
		}
		switch mode {
		case "native":
			if err := validateNativeBinariesResolvable(svc); err != nil {
				problems = append(problems, fmt.Sprintf("%s (%s): %v", svcID, deployName, err))
				continue
			}
			hosts, _ := resolveUpgradeHosts(manifest, svcID)
			problems = append(problems, nativeHostArchProblems(ctx, svc, svcID, hosts, archResolver, archCache)...)
		case "docker":
			if _, err := provisioner.SelectedReleaseImage(svc, nil); err != nil {
				problems = append(problems, fmt.Sprintf("%s (%s): %v", svcID, deployName, err))
			}
		default:
			// An explicitly-declared mode the deploy provisioner does not support (only docker/native exist) — it would
			// reject this at deploy, so fail closed here too.
			problems = append(problems, fmt.Sprintf("%s (%s): unsupported deploy mode %q", svcID, deployName, mode))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("release artifacts do not resolve for planned service(s), refusing before mutating the cluster (upgrade the CLI/release or fix the manifest):\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

// hostArchResolver detects a host's OS and Go architecture (e.g. "linux", "amd64"). It matches
// provisioner.BaseProvisioner.DetectRemoteArch, so the preflight resolves architecture exactly as deploy does.
type hostArchResolver func(ctx context.Context, host inventory.Host) (osName, arch string, err error)

// hostArchDetectTimeout bounds one host's architecture probe, so an SSH session that never answers fails that host
// instead of stalling the preflight.
var hostArchDetectTimeout = 30 * time.Second

// progressArchResolver announces each host's architecture probe on out before it runs.
func progressArchResolver(out io.Writer, resolver hostArchResolver) hostArchResolver {
	return func(ctx context.Context, host inventory.Host) (string, string, error) {
		fmt.Fprintf(out, "[preflight] detecting the architecture of %s\n", hostLabel(host))
		return resolver(ctx, host)
	}
}

// detectedArch caches one host's resolution (or its failure) so hosts shared by several services are probed once.
type detectedArch struct {
	os, arch string
	err      error
}

// nativeHostArchProblems confirms the release carries a binary for the detected OS/arch of every host the native
// service will land on — the same per-host selection deploy performs (resolveGenericBinary → svc.GetBinary), done
// read-only before mutation. A detection failure is itself a problem (fail closed: an unreachable/unknowable host
// cannot be proven deployable), and so is a probe that outlives hostArchDetectTimeout. With no resolver or no hosts the
// per-host check is skipped.
func nativeHostArchProblems(ctx context.Context, svc *gitops.ServiceInfo, svcID string, hosts []inventory.Host, archResolver hostArchResolver, cache map[string]detectedArch) []string {
	if archResolver == nil || len(hosts) == 0 {
		return nil
	}
	var problems []string
	for _, h := range hosts {
		da, seen := cache[h.ExternalIP]
		if !seen {
			detectCtx, cancel := context.WithTimeout(ctx, hostArchDetectTimeout)
			os, arch, err := archResolver(detectCtx, h)
			cancel()
			da = detectedArch{os: os, arch: arch, err: err}
			cache[h.ExternalIP] = da
		}
		if da.err != nil {
			problems = append(problems, fmt.Sprintf("%s: cannot detect architecture of host %s: %v", svcID, h.ExternalIP, da.err))
			continue
		}
		if _, err := svc.GetBinary(da.os, da.arch); err != nil {
			problems = append(problems, fmt.Sprintf("%s: release has no %s-%s binary for host %s", svcID, da.os, da.arch, h.ExternalIP))
		}
	}
	return problems
}

// plannedServiceMode returns the deploy mode declared for svcID in the manifest. It returns "" both when svcID is not a
// manifest service/interface/observability entry AND when the entry declares no mode; callers treat "" as the deploy
// default (docker), which is what buildTaskConfig also does for an omitted mode.
func plannedServiceMode(manifest *inventory.Manifest, svcID string) string {
	if cfg, ok := manifest.Services[svcID]; ok {
		return strings.ToLower(strings.TrimSpace(cfg.Mode))
	}
	if cfg, ok := manifest.Interfaces[svcID]; ok {
		return strings.ToLower(strings.TrimSpace(cfg.Mode))
	}
	if cfg, ok := manifest.Observability[svcID]; ok {
		return strings.ToLower(strings.TrimSpace(cfg.Mode))
	}
	return ""
}

// validateNativeBinariesResolvable proves a native service's release entry carries a well-formed binary set: at least
// one binary, and every declared arch has BOTH a download URL and a checksum — the full identity the deploy-time native
// provisioner requires (serviceRoleFingerprint rejects a binary whose url or checksum is empty). Per-host arch
// selection happens at deploy, where the target architecture is detected.
func validateNativeBinariesResolvable(svc *gitops.ServiceInfo) error {
	if len(svc.Binaries) == 0 {
		return fmt.Errorf("native service %s has no binary artifacts in the release manifest", svc.Name)
	}
	var missing []string
	for arch, bin := range svc.Binaries {
		if strings.TrimSpace(bin.URL) == "" {
			missing = append(missing, arch+" (url)")
		}
		if strings.TrimSpace(bin.Checksum) == "" {
			missing = append(missing, arch+" (checksum)")
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("native service %s has incomplete binary identity for: %s", svc.Name, strings.Join(missing, ", "))
	}
	return nil
}

// classificationDeployName resolves a service id to its canonical deploy name (alias-aware) for classification. A
// resolution failure is returned as an error so a malformed alias fails closed rather than being silently kept.
func classificationDeployName(manifest *inventory.Manifest, svcID string) (string, error) {
	if cfg, ok := manifest.Services[svcID]; ok {
		return resolveDeployName(svcID, cfg)
	}
	if cfg, ok := manifest.Interfaces[svcID]; ok {
		return resolveDeployName(svcID, cfg)
	}
	if cfg, ok := manifest.Observability[svcID]; ok {
		return resolveDeployName(svcID, cfg)
	}
	return svcID, nil // not a manifest service/interface/observability key: use the id verbatim
}
