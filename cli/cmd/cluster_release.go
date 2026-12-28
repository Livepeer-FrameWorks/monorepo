package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/releases"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/bootstrap"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/remoteaccess"
	"frameworks/cli/pkg/ssh"
	"frameworks/cli/pkg/watchdog"
	fwv "github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	"gopkg.in/yaml.v3"

	"github.com/spf13/cobra"
)

func newClusterReleaseCmd() *cobra.Command {
	release := &cobra.Command{
		Use:   "release",
		Short: "Apply a cluster release as one ordered, resumable plan",
		Long: `Run a full cluster release as a single ordered plan:

  pre-upgrade host convergence (Privateer seeds, Redis servers and Sentinels,
    Yugabyte, PostgreSQL instances, ClickHouse, Kafka controllers and brokers,
    VictoriaMetrics/Alertmanager/vmagent/vmalert/vmauth,
    nginx/caddy, compose dependencies, declared Kafka topics, MirrorMaker2
    workers; unchanged hosts skipped, changed hosts gated one at a time)
  → service databases and expand migrations
  → service upgrades in dependency order
  → reconciliation transitions interleaved at their declared points
  → stale placement cleanup (service replicas, MirrorMaker2 workers)
  → postdeploy migrations

Contract migrations are intentionally excluded from automatic apply. Run the
printed contract command only after the rollback window closes.

Reconciliation transitions are constrained Check → Apply → Verify nodes registered by
compiled handler id (never shell commands). Each converges a declared invariant against
NATURAL authoritative state, so the plan is RESUMABLE: a rerun after a mid-release failure
re-checks reality and skips whatever is already Complete. Use 'cluster migrate',
'cluster upgrade', and domain-specific repair commands as low-level recovery tools;
'release apply' is the normal path.`,
	}
	release.AddCommand(newClusterReleasePlanCmd())
	release.AddCommand(newClusterReleaseApplyCmd())
	release.AddCommand(newClusterReleaseCompareCmd())
	return release
}

type releasePlanOptions struct {
	version string
}

func newClusterReleasePlanCmd() *cobra.Command {
	opts := releasePlanOptions{}
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Print the complete static release plan without cluster credentials",
		Args:  cobra.NoArgs,
		Long: `Resolve the target release and manifest topology, then print every schema,
platform-artifact, dependency, infrastructure, and reconciliation lifecycle involved.
This command does not decrypt cluster secrets, open SSH tunnels, dial services, or run
live-state gates. Use 'release apply --dry-run' when you also want those live checks.`,
		Example: `  frameworks cluster release plan --manifest ./cluster.yaml --version v0.3.0
  frameworks cluster release plan --version stable`,
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			if err := requirePlatformIfImplicitManifest(rc, cmd.OutOrStdout()); err != nil {
				return err
			}
			return runReleasePlan(cmd, rc, opts)
		},
	}
	cmd.Flags().StringVar(&opts.version, "version", "", "Target version (stable, candidate, rc, v1.2.3); defaults to cluster channel")
	cmd.Flags().Bool(unsafeCLIFloorFlag, false, "UNSAFE: let a non-concrete (dev/unversioned) CLI bypass the release's min_cli_version floor")
	return cmd
}

func runReleasePlan(cmd *cobra.Command, rc *resolvedCluster, opts releasePlanOptions) error {
	manifest := rc.Manifest
	if err := validateRequiredServiceDependencies(manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}
	selector := resolveUpgradeVersion(cmd, manifest, opts.version)
	platformVersion, err := resolveReleasePlatformVersion(rc, selector)
	if err != nil {
		return fmt.Errorf("resolve target platform version: %w", err)
	}
	channel, _ := gitops.ResolveVersion(selector)
	gm, err := fetchReleaseManifestFn(gitops.FetchOptions{}, rc.ReleaseRepos, channel, platformVersion)
	if err != nil {
		return fmt.Errorf("fetch release metadata for compatibility check: %w", err)
	}
	if compatibilityErr := validateFetchedReleaseCompatibility(cmd.ErrOrStderr(), gm, unsafeCLIFloor(cmd)); compatibilityErr != nil {
		return compatibilityErr
	}

	execution, err := orchestrator.NewPlanner(manifest).Plan(cmd.Context(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		return fmt.Errorf("failed to build execution plan: %w", err)
	}
	classes, err := classifyReleaseServices(manifest, collectUpgradeableServices(execution))
	if err != nil {
		return err
	}
	transitions, err := selectReleaseTransitions(platformVersion)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	ux.Heading(out, fmt.Sprintf("Static release plan for %s (platform %s)", selector, platformVersion))
	writeReleaseHostConvergencePlan(out, "1. pre-upgrade host convergence", manifest, planReleaseHostConvergence(execution, manifest), releaseYugabyteEngine(gm))
	writeReleasePlanGroup(out, releasePlanServiceDatabasesStep, releasePlanServiceDatabases(manifest))
	fmt.Fprintln(out, "  3. schema expand migrations")
	writeReleasePlanGroup(out, "4. platform artifact upgrades", classes.Platform)
	writeFoghornCellGatePlan(out, manifest, classes.Platform)
	describeReleasePinnedDependencies(out, planReleasePinnedDependencies(execution))
	if len(transitions) == 0 {
		fmt.Fprintln(out, "  5. release reconciliations: none")
	} else {
		fmt.Fprintln(out, "  5. release reconciliations:")
		for _, transition := range transitions {
			fmt.Fprintf(out, "     · %s after [%s] before [%s]\n", transition.ID(), strings.Join(transition.AfterServices(), ","), strings.Join(transition.BeforeServices(), ","))
		}
	}
	if _, ok := manifest.Services["quartermaster"]; ok {
		fmt.Fprintln(out, "     · then the Quartermaster bootstrap reconcile (service registry, health endpoints, catalog)")
	}
	fmt.Fprintln(out, "  6. stale placement cleanup: platform service replicas and kafka-mirrormaker workers the manifest no longer places")
	if _, ok := manifest.Services["quartermaster"]; ok {
		fmt.Fprintln(out, "     · then the service-cluster assignment reconcile")
	}
	fmt.Fprintln(out, "  7. schema postdeploy migrations")
	if _, ok := manifest.Services["purser"]; ok {
		fmt.Fprintln(out, "     · then the Purser billing reconcile (purser bootstrap + validate)")
	}
	if svc, ok := manifest.Services["commodore"]; ok && svc.Enabled && releases.Supports(platformVersion, releases.CapabilityAccountsBootstrap) {
		fmt.Fprintln(out, "     · then the Commodore accounts reconcile (commodore bootstrap --accounts-only)")
	}
	fmt.Fprintf(out, "  8. schema contract migrations: deferred until the rollback window closes; take a fresh backup first (`cluster migrate --phase contract --to-version %s --backup <completed-backup-path> --yes`)\n", platformVersion)
	writeReleasePlanGroup(out, "managed dependencies (independent manifest pins)", classes.Dependencies)
	writeReleasePlanGroup(out, "host infrastructure (independent OS/data lifecycle)", classes.Infrastructure)
	fmt.Fprintln(out, "  other control-plane desired state: inspect with `cluster control-plane plan`; reconcile explicitly when needed")
	fmt.Fprintln(out, "\nStatic plan complete. No secrets were decrypted and no cluster connections were opened.")
	return nil
}

// releaseYugabyteEngine returns the Yugabyte engine version the release pins,
// or empty when it lists none.
func releaseYugabyteEngine(gm *gitops.Manifest) string {
	if gm == nil {
		return ""
	}
	if infra := gm.GetInfrastructure("yugabyte"); infra != nil {
		return infra.Version
	}
	return ""
}

func writeReleasePlanGroup(out io.Writer, label string, values []string) {
	if len(values) == 0 {
		fmt.Fprintf(out, "  %s: none\n", label)
		return
	}
	fmt.Fprintf(out, "  %s: %s\n", label, strings.Join(values, " -> "))
}

// fetchReleaseManifestFn reads published metadata for release plan and apply compatibility checks.
var fetchReleaseManifestFn = gitops.FetchFromRepositories

// releaseRunMigrateFn, releaseRunUpgradesFn and releaseReconcilePlacementsFn run the migration phases, the service
// upgrades and the placement cleanup of `release apply`. Tests substitute them to observe step order without a cluster.
var (
	releaseRunMigrateFn          = runMigrate
	releaseRunUpgradesFn         = runReleaseUpgradesInterleaved
	releaseReconcilePlacementsFn = reconcileReleasePlacements
	// releasePrepareTierCatalogFn renders the Purser bootstrap desired state
	// before the first mutation and returns the step that applies it.
	releasePrepareTierCatalogFn = prepareReleaseTierCatalog
	// releasePrepareAccountsFn prepares the accounts-only step before mutations.
	releasePrepareAccountsFn = prepareReleaseAccounts
	// releaseRunAccountsBootstrapFn invokes the service with --accounts-only.
	releaseRunAccountsBootstrapFn = runServiceBootstrap
	// releaseRunBootstrapPlanFn prints a service's bootstrap --dry-run plan
	// in the release dry run.
	releaseRunBootstrapPlanFn = runServiceBootstrapPlan
	// releaseNewHostConvergenceFn builds the pre-upgrade host convergence.
	releaseNewHostConvergenceFn = newReleaseHostConvergence
	// releasePrepareQuartermasterBootstrapFn renders the Quartermaster
	// bootstrap desired state before the first mutation and returns the step
	// that applies it.
	releasePrepareQuartermasterBootstrapFn = prepareReleaseQuartermasterBootstrap
	// releaseReconcileAssignmentsFn reconciles the service-cluster assignments.
	releaseReconcileAssignmentsFn = reconcileReleaseServiceAssignments
)

// prepareReleaseQuartermasterBootstrap renders the bootstrap desired state that
// provision and finalize hand to `quartermaster bootstrap`, so a release
// reconciles what the CLI derives for Quartermaster (the service registry and
// each instance's health endpoint override, the service catalog, clusters)
// instead of leaving the values the previous release rendered. The returned
// step is nil when the manifest runs no Quartermaster.
func prepareReleaseQuartermasterBootstrap(cmd *cobra.Command, rc *resolvedCluster, sshPool *ssh.Pool, targetVersion string) (func(ctx context.Context, dryRun bool) error, error) {
	manifest := rc.Manifest
	if _, ok := manifest.Services["quartermaster"]; !ok {
		return nil, nil
	}
	bootstrapYAML, err := rc.releaseBootstrapYAML(cmd)
	if err != nil {
		return nil, err
	}
	var desired bootstrap.Rendered
	if err := yaml.Unmarshal(bootstrapYAML, &desired); err != nil {
		return nil, err
	}
	return func(ctx context.Context, dryRun bool) error {
		if dryRun {
			if err := writeRegistryRetirementPreview(ctx, cmd, rc, sshPool, desired.Quartermaster); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "  dry-run: quartermaster bootstrap would run with the rendered desired state")
			return releaseBootstrapPlan(ctx, cmd, manifest, sshPool, "quartermaster", bootstrapYAML, nil, targetVersion)
		}
		if err := runServiceBootstrap(ctx, cmd, manifest, sshPool, "quartermaster", bootstrapYAML, nil); err != nil {
			return fmt.Errorf("quartermaster bootstrap: %w", err)
		}
		return nil
	}, nil
}

// reconcileReleaseServiceAssignments assigns the manifest's cluster-scoped
// service instances to their clusters in Quartermaster, as provision and
// finalize do, so replicas a release installed or moved are routed.
func reconcileReleaseServiceAssignments(ctx context.Context, cmd *cobra.Command, rc *resolvedCluster, dryRun bool) error {
	manifest := rc.Manifest
	if svc, ok := manifest.Services["quartermaster"]; !ok || !svc.Enabled {
		return nil
	}
	if dryRun {
		fmt.Fprintln(cmd.OutOrStdout(), "  dry-run: service-cluster assignments would be reconciled")
		return nil
	}
	sshKey := stringFlag(cmd, "ssh-key").Value
	runtimeData, err := rc.RuntimeData(ctx, sshKey)
	if err != nil {
		return err
	}
	sess, err := remoteaccess.OpenSession(remoteaccess.Options{
		Manifest:      manifest,
		SSHKeyPath:    sshKey,
		AllowInsecure: isDevProfile(manifest),
	})
	if err != nil {
		return fmt.Errorf("open remote-access session: %w", err)
	}
	defer sess.Close()
	return reconcileServiceClusterAssignments(ctx, cmd, manifest, runtimeData, sess)
}

// prepareReleaseTierCatalog renders the bootstrap desired state that
// provision and finalize hand to `purser bootstrap`, so a release reconciles
// the tier catalog its Purser binary embeds. The returned step is nil when
// the manifest runs no Purser. Its dry run also prints `purser bootstrap
// --dry-run` when Purser is already installed at targetVersion.
func prepareReleaseTierCatalog(cmd *cobra.Command, rc *resolvedCluster, sshPool *ssh.Pool, targetVersion string) (func(ctx context.Context, dryRun bool) error, error) {
	manifest := rc.Manifest
	if _, ok := manifest.Services["purser"]; !ok {
		return nil, nil
	}
	bootstrapYAML, err := rc.releaseBootstrapYAML(cmd)
	if err != nil {
		return nil, err
	}
	var desired bootstrap.Rendered
	if err = yaml.Unmarshal(bootstrapYAML, &desired); err != nil {
		return nil, err
	}
	return func(ctx context.Context, dryRun bool) error {
		if dryRun {
			fmt.Fprintln(cmd.OutOrStdout(), "  dry-run: purser bootstrap and its validate would run with the rendered desired state")
			for _, billing := range desired.Purser.CustomerBilling {
				fmt.Fprintf(cmd.OutOrStdout(), "    billing %s: %s\n", billing.Tenant.Ref, describeReleaseCustomerBilling(billing))
			}
			return releaseBootstrapPlan(ctx, cmd, manifest, sshPool, "purser", bootstrapYAML, nil, targetVersion)
		}
		if err := runServiceBootstrap(ctx, cmd, manifest, sshPool, "purser", bootstrapYAML, nil); err != nil {
			return fmt.Errorf("purser bootstrap: %w", err)
		}
		if err := runServiceBootstrapValidate(ctx, cmd, manifest, sshPool, "purser"); err != nil {
			return fmt.Errorf("purser bootstrap validate: %w", err)
		}
		return nil
	}, nil
}

// prepareReleaseAccounts prepares a catalog-gated accounts-only reconcile and its dry-run report, which also prints
// `commodore bootstrap --dry-run --accounts-only` when Commodore is already installed at targetVersion.
func prepareReleaseAccounts(cmd *cobra.Command, rc *resolvedCluster, sshPool *ssh.Pool, platformVersion, targetVersion string) (func(context.Context, bool) error, error) {
	if !releases.Supports(platformVersion, releases.CapabilityAccountsBootstrap) {
		return nil, nil
	}
	if svc, ok := rc.Manifest.Services["commodore"]; !ok || !svc.Enabled {
		return nil, nil
	}
	rendered, err := rc.releaseBootstrapYAML(cmd)
	if err != nil {
		return nil, err
	}
	var desired bootstrap.Rendered
	if err = yaml.Unmarshal(rendered, &desired); err != nil {
		return nil, err
	}
	return func(ctx context.Context, dryRun bool) error {
		if dryRun {
			fmt.Fprintln(cmd.OutOrStdout(), "  dry-run: commodore bootstrap --accounts-only would run with the rendered desired state")
			for _, account := range desired.Accounts {
				for _, user := range account.Users {
					fmt.Fprintf(cmd.OutOrStdout(), "    account %s: %s\n", account.Tenant.Ref, describeReleaseAccountUser(user))
				}
			}
			return releaseBootstrapPlan(ctx, cmd, rc.Manifest, sshPool, "commodore", rendered, []string{"--accounts-only"}, targetVersion)
		}
		return releaseRunAccountsBootstrapFn(ctx, cmd, rc.Manifest, sshPool, "commodore", rendered, []string{"--accounts-only"})
	}, nil
}

// releaseBootstrapPlan prints the service's bootstrap dry-run plan in the release dry run. Without a target version
// in the release metadata there is no binary to plan with, which the dry run says rather than guessing.
func releaseBootstrapPlan(ctx context.Context, cmd *cobra.Command, manifest *inventory.Manifest, sshPool *ssh.Pool, service string, rendered []byte, extraArgs []string, targetVersion string) error {
	if targetVersion == "" {
		fmt.Fprintf(cmd.OutOrStdout(), "  dry-run: the release metadata names no %s version; its bootstrap plan is not shown\n", service)
		return nil
	}
	if err := releaseRunBootstrapPlanFn(ctx, cmd, manifest, sshPool, service, rendered, extraArgs, targetVersion); err != nil {
		return fmt.Errorf("%s bootstrap dry run: %w", service, err)
	}
	return nil
}

// releaseServiceVersion is the artifact version the release metadata installs for service, or "" when it lists none.
func releaseServiceVersion(gm *gitops.Manifest, service string) string {
	if gm == nil {
		return ""
	}
	info, err := gm.GetServiceInfo(service)
	if err != nil || info == nil {
		return ""
	}
	return info.Version
}

// describeReleaseCustomerBilling names a declared tenant's billing model, tier,
// entitlement overrides and operator grant for the release dry-run.
func describeReleaseCustomerBilling(b bootstrap.CustomerBilling) string {
	parts := []string{b.Model + " " + b.Tier}
	if len(b.EntitlementOverrides) > 0 {
		keys := make([]string, 0, len(b.EntitlementOverrides))
		for key := range b.EntitlementOverrides {
			keys = append(keys, fmt.Sprintf("%s=%v", key, b.EntitlementOverrides[key]))
		}
		sort.Strings(keys)
		parts = append(parts, "overrides "+strings.Join(keys, ","))
	}
	if g := b.OperatorGrant; g != nil {
		grant := "operator grant"
		if g.BaseFee != nil {
			grant += " base fee " + *g.BaseFee
		}
		if g.WaiveUsage {
			grant += ", usage waived"
		}
		if g.Collection != "" {
			grant += ", collection " + g.Collection
		}
		if g.Until != "" {
			grant += ", until " + g.Until
		}
		parts = append(parts, grant+" ("+g.Reason+")")
	}
	return strings.Join(parts, "; ")
}

// describeReleaseAccountUser names a declared user's email, role, platform
// operator flag and wallet for the release dry-run. Passwords never print.
func describeReleaseAccountUser(u bootstrap.AccountUserRendered) string {
	line := u.Email + " " + u.Role
	if u.PlatformOperator {
		line += ", platform operator"
	}
	if u.Wallet != "" {
		line += ", wallet " + u.Wallet
	}
	return line
}

type releaseApplyOptions struct {
	version                      string
	dryRun                       bool
	yes                          bool
	skipValidation               bool
	noRollback                   bool
	completeInterruptedBaselines bool
}

func newClusterReleaseApplyCmd() *cobra.Command {
	opts := releaseApplyOptions{}
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Run the ordered release plan (migrations, reconciliations, upgrades)",
		Example: `  frameworks cluster release apply --dry-run
  frameworks cluster release apply --version stable --yes`,
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			if err := requirePlatformIfImplicitManifest(rc, cmd.OutOrStdout()); err != nil {
				return err
			}
			return runReleaseApply(cmd, rc, opts)
		},
	}
	cmd.Flags().StringVar(&opts.version, "version", "", "Target version (stable, candidate, rc, v1.2.3); defaults to cluster channel")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show the plan and run every gate/Check without mutating anything")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "Skip the confirmation prompt")
	cmd.Flags().BoolVar(&opts.skipValidation, "skip-validation", false, "Skip health validation after each service upgrade")
	cmd.Flags().BoolVar(&opts.noRollback, "no-rollback", false, "Skip automatic rollback on a service health-check failure")
	cmd.Flags().BoolVar(&opts.completeInterruptedBaselines, "complete-interrupted-baselines", false, "Reapply and verify baselines for populated databases without migration provenance")
	cmd.Flags().String(backupFlag, "", "Backup (directory or s3:// URL) taken within the last hour; required when an earlier release's postdeploy migrations are missing or its pending required data migration is irreversible")
	cmd.Flags().Bool(unsafeCLIFloorFlag, false, "UNSAFE: let a non-concrete (dev/unversioned) CLI bypass the release's min_cli_version floor")
	return cmd
}

func runReleaseApply(cmd *cobra.Command, rc *resolvedCluster, opts releaseApplyOptions) error {
	out := cmd.OutOrStdout()
	manifest := rc.Manifest
	if err := validateRequiredServiceDependencies(manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}
	// Every stage of the release reads the cluster through one survey, so a
	// read-only answer one stage got is not asked for again by the next
	// (converge_survey.go).
	surveyCtx := cmd.Context()
	if surveyCtx == nil {
		surveyCtx = context.Background()
	}
	cmd.SetContext(withConvergeSurvey(surveyCtx, newConvergeSurvey()))
	// Resolve once so every release step uses the same concrete version.
	version := resolveUpgradeVersion(cmd, manifest, opts.version)
	platformVersion, err := resolveReleasePlatformVersion(rc, version)
	if err != nil {
		return fmt.Errorf("resolve target platform version: %w", err)
	}
	// Preserve the resolved channel for the pinned edge target.
	releaseChannel, _ := gitops.ResolveVersion(version)

	// Compatibility must be established before migrations mutate the cluster.
	gm, gmErr := fetchReleaseManifestFn(gitops.FetchOptions{}, rc.ReleaseRepos, releaseChannel, platformVersion)
	if gmErr != nil {
		return fmt.Errorf("fetch release metadata for compatibility check: %w", gmErr)
	}
	if compatErr := validateFetchedReleaseCompatibility(cmd.ErrOrStderr(), gm, unsafeCLIFloor(cmd)); compatErr != nil {
		return compatErr
	}

	// Foghorn precedes Chandler because it establishes Chandler's readiness sentinel.
	plan, err := orchestrator.NewPlanner(manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		return fmt.Errorf("failed to build execution plan: %w", err)
	}
	// External roles are provisioned independently and are not release artifacts.
	services, err := classifyUpgradeableServices(cmd, manifest, collectUpgradeableServices(plan))
	if err != nil {
		return err
	}

	sshKey := stringFlag(cmd, "ssh-key").Value
	sshPool := ssh.NewPool(30*time.Second, sshKey)
	defer sshPool.Close()

	// Resolve every artifact before the first cluster mutation.
	archResolver := progressArchResolver(out, provisioner.NewBaseProvisioner("preflight", sshPool).DetectRemoteArch)
	fmt.Fprintf(out, "[preflight] resolving release artifacts for %d planned service(s)\n", len(services))
	if resolveErr := ensurePlannedArtifactsResolvable(cmd.Context(), gm, manifest, services, archResolver); resolveErr != nil {
		if interrupted := preflightInterrupted(cmd.Context()); interrupted != nil {
			return interrupted
		}
		return resolveErr
	}

	// Every running replica must be within the release floor of this move before the first mutation.
	if floorErr := enforceSourceFloor(cmd.Context(), out, rc, sshPool, platformVersion); floorErr != nil {
		return floorErr
	}
	if rollbackErr := enforceRollbackBoundaries(cmd.Context(), out, sshPool, manifest, releaseServiceMoves(manifest, services, gm.PlatformVersion)); rollbackErr != nil {
		return rollbackErr
	}
	// Every earlier release must be finished before this one mutates anything; the per-service gate would otherwise
	// refuse only after host convergence and this release's expand migrations. Its pending required data migrations
	// and missing postdeploy migrations are the exception: this run applies them first, behind their backup gates.
	prior, priorErr := enforcePriorReleasesComplete(cmd.Context(), out, rc, sshPool, platformVersion)
	if priorErr != nil {
		return priorErr
	}
	priorDataMigrations := prior.dataMigrations
	if backupErr := requirePriorDataMigrationBackups(cmd.Context(), cmd, rc, sshPool, priorDataMigrations); backupErr != nil {
		return backupErr
	}
	if backupErr := requirePriorPostdeployBackup(cmd.Context(), cmd, rc, prior.postdeploy); backupErr != nil {
		return backupErr
	}

	// Every transition required by the release must exist in this CLI.
	required, err := selectReleaseTransitions(platformVersion)
	if err != nil {
		return err
	}

	// Ignore transitions with no manifest scopes to converge.
	probeEnv := &reconcileEnv{cmd: cmd, rc: rc, sshPool: sshPool}
	var transitions []ReleaseTransition
	for _, t := range required {
		sc, sErr := t.Scopes(probeEnv)
		if sErr != nil {
			return fmt.Errorf("reconciliation %q scopes: %w", t.ID(), sErr)
		}
		if len(sc) > 0 {
			transitions = append(transitions, t)
		}
	}

	reconcileAccounts, err := releasePrepareAccountsFn(cmd, rc, sshPool, platformVersion, releaseServiceVersion(gm, "commodore"))
	if err != nil {
		return fmt.Errorf("commodore accounts: %w", err)
	}
	reconcileTierCatalog, err := releasePrepareTierCatalogFn(cmd, rc, sshPool, releaseServiceVersion(gm, "purser"))
	if err != nil {
		return fmt.Errorf("purser billing declarations: %w", err)
	}
	reconcileQuartermaster, err := releasePrepareQuartermasterBootstrapFn(cmd, rc, sshPool, releaseServiceVersion(gm, "quartermaster"))
	if err != nil {
		return fmt.Errorf("quartermaster bootstrap: %w", err)
	}

	hostSteps := planReleaseHostConvergence(plan, manifest)
	pinnedDependencies := planReleasePinnedDependencies(plan)
	ux.Heading(out, fmt.Sprintf("Release plan for %s (platform %s)", version, platformVersion))
	if len(priorDataMigrations) > 0 {
		fmt.Fprintf(out, "  0. required data migrations of earlier releases: %s\n", priorDataMigrationList(priorDataMigrations))
	}
	if !prior.postdeploy.empty() {
		fmt.Fprintf(out, "  0. postdeploy migrations of earlier releases, through %s: %s\n", strings.Join(prior.postdeploy.releases(), ", then "), prior.postdeploy.list())
	}
	writeReleaseHostConvergencePlan(out, "1. pre-upgrade host convergence", manifest, hostSteps, releaseYugabyteEngine(gm))
	fmt.Fprintln(out, releaseApplyServiceDatabasesStep)
	fmt.Fprintln(out, "     · read-only Quartermaster report: nodes without an identity key, DNS grants the entitlement migration clears")
	if len(services) == 0 {
		fmt.Fprintln(out, "  3. service upgrades: none pending")
	} else {
		fmt.Fprintf(out, "  3. service upgrades: %s\n", strings.Join(services, " -> "))
		writeFoghornCellGatePlan(out, manifest, services)
	}
	describeReleasePinnedDependencies(out, pinnedDependencies)
	for _, t := range transitions {
		fmt.Fprintf(out, "     · reconcile %q after [%s] before [%s]\n", t.ID(), strings.Join(t.AfterServices(), ","), strings.Join(t.BeforeServices(), ","))
	}
	if reconcileQuartermaster != nil {
		fmt.Fprintln(out, "     · then the Quartermaster bootstrap reconcile (service registry, health endpoints, catalog)")
	}
	fmt.Fprintln(out, "  4. stale placement cleanup (platform service replicas, kafka-mirrormaker workers)")
	if svc, ok := manifest.Services["quartermaster"]; ok && svc.Enabled {
		fmt.Fprintln(out, "     · then the service-cluster assignment reconcile")
	}
	fmt.Fprintln(out, "  5. postdeploy migrations")
	if reconcileTierCatalog != nil {
		fmt.Fprintln(out, "     · then the Purser billing reconcile (purser bootstrap + validate)")
	}
	if reconcileAccounts != nil {
		fmt.Fprintln(out, "     · then the Commodore accounts reconcile (commodore bootstrap --accounts-only)")
	}
	fmt.Fprintf(out, "  6. contract migrations: deferred until the rollback window closes; take a fresh backup first (`cluster migrate --phase contract --to-version %s --backup <completed-backup-path> --yes`)\n", platformVersion)

	// Every service env the release deploys must pass the schema contract, and
	// required operator inputs must exist, before the first mutation.
	var hostConvergence *releaseHostConvergence
	if len(hostSteps) > 0 || len(pinnedDependencies) > 0 {
		hostConvergence, err = releaseNewHostConvergenceFn(cmd, rc, platformVersion, sshPool)
		if err != nil {
			return fmt.Errorf("pre-upgrade host convergence: %w", err)
		}
		hostConvergence.yugabyteEngine = releaseYugabyteEngine(gm)
		if contractErr := hostConvergence.preflightEnvContract(append(slices.Clone(hostSteps), releasePinnedDependencySteps(pinnedDependencies)...)); contractErr != nil {
			return contractErr
		}
	}
	if envErr := preflightReleaseRequiredEnv(cmd.Context(), rc, services, sshKey); envErr != nil {
		return envErr
	}

	if spaceErr := checkReleaseLocalSpace(out); spaceErr != nil {
		return spaceErr
	}
	stagingHosts := releaseStagingHosts(manifest, services, hostSteps, pinnedDependencies)
	if spaceErr := checkReleaseStagingSpace(cmd.Context(), out, stagingHosts, func(ctx context.Context, host inventory.Host, command string) (string, error) {
		return releaseHostCommandFn(ctx, sshPool, host, command)
	}); spaceErr != nil {
		return spaceErr
	}

	// Ask every host step, at once, for its service state and role check, so
	// the operator sees what the release would change before confirming it.
	// Each stage asks for its steps' validations when it starts.
	if hostConvergence != nil {
		if surveyErr := surveyCluster(cmd.Context(), out, "Host survey", hostConvergence.surveySteps(hostSteps, pinnedDependencies, opts.dryRun, false)); surveyErr != nil {
			return surveyErr
		}
	}

	var env *reconcileEnv
	if len(transitions) > 0 {
		qc, jwt, cleanup, qErr := buildReconcileQM(cmd.Context(), rc)
		if qErr != nil {
			return fmt.Errorf("connect to Quartermaster for reconciliation: %w", qErr)
		}
		defer cleanup()
		env = &reconcileEnv{cmd: cmd, rc: rc, sshPool: sshPool, qm: qc, operatorJWT: jwt, dryRun: opts.dryRun}
	}

	if !opts.dryRun && !opts.yes {
		fmt.Fprintf(os.Stderr, "\nApply this release to the cluster? [y/N]: ")
		reader := bufio.NewReader(os.Stdin)
		response, readErr := reader.ReadString('\n')
		if readErr != nil {
			return fmt.Errorf("failed to read confirmation: %w", readErr)
		}
		if r := strings.TrimSpace(strings.ToLower(response)); r != "y" && r != "yes" {
			fmt.Fprintln(out, "Cancelled")
			return nil
		}
	}

	if opts.dryRun {
		if previewErr := releaseDataPreflightFn(cmd.Context(), cmd, rc, sshPool, gm); previewErr != nil {
			return previewErr
		}
	}
	if len(priorDataMigrations) > 0 {
		ux.Subheading(out, "Required data migrations of earlier releases")
		if runErr := runPriorDataMigrations(cmd.Context(), cmd, rc, sshPool, priorDataMigrations, opts.dryRun); runErr != nil {
			return runErr
		}
	}
	if !prior.postdeploy.empty() {
		ux.Subheading(out, "Postdeploy migrations of earlier releases")
		if runErr := runPriorPostdeploy(cmd, rc, prior.postdeploy, opts.dryRun, opts.completeInterruptedBaselines); runErr != nil {
			return runErr
		}
	}

	ux.Subheading(out, "[1/4] Pre-upgrade host convergence")
	if len(hostSteps) == 0 {
		fmt.Fprintln(out, "  no planned hosts in this manifest")
	} else {
		if convergeErr := hostConvergence.run(cmd.Context(), hostSteps, opts.dryRun); convergeErr != nil {
			writeReleaseHostConvergenceResumeHint(cmd.ErrOrStderr(), platformVersion, opts.dryRun)
			return fmt.Errorf("pre-upgrade host convergence: %w", convergeErr)
		}
	}

	ux.Subheading(out, "[2/4] Expand migrations")
	if migrateErr := releaseRunMigrateFn(cmd, rc, opts.dryRun, "expand", true, platformVersion, false, opts.completeInterruptedBaselines); migrateErr != nil {
		return fmt.Errorf("expand migrations: %w", migrateErr)
	}
	// Runs once the expand columns exist and before the upgrades install the
	// binaries that refuse keyless nodes, so operators see who must re-enroll
	// while those nodes are still served.
	runReleasePostExpandReport(cmd.Context(), cmd, rc, sshPool)

	ux.Subheading(out, "[3/4] Service upgrades + reconciliations")
	installed, err := releaseRunUpgradesFn(cmd, rc, env, transitions, services, platformVersion, opts)
	if err != nil {
		writeReleaseResumeHint(cmd.ErrOrStderr(), platformVersion, opts.dryRun)
		return err
	}
	// Runs once the upgraded Quartermaster serves, so the registry rows it
	// writes (such as a changed health endpoint) come from this release's render.
	if reconcileQuartermaster != nil {
		ux.Subheading(out, "Reconciling the Quartermaster bootstrap desired state")
		if err := reconcileQuartermaster(cmd.Context(), opts.dryRun); err != nil {
			writeReleaseResumeHint(cmd.ErrOrStderr(), platformVersion, opts.dryRun)
			return err
		}
	}
	if err := releaseReconcilePlacementsFn(cmd.Context(), cmd, rc, installed, opts.dryRun); err != nil {
		writeReleaseResumeHint(cmd.ErrOrStderr(), platformVersion, opts.dryRun)
		return fmt.Errorf("service placement reconciliation: %w", err)
	}
	// Remove mirror workers only after all consumers have rolled.
	if mmErr := reconcileStaleKafkaMirrorMakerWorkersOverSSH(cmd.Context(), out, rc.Manifest, sshPool, opts.dryRun); mmErr != nil {
		writeReleaseResumeHint(cmd.ErrOrStderr(), platformVersion, opts.dryRun)
		return fmt.Errorf("kafka-mirrormaker worker cleanup: %w", mmErr)
	}
	if err := releaseReconcileAssignmentsFn(cmd.Context(), cmd, rc, opts.dryRun); err != nil {
		writeReleaseResumeHint(cmd.ErrOrStderr(), platformVersion, opts.dryRun)
		return fmt.Errorf("service-cluster assignments: %w", err)
	}
	if err := hostConvergence.runReleasePinnedDependencies(cmd.Context(), pinnedDependencies, opts.dryRun); err != nil {
		writeReleaseResumeHint(cmd.ErrOrStderr(), platformVersion, opts.dryRun)
		return fmt.Errorf("release-pinned managed dependencies: %w", err)
	}
	// The upgraded services now authenticate to Kafka; only then can the
	// clusters stop accepting PLAINTEXT clients.
	if err := hostConvergence.retireKafkaPlaintext(cmd.Context(), opts.dryRun); err != nil {
		writeReleaseResumeHint(cmd.ErrOrStderr(), platformVersion, opts.dryRun)
		return fmt.Errorf("kafka PLAINTEXT retirement: %w", err)
	}

	// Postdeploy migrations gate on, but do not execute, required data migrations.
	ux.Subheading(out, "[4/4] Postdeploy migrations")
	if err := releaseRunMigrateFn(cmd, rc, opts.dryRun, "postdeploy", true, platformVersion, false, opts.completeInterruptedBaselines); err != nil {
		return fmt.Errorf("postdeploy migrations: %w", err)
	}
	// The upgraded Purser embeds this release's tier catalog; provision and
	// finalize are not the only paths that must converge it.
	if reconcileTierCatalog != nil {
		ux.Subheading(out, "Reconciling Purser billing declarations")
		if err := reconcileTierCatalog(cmd.Context(), opts.dryRun); err != nil {
			return fmt.Errorf("purser billing declarations: %w", err)
		}
	}
	if reconcileAccounts != nil {
		ux.Subheading(out, "Reconciling Commodore accounts")
		if err := reconcileAccounts(cmd.Context(), opts.dryRun); err != nil {
			return fmt.Errorf("commodore accounts: %w", err)
		}
	}
	if !opts.dryRun {
		ux.Subheading(out, "Verifying auth release replicas")
		baseCtx := cmd.Context()
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		verifyCtx, cancel := context.WithTimeout(baseCtx, 2*time.Minute)
		defer cancel()
		if err := verifyAuthReleaseConvergence(verifyCtx, manifest, gm, func(ctx context.Context, host inventory.Host, service string) (*detect.ServiceState, error) {
			return detect.NewDetector(sshPool, host).Detect(ctx, service)
		}); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "  Contract migrations remain deferred. After the rollback window closes, run `frameworks cluster migrate --phase contract --to-version %s --dry-run`: its backup gate prints the `backup create` command for exactly the databases it changes. Take that backup, then repeat with --backup <completed-backup-path> --yes in place of --dry-run.\n", platformVersion)

	if reused, asked := convergeSurveyFrom(cmd.Context()).stats(); reused+asked > 0 {
		fmt.Fprintf(out, "  Role checks: %d answered by the surveys, %d asked by their own step.\n", reused, asked)
	}

	if opts.dryRun {
		ux.Success(out, "Dry-run complete: all gates and reconciliation Checks passed; nothing was mutated")
		return nil
	}

	return finishReleaseApply(cmd, rc, releaseChannel, platformVersion, version)
}

// finishReleaseApply publishes the edge release and pins the edge targets to
// it. Foghorn rolls the edges of unpaused targets through their own update
// flow; release apply does not wait for them.
func finishReleaseApply(cmd *cobra.Command, rc *resolvedCluster, releaseChannel, platformVersion, version string) error {
	out := cmd.OutOrStdout()
	ux.Subheading(out, "Syncing edge release target")
	if err := syncClusterEdgeReleaseTargetPinned(cmd, rc, releaseChannel, platformVersion, nil); err != nil {
		return fmt.Errorf("the services were already upgraded, but the edge release target sync stopped: %w", err)
	}
	ux.Success(out, fmt.Sprintf("Release %s applied", version))
	return nil
}

// writeReleaseResumeHint tells the operator how a release that stopped in
// stage 3 continues. Rerunning is safe because every earlier stage is
// idempotent: converged hosts and applied expand migrations are skipped, and a
// replica already on the target version is redeployed only when its role
// precheck reports a configuration change.
func writeReleaseResumeHint(w io.Writer, platformVersion string, dryRun bool) {
	if dryRun {
		return
	}
	fmt.Fprintf(w, "\nRelease apply stopped before postdeploy migrations; they have not run.\n")
	fmt.Fprintf(w, "After fixing the cause, rerun `frameworks cluster release apply --version %s` to resume: replicas already on %s whose configuration matches report up to date and are skipped; the others converge.\n", platformVersion, platformVersion)
}

// writeReleaseHostConvergenceResumeHint tells the operator how a release that
// stopped in host convergence continues: nothing past that stage ran, and a
// rerun skips every host the role precheck finds converged.
func writeReleaseHostConvergenceResumeHint(w io.Writer, platformVersion string, dryRun bool) {
	if dryRun {
		return
	}
	fmt.Fprintf(w, "\nRelease apply stopped in pre-upgrade host convergence; no migration or service upgrade has run.\n")
	fmt.Fprintf(w, "After fixing the cause, rerun `frameworks cluster release apply --version %s` to resume: hosts already converged are skipped.\n", platformVersion)
}

// resolveReleasePlatformVersion resolves a version SELECTOR (channel or concrete) to a concrete vX.Y.Z platform
// version via the GitOps release manifest — the value migrations and transition selection require.
func resolveReleasePlatformVersion(rc *resolvedCluster, selector string) (string, error) {
	return resolveConcretePlatformVersion(rc.ReleaseRepos, selector, gitops.FetchOptions{})
}

// resolveConcretePlatformVersion is the single selector resolver shared by `release apply --version` and
// `provision --version`: a concrete vX.Y.Z is used as given, and a channel resolves to the platform_version of the
// release manifest it points at.
func resolveConcretePlatformVersion(releaseRepos []string, selector string, opts gitops.FetchOptions) (string, error) {
	selector = strings.TrimSpace(selector)
	if isConcreteVersion(selector) {
		return selector, nil
	}
	channel, v := gitops.ResolveVersion(selector)
	if !isConcreteVersion(v) {
		gm, err := gitops.FetchFromRepositories(opts, releaseRepos, channel, v)
		if err != nil {
			return "", fmt.Errorf("cannot resolve %q to a concrete version: %w", selector, err)
		}
		v = strings.TrimSpace(gm.PlatformVersion)
	}
	if !isConcreteVersion(v) {
		return "", fmt.Errorf("cannot resolve %q to a concrete vX.Y.Z (got %q)", selector, v)
	}
	return v, nil
}

// validateFetchedReleaseCompatibility fails closed BEFORE any migration or upgrade when the FETCHED release metadata
// says this CLI is too old, or requires a reconciliation transition this CLI's compiled registry does not implement.
// Carrying min_cli_version + required_transitions in the FETCHED manifest (not only the CLI's embedded catalog) lets a
// release raise the floor for any CLI that ALREADY runs this check — it reads the requirement from the release rather
// than only its own compiled knowledge.
//
// This is NOT a guarantee against a genuinely OLD CLI: a binary predating this validation ignores the additive metadata
// fields entirely and cannot be "told" to stop. There is no format-breaking parser or server-side gate that would force
// an arbitrarily old client to fail closed. The real operational rule is therefore: **upgrade the CLI before applying a
// release** (the release docs state the min CLI version). This check backstops the common case (a CLI new enough to have
// it but below the release's floor); it does not, and cannot, backstop a pre-check CLI.
func validateFetchedReleaseCompatibility(out io.Writer, gm *gitops.Manifest, allowUnsafe bool) error {
	if gm == nil {
		return nil
	}
	// Shared fail-closed floor: a non-concrete local build no longer slips past this fetched-manifest gate (it is
	// refused unless --unsafe-ignore-cli-version-floor), and it is the SAME checker the embedded-catalog gate uses, so
	// `release apply` cannot pass this early check and then fail later at a stricter per-service gate.
	if err := checkCLIVersionFloor(out, gm.MinCLIVersion, allowUnsafe); err != nil {
		return err
	}
	for _, id := range gm.RequiredTransitions {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := releaseTransitionRegistry[id]; !ok {
			return fmt.Errorf("release %s requires the reconciliation transition %q which this CLI does not implement "+
				"(the fetched release metadata declares it required) — upgrade the frameworks CLI before deploying", gm.PlatformVersion, id)
		}
	}

	// The fetched manifest is the AUTHORITY for which reconciliation transitions this release requires, but execution
	// derives them from the embedded catalog (selectReleaseTransitions). BIND the two so authority and execution cannot
	// diverge: the fetched required-transition set must EQUAL the embedded catalog's set for this platform version. A
	// disagreement means this CLI's compiled catalog and the release's declaration differ — fail closed rather than run
	// a different set of transitions than the release declares.
	embeddedIDs, eErr := releases.RequiredTransitionIDs(gm.PlatformVersion)
	if eErr != nil {
		return fmt.Errorf("read embedded release-transition catalog for %s: %w", gm.PlatformVersion, eErr)
	}
	if diff := stringSetDisagreement(gm.RequiredTransitions, embeddedIDs); diff != "" {
		return fmt.Errorf("release %s required-transition set disagrees between the fetched manifest (authoritative) and this CLI's catalog: %s — align/upgrade the CLI before deploying", gm.PlatformVersion, diff)
	}
	return checkFetchedSourceFloor(gm, sourceFloorForFn)
}

// checkFetchedSourceFloor binds the fetched release's min_source_version to the floor this CLI's catalog derives for
// the same release; the source-floor gate enforces the embedded value, so the two must agree. A release this catalog
// does not declare is refused by the pre-deploy catalog gate; here it only fails when it declares a floor this CLI
// cannot enforce.
func checkFetchedSourceFloor(gm *gitops.Manifest, floorFor func(string) (string, bool)) error {
	embedded, known := floorFor(gm.PlatformVersion)
	if !known {
		if gm.MinSourceVersion != "" {
			return fmt.Errorf("release %s declares min_source_version %s but is not in this CLI's release catalog; upgrade the frameworks CLI before deploying", gm.PlatformVersion, gm.MinSourceVersion)
		}
		return nil
	}
	if gm.MinSourceVersion != embedded {
		return fmt.Errorf("release %s min_source_version disagrees between the fetched manifest (%q) and this CLI's catalog (%q); align or upgrade the CLI before deploying", gm.PlatformVersion, gm.MinSourceVersion, embedded)
	}
	return nil
}

// stringSetDisagreement returns "" when a and b contain the same set of non-empty (trimmed) strings, ignoring order and
// duplicates; otherwise it describes which entries appear in only one side.
func stringSetDisagreement(a, b []string) string {
	set := func(ss []string) map[string]struct{} {
		m := map[string]struct{}{}
		for _, s := range ss {
			if s = strings.TrimSpace(s); s != "" {
				m[s] = struct{}{}
			}
		}
		return m
	}
	as, bs := set(a), set(b)
	var onlyA, onlyB []string
	for s := range as {
		if _, ok := bs[s]; !ok {
			onlyA = append(onlyA, s)
		}
	}
	for s := range bs {
		if _, ok := as[s]; !ok {
			onlyB = append(onlyB, s)
		}
	}
	if len(onlyA) == 0 && len(onlyB) == 0 {
		return ""
	}
	sort.Strings(onlyA)
	sort.Strings(onlyB)
	var parts []string
	if len(onlyA) > 0 {
		parts = append(parts, fmt.Sprintf("declared by the fetched manifest but not this CLI's catalog: %v", onlyA))
	}
	if len(onlyB) > 0 {
		parts = append(parts, fmt.Sprintf("in this CLI's catalog but not the fetched manifest: %v", onlyB))
	}
	return strings.Join(parts, "; ")
}

// isConcreteCLIVersion reports whether v is a real SemVer the min-CLI floor can compare against (vX.Y.Z[...]), as
// opposed to a dev/unversioned build like "dev"/"unknown"/"".
func isConcreteCLIVersion(v string) bool {
	v = strings.TrimSpace(v)
	return isConcreteVersion(v) || isConcreteVersion("v"+v)
}

// unsafeCLIFloorFlag opts a non-concrete (dev/unversioned) CLI past a release's min_cli_version floor. It is registered
// on `cluster release`/`upgrade`/`provision` and read per-invocation from the command (not bound to a shared package
// var — that would data-race when the command tree is built concurrently, and leak between tests).
const unsafeCLIFloorFlag = "unsafe-ignore-cli-version-floor"

// unsafeCLIFloor reports whether the operator passed --unsafe-ignore-cli-version-floor on cmd. Absent flag ⇒ false.
func unsafeCLIFloor(cmd *cobra.Command) bool {
	v, _ := cmd.Flags().GetBool(unsafeCLIFloorFlag) //nolint:errcheck // a command without the flag defaults to false
	return v
}

// checkCLIVersionFloor enforces a release's min_cli_version floor against this CLI's embedded version, FAIL CLOSED. It
// is the SINGLE checker shared by the fetched-manifest gate (validateFetchedReleaseCompatibility) and the embedded-
// catalog gate (enforceCatalogPath), so a local build cannot satisfy one path while implicitly bypassing the other. A
// non-concrete version (dev/unknown/unversioned/empty) cannot be compared against the floor, so it is REFUSED unless
// allowUnsafe (the --unsafe-ignore-cli-version-floor escape hatch) downgrades the refusal to a loud warning on out. A
// concrete SemVer below the floor is always refused. required == "" is a no-op.
func checkCLIVersionFloor(out io.Writer, required string, allowUnsafe bool) error {
	required = strings.TrimSpace(required)
	if required == "" {
		return nil
	}
	shown := strings.TrimSpace(fwv.Version)
	if shown == "" {
		shown = "<none>"
	}
	// A `git describe` build reports vX.Y.Z-<N>-g<sha>: N commits PAST the tag, i.e. newer than it, but SemVer reads
	// that tail as a prerelease sorting below the tag and below its rc's. Compare such a build as the tag it descends
	// from; a released or rc version is unaffected.
	current := releases.StripGitDescribeSuffix(fwv.Version)
	if !isConcreteCLIVersion(current) {
		if allowUnsafe {
			fmt.Fprintf(out, "WARNING: this frameworks CLI reports a non-concrete version %q that cannot be verified against the release's min_cli_version %s; --%s is set, so the floor is BYPASSED. This is unsupported for a real deploy.\n", shown, required, unsafeCLIFloorFlag)
			return nil
		}
		return fmt.Errorf("this frameworks CLI reports a non-concrete version %q that cannot be verified against the release's required minimum (min_cli_version %s); build/install a released CLI, or pass --%s to bypass (unsupported)", shown, required, unsafeCLIFloorFlag)
	}
	if releases.CompareSemver(current, required) < 0 {
		return fmt.Errorf("this frameworks CLI (%s) is older than the release's required minimum (min_cli_version %s) — upgrade the CLI before deploying", current, required)
	}
	return nil
}

// assertProvisionSatisfiesTransitions fails closed unless EVERY required transition can be established by a clean
// `cluster provision`, classified by ProvisionDisposition:
//
//   - ProvisionMustExecute (the safe default/zero value): the transition converges EXISTING state and can only be
//     established by the reconciler. A clean provision does not run the Check→Apply→Verify DAG, so it refuses and routes
//     to `release apply` rather than silently omitting a required convergence step.
//   - ProvisionEstablishedByBootstrap: the desired-state bootstrap establishes the invariant during install, via the
//     services the transition names in AfterServices. Provision does NOT take this on faith — it holds the claim to its
//     stated mechanism by requiring every establishing AfterService to be an ENABLED service in this provision manifest.
//     A transition that claims bootstrap-establishment whose establishing service is not part of this provision fails
//     closed, so a mis-declared future transition cannot silently pass an install.
func assertProvisionSatisfiesTransitions(platformVersion string, plannedDeploys map[string]bool, transitions []ReleaseTransition) error {
	for _, t := range transitions {
		// Applicability is phase-aware, but an EMPTY boundary is NOT a skip. A transition only ceases to apply when it
		// GATES specific services (non-empty BeforeServices) and NONE of them are scheduled in this partial provision —
		// e.g. `--only infrastructure`, which schedules no Foghorn/Chandler. A transition with an empty BeforeServices
		// gates nothing in particular and is treated as globally applicable, so its disposition is still evaluated: the
		// ProvisionMustExecute zero value must fail closed, never be silently skipped because the boundary was left empty.
		before := t.BeforeServices()
		if len(before) > 0 && !anyPlanned(before, plannedDeploys) {
			continue
		}
		switch t.ProvisionDisposition() {
		case ProvisionEstablishedByBootstrap:
			after := t.AfterServices()
			// A bootstrap-established claim MUST name the establishing service(s). An empty list proves nothing — it
			// would let a future transition assert install-time satisfaction with no mechanism at all — so refuse it.
			if len(after) == 0 {
				return fmt.Errorf("release %s transition %q (%s) claims a clean provision establishes it but names no establishing service (AfterServices is empty) — it proves nothing; make it name its bootstrap provider or run `frameworks cluster release apply`", platformVersion, t.ID(), t.Title())
			}
			// Each establishing service must be SCHEDULED in this provision's plan for this phase (not merely enabled in
			// the manifest): if the bootstrap provider is not being deployed this run, its invariant is not established.
			for _, svc := range after {
				if !plannedDeploys[svc] {
					return fmt.Errorf("release %s transition %q (%s) claims a clean provision establishes it via %q, but %q is not scheduled in this provision plan — its bootstrap mechanism will not run; run `frameworks cluster release apply` instead", platformVersion, t.ID(), t.Title(), svc, svc)
				}
			}
		default:
			return fmt.Errorf("release %s requires reconciliation transition %q (%s) which a clean `cluster provision` does not execute — run `frameworks cluster release apply` for this release instead", platformVersion, t.ID(), t.Title())
		}
	}
	return nil
}

// anyPlanned reports whether any of services is scheduled in this provision plan (plannedDeploys).
func anyPlanned(services []string, plannedDeploys map[string]bool) bool {
	for _, s := range services {
		if plannedDeploys[s] {
			return true
		}
	}
	return false
}

// selectReleaseTransitions returns the compiled transitions required for the target platform version, per the
// versioned catalog. A required id absent from the compiled registry fails closed (outdated CLI).
func selectReleaseTransitions(target string) ([]ReleaseTransition, error) {
	required, err := releases.ReleaseTransitionsUpTo(target)
	if err != nil {
		return nil, fmt.Errorf("read release-transition catalog: %w", err)
	}
	var selected []ReleaseTransition
	for _, req := range required {
		t, ok := releaseTransitionRegistry[req.ID]
		if !ok {
			return nil, fmt.Errorf("release to %s requires the reconciliation transition %q (introduced in %s) which this CLI does not implement — upgrade the CLI before running the release", target, req.ID, req.IntroducedIn)
		}
		selected = append(selected, t)
	}
	return selected, nil
}

// releaseStep is one node in the interleaved plan: either a service upgrade or a reconciliation transition.
type releaseStep struct {
	upgradeService string // service id to upgrade, or ""
	transition     ReleaseTransition
}

// planReleaseSequence interleaves reconciliation transitions with the dependency-ordered service list. A transition
// runs at its declared point: after all its AfterServices are current (already at target — i.e. not in this release —
// or upgraded earlier in the sequence) and before any of its BeforeServices upgrade. Transitions whose BeforeServices
// are not in this release run at the end. It is PURE (no I/O) so the ordering contract is unit-testable. It errors on
// a release-ordering violation (a BeforeService about to upgrade while an AfterService prerequisite is still pending).
func planReleaseSequence(services []string, deployOf func(string) string, transitions []ReleaseTransition) ([]releaseStep, error) {
	willUpgrade := map[string]bool{}
	for _, svcID := range services {
		willUpgrade[deployOf(svcID)] = true
	}
	upgraded := map[string]bool{}
	pending := append([]ReleaseTransition{}, transitions...)
	var steps []releaseStep

	afterSatisfied := func(t ReleaseTransition) (bool, []string) {
		var missing []string
		for _, a := range t.AfterServices() {
			if !upgraded[a] && willUpgrade[a] {
				missing = append(missing, a)
			}
		}
		return len(missing) == 0, missing
	}
	runDue := func(beforeDeploy string) error {
		var still []ReleaseTransition
		for _, t := range pending {
			due := false
			if beforeDeploy == "" {
				ok, _ := afterSatisfied(t)
				due = ok
			} else if stringInSlice(beforeDeploy, t.BeforeServices()) {
				ok, missing := afterSatisfied(t)
				if !ok {
					return fmt.Errorf("reconciliation %q must run before %s but its prerequisite service(s) %v are not upgraded — release-ordering bug", t.ID(), beforeDeploy, missing)
				}
				due = true
			}
			if due {
				steps = append(steps, releaseStep{transition: t})
			} else {
				still = append(still, t)
			}
		}
		pending = still
		return nil
	}

	for _, svcID := range services {
		if err := runDue(deployOf(svcID)); err != nil {
			return nil, err
		}
		steps = append(steps, releaseStep{upgradeService: svcID})
		upgraded[deployOf(svcID)] = true
	}
	if err := runDue(""); err != nil {
		return nil, err
	}
	return steps, nil
}

// runReleaseUpgradesInterleaved plans the interleaved sequence and executes it.
func runReleaseUpgradesInterleaved(cmd *cobra.Command, rc *resolvedCluster, env *reconcileEnv, transitions []ReleaseTransition, services []string, version string, opts releaseApplyOptions) (map[string]struct{}, error) {
	installed := map[string]struct{}{}
	steps, err := planReleaseSequence(services, func(svcID string) string { return releaseDeployName(rc.Manifest, svcID) }, transitions)
	if err != nil {
		return nil, err
	}
	// Every replica's questions are asked at once before the first upgrade;
	// each upgrade reads its answers (cluster_release_survey.go).
	replicas := newReleaseReplicaSurvey(cmd, rc, version, opts.dryRun)
	defer replicas.close()
	if surveyErr := replicas.all(services); surveyErr != nil {
		return nil, surveyErr
	}
	upgradeIdx, total := 0, len(services)
	for _, step := range steps {
		if step.transition != nil {
			if err := runReleaseTransition(cmd, env, step.transition, opts.dryRun); err != nil {
				return nil, err
			}
			continue
		}
		upgradeIdx++
		fmt.Fprintf(cmd.OutOrStdout(), "\n[upgrade %d/%d] %s\n", upgradeIdx, total, step.upgradeService)
		// A cancelled command starts no further upgrade.
		if surveyErr := replicas.refresh(step.upgradeService); surveyErr != nil {
			return nil, surveyErr
		}
		if ctxErr := cmd.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		result, err := runUpgrade(cmd, rc, step.upgradeService, version, opts.dryRun, opts.skipValidation, true, opts.noRollback, false, false, true)
		if err != nil {
			return nil, fmt.Errorf("upgrade %s: %w", step.upgradeService, err)
		}
		if result.installed {
			installed[releaseDeployName(rc.Manifest, step.upgradeService)] = struct{}{}
		}
	}
	return installed, nil
}

// releaseTransitionStallWindow bounds one reconciliation's silence: a scope's check, or its apply and verify.
var releaseTransitionStallWindow = 5 * time.Minute

// runReleaseTransition runs one transition's Check across its scopes and, for Pending scopes, Apply + Verify (unless
// dry-run). A Blocked scope halts the release.
func runReleaseTransition(cmd *cobra.Command, env *reconcileEnv, t ReleaseTransition, dryRun bool) (err error) {
	if env == nil {
		return fmt.Errorf("reconciliation %q required but no Quartermaster client was built", t.ID())
	}
	out := cmd.OutOrStdout()
	baseCtx := cmd.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	// Bounded by silence, not by the scope count: each scope checked, and each scope applied and verified, is progress.
	ctx, progress := watchdog.Start(baseCtx, "reconciliation "+t.ID(), releaseTransitionStallWindow)
	defer progress.Stop()
	defer func() { err = progress.Err(err) }()

	scopes, err := t.Scopes(env)
	if err != nil {
		return fmt.Errorf("reconciliation %q scopes: %w", t.ID(), err)
	}
	if len(scopes) == 0 {
		return nil
	}
	converger, hasConverger := t.(releaseSideStateConverger)
	fmt.Fprintf(out, "\n[reconcile] %s (%s)\n", t.Title(), t.ID())
	for _, scope := range scopes {
		chk := t.Check(ctx, env, scope)
		fmt.Fprintf(out, "  %s: %s — %s\n", scope.Label, chk.Status, chk.Detail)
		progress.Report(fmt.Sprintf("checked %s: %s", scope.Label, chk.Status))
		switch chk.Status {
		case ReconcileNotApplicable:
			continue
		case ReconcileComplete:
			// Even when the invariant already holds, converge any derived side-state so a resumed release presents the
			// same in-process state to downstream checks as the original run.
			if hasConverger {
				if err := converger.ConvergeSideState(ctx, env, scope); err != nil {
					return fmt.Errorf("reconciliation %q converge side-state for %s: %w", t.ID(), scope.Label, err)
				}
			}
			continue
		case ReconcileBlocked:
			return fmt.Errorf("reconciliation %q is BLOCKED for %s: %s", t.ID(), scope.Label, chk.Detail)
		case ReconcilePending:
			// Validate Apply's authorization precondition now so --dry-run fails the same way the real run would.
			if strings.TrimSpace(env.operatorJWT) == "" {
				return fmt.Errorf("reconciliation %q would apply for %s but requires a platform-operator login (no operator JWT available)", t.ID(), scope.Label)
			}
			if dryRun {
				fmt.Fprintf(out, "    [DRY-RUN] would apply%s\n", irreversibleNote(t))
				// Overlay the would-be state (in-memory only) so downstream gates in this dry-run see what the real
				// run would produce, not the stale pre-transition state.
				if hasConverger {
					if err := converger.PreviewSideState(ctx, env, scope); err != nil {
						return fmt.Errorf("reconciliation %q preview for %s: %w", t.ID(), scope.Label, err)
					}
				}
				continue
			}
			fmt.Fprintf(out, "    applying%s...\n", irreversibleNote(t))
			if err := t.Apply(ctx, env, scope); err != nil {
				return fmt.Errorf("reconciliation %q apply for %s: %w", t.ID(), scope.Label, err)
			}
			if err := t.Verify(ctx, env, scope); err != nil {
				return fmt.Errorf("reconciliation %q verify for %s: %w", t.ID(), scope.Label, err)
			}
			fmt.Fprintf(out, "    ✓ applied and verified\n")
			progress.Report("applied and verified " + scope.Label)
		default:
			return fmt.Errorf("reconciliation %q returned unknown status %q for %s", t.ID(), chk.Status, scope.Label)
		}
	}
	return nil
}

func irreversibleNote(t ReleaseTransition) string {
	if t.Irreversible() {
		return " (irreversible — stays committed if a later step rolls back)"
	}
	return ""
}

// releaseDeployName resolves a service id to its deploy name (alias-aware); infrastructure ids map to themselves.
func releaseDeployName(manifest *inventory.Manifest, serviceID string) string {
	if svc, ok := manifest.Services[serviceID]; ok {
		if dn, err := resolveDeployName(serviceID, svc); err == nil {
			return dn
		}
	}
	if svc, ok := manifest.Interfaces[serviceID]; ok {
		if dn, err := resolveDeployName(serviceID, svc); err == nil {
			return dn
		}
	}
	if svc, ok := manifest.Observability[serviceID]; ok {
		if dn, err := resolveDeployName(serviceID, svc); err == nil {
			return dn
		}
	}
	return serviceID
}

func stringInSlice(s string, list []string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// releaseBootstrapYAML renders one invocation's service-owned bootstrap declarations.
func (rc *resolvedCluster) releaseBootstrapYAML(cmd *cobra.Command) ([]byte, error) {
	rc.bootstrapYAMLOnce.Do(func() {
		sharedEnv, err := rc.PreparedSharedEnv()
		if err != nil {
			rc.bootstrapYAMLErr = fmt.Errorf("load manifest env_files: %w", err)
			return
		}
		rc.bootstrapYAML, rc.bootstrapYAMLErr = renderBootstrapYAML(cmd, rc.Manifest, filepath.Dir(rc.ManifestPath), sharedEnv)
	})
	return rc.bootstrapYAML, rc.bootstrapYAMLErr
}
