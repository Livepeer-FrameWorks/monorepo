package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/readiness"
	"frameworks/cli/internal/ux"
	"frameworks/cli/pkg/bootstrap"
	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/detect"
	fwgitops "frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/health"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/remoteaccess"
	fwssh "frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

func newClusterCmd() *cobra.Command {
	cluster := &cobra.Command{
		Use:   "cluster",
		Short: "Cluster infrastructure management (central/regional control planes)",
		Long: `Manage central and regional FrameWorks clusters including:
  - Infrastructure tier (Postgres, Kafka, ClickHouse)
  - Application services (Quartermaster, Commodore, Bridge, Periscope, etc.)
  - Interface services (Nginx/Caddy, Chartroom, Foredeck, Logbook)

Manifest-source selection is shared across all subcommands via these
persistent flags. Set a default via 'frameworks setup' or pass them per
invocation. Explicit flags always win over saved context defaults.`,
	}

	cluster.PersistentFlags().String("manifest", "", "path to a single cluster.yaml (overrides gitops sources)")
	cluster.PersistentFlags().String("database-deployment", "", "SQL deployment to administer (primary or a named database_deployments entry)")
	cluster.PersistentFlags().String("gitops-dir", "", "path to a local gitops repo (uses <dir>/clusters/<cluster>/cluster.yaml)")
	cluster.PersistentFlags().String("github-repo", "", "GitHub repo (owner/repo) to fetch the manifest from")
	cluster.PersistentFlags().String("github-ref", "", "branch/tag for --github-repo (default 'main')")
	cluster.PersistentFlags().String("cluster", "", "cluster name within the gitops repo (e.g. 'production')")
	cluster.PersistentFlags().String("age-key", "", "path to an age private key for SOPS-encrypted files (default: $SOPS_AGE_KEY_FILE)")
	cluster.PersistentFlags().String("ssh-key", "", "SSH private key path (overrides ssh-agent/ssh_config defaults)")
	cluster.PersistentFlags().Int64("github-app-id", 0, "GitHub App ID (for --github-repo)")
	cluster.PersistentFlags().Int64("github-installation-id", 0, "GitHub Installation ID (for --github-repo)")
	cluster.PersistentFlags().String("github-private-key", "", "path to GitHub App private key PEM (for --github-repo)")

	cluster.AddCommand(newClusterDetectCmd())
	cluster.AddCommand(newClusterDoctorCmd())
	cluster.AddCommand(newClusterStatusCmd())
	cluster.AddCommand(newClusterDriftCmd())
	cluster.AddCommand(newClusterDiffCmd())
	cluster.AddCommand(newClusterApplyCmd())
	cluster.AddCommand(newClusterProvisionCmd())
	cluster.AddCommand(newClusterControlPlaneCmd())
	cluster.AddCommand(newClusterFinalizeCmd())
	cluster.AddCommand(newClusterInitCmd())
	cluster.AddCommand(newClusterClickHouseCmd())
	cluster.AddCommand(newClusterLogsCmd())
	cluster.AddCommand(newClusterStackTargetCmd())
	cluster.AddCommand(newClusterSnapshotCmd())
	cluster.AddCommand(newClusterRestartCmd())
	cluster.AddCommand(newClusterStopCmd())
	cluster.AddCommand(newClusterUpgradeCmd())
	cluster.AddCommand(newClusterReleaseCmd())
	cluster.AddCommand(newClusterStorageCmd())
	cluster.AddCommand(newClusterBackupCmd())
	cluster.AddCommand(newClusterRestoreCmd())
	cluster.AddCommand(newClusterRestoreFenceCmd())
	cluster.AddCommand(newClusterDiagnoseCmd())
	cluster.AddCommand(newClusterSyncGeoIPCmd())
	cluster.AddCommand(newClusterSetChannelCmd())
	cluster.AddCommand(newClusterPreflightCmd())
	cluster.AddCommand(newClusterMigrateCmd())
	cluster.AddCommand(newClusterDataMigrateCmd())
	cluster.AddCommand(newClusterYugabyteCmd())
	cluster.AddCommand(newClusterSeedCmd())
	cluster.AddCommand(newClusterNodesCmd())
	cluster.AddCommand(newClusterReleasesCmd())
	cluster.AddCommand(newClusterEdgesCmd())
	cluster.AddCommand(newClusterSkipperCmd())
	cluster.AddCommand(newClusterOSCmd())
	cluster.AddCommand(newClusterMetabaseCmd())
	cluster.AddCommand(newClusterGrafanaCmd())
	cluster.AddCommand(newClusterSecretsCmd())

	return cluster
}

type resolvedCluster struct {
	warningWriter io.Writer
	envSource     *resolvedCluster
	Manifest      *inventory.Manifest
	ManifestPath  string
	AgeKey        string
	Source        inventory.ManifestSource
	Cluster       string
	ReleaseRepos  []string
	Cleanup       func()

	// Persona and ContextName describe the active CLI context (if any) at the
	// time the manifest was resolved. Lifecycle commands gate on these so a
	// non-platform context can't accidentally feed implicit manifest state
	// into platform-only operations like provision/init/migrate.
	Persona     fwcfg.Persona
	ContextName string
	// ContextSystemTenantID is the last Quartermaster-resolved identity saved
	// by provisioning or control-plane reconciliation. Deep doctor resolves it live;
	// runtime rendering can use the saved value for Quartermaster recovery.
	ContextSystemTenantID string

	// ClusterOverridesContext is true when --cluster selected a cluster other
	// than the one the active context's gitops source names, so a
	// context-sourced manifest still describes a different cluster.
	ClusterOverridesContext bool

	// SourcePersistsManifest is true when ManifestPath is a real on-disk file that survives this process (local
	// manifest/gitops-dir/cwd, or a context pointing at a local checkout). It is FALSE for a GitHub-fetched source,
	// whose ManifestPath is a temporary checkout removed by Cleanup — so a command that writes to ManifestPath must
	// NOT report success against a GitHub source, since the change would be discarded.
	SourcePersistsManifest bool

	// sourceFloorVerifiedFor is the target release whose source floor this run has already checked against the
	// detected fleet, so `cluster upgrade --all` reads running versions once rather than once per service.
	sourceFloorVerifiedFor string

	// dryRunCreatedDatabases names the physical service databases a dry-run expand step in this run found missing and
	// would create at the current baseline. Only a dry-run sets it, so a real apply never skips a database; later
	// dry-run steps (pre-deploy gates, postdeploy) skip reading them because they do not exist yet.
	dryRunCreatedDatabases map[string]struct{}

	// dryRunExpandMigrations names the expand migrations a dry-run expand step in this run submitted to the
	// PostgreSQL/YugabyteDB and ClickHouse migrate roles, keyed by dryRunMigrationKey. The real expand step applies
	// every one of them the ledger lacks before any upgrade, so later dry-run pre-deploy gates count a missing expand
	// migration in this set as applied. Only a dry-run sets it, so a real apply checks the ledger strictly.
	dryRunExpandMigrations map[string]struct{}

	// dryRunDataMigrations names, as <service>.<id>, the earlier releases' required data migrations a dry-run
	// `release apply` ran read-only. The real apply runs and completes them before any upgrade, so later dry-run data
	// migration gates do not count them. Only a dry run sets it.
	dryRunDataMigrations map[string]struct{}

	// dryRunPriorPostdeploy names, keyed by dryRunMigrationKey, the earlier releases' postdeploy migrations a dry-run
	// `release apply` submitted in check mode. The real apply applies them before any upgrade, so later dry-run
	// pre-deploy gates count them as applied. Only a dry run sets it.
	dryRunPriorPostdeploy map[string]struct{}

	bootstrapYAMLOnce sync.Once
	bootstrapYAML     []byte
	bootstrapYAMLErr  error

	sharedEnvOnce         sync.Once
	sharedEnv             map[string]string
	sharedEnvErr          error
	preparedSharedEnvOnce sync.Once
	preparedSharedEnvErr  error

	clusterEnvsOnce sync.Once
	clusterEnvs     map[string]map[string]string
	clusterEnvsErr  error

	systemTenantOnce sync.Once
	systemTenantID   string
	systemTenantErr  error

	runtimeDataOnce sync.Once
	runtimeData     map[string]any
	runtimeDataErr  error
}

const devGeneratedSecretsRelativePath = ".frameworks/dev-generated-secrets.env"

// PreparedSharedEnv is the single lifecycle-command contract for shared
// credentials. Production validates operator-owned SOPS input. Development
// persists only values generated by the CLI, so separate provision/apply/
// restart processes never derive different authority or encryption roots.
func (rc *resolvedCluster) PreparedSharedEnv() (map[string]string, error) {
	if rc.envSource != nil {
		return rc.envSource.PreparedSharedEnv()
	}
	rc.preparedSharedEnvOnce.Do(func() {
		env, err := rc.SharedEnv()
		if err != nil {
			rc.preparedSharedEnvErr = err
			return
		}
		if !isDevProfile(rc.Manifest) {
			rc.preparedSharedEnvErr = credentials.ValidateShared(env)
			return
		}
		if !rc.SourcePersistsManifest || strings.TrimSpace(rc.ManifestPath) == "" {
			rc.preparedSharedEnvErr = fmt.Errorf("development secret generation requires a persistent local manifest source")
			return
		}
		cachePath := filepath.Join(filepath.Dir(rc.ManifestPath), devGeneratedSecretsRelativePath)
		cached, loadErr := loadDevGeneratedSecrets(cachePath)
		if loadErr != nil {
			rc.preparedSharedEnvErr = loadErr
			return
		}
		owned := make(map[string]string)
		for _, key := range credentials.Keys() {
			if strings.TrimSpace(env[key]) == "" {
				if value := strings.TrimSpace(cached[key]); value != "" {
					env[key] = value
					owned[key] = value
				}
			}
		}
		generated, genErr := credentials.GenerateIfMissing(env)
		if genErr != nil {
			rc.preparedSharedEnvErr = genErr
			return
		}
		for key, value := range generated {
			owned[key] = value
		}
		if len(owned) > 0 {
			rc.preparedSharedEnvErr = persistDevGeneratedSecrets(cachePath, owned)
		}
	})
	return rc.sharedEnv, rc.preparedSharedEnvErr
}

func loadDevGeneratedSecrets(path string) (map[string]string, error) {
	out := make(map[string]string)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect generated development secrets: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("generated development secrets %s must have mode 0600", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read generated development secrets: %w", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.TrimSpace(key) != "" {
			out[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return out, nil
}

func persistDevGeneratedSecrets(path string, values map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create generated development secret directory: %w", err)
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var content strings.Builder
	content.WriteString("# Generated by the FrameWorks CLI for this development manifest.\n")
	for _, key := range keys {
		content.WriteString(key)
		content.WriteByte('=')
		content.WriteString(values[key])
		content.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dev-generated-secrets-*")
	if err != nil {
		return fmt.Errorf("create generated development secret staging file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) //nolint:errcheck // staging cleanup only
	if chmodErr := tmp.Chmod(0o600); chmodErr != nil {
		_ = tmp.Close()
		return chmodErr
	}
	if _, writeErr := io.WriteString(tmp, content.String()); writeErr != nil {
		_ = tmp.Close()
		return writeErr
	}
	if syncErr := tmp.Sync(); syncErr != nil {
		_ = tmp.Close()
		return syncErr
	}
	if closeErr := tmp.Close(); closeErr != nil {
		return closeErr
	}
	if renameErr := os.Rename(tmpPath, path); renameErr != nil {
		return fmt.Errorf("install generated development secrets: %w", renameErr)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// SharedEnv decrypts and merges the manifest's top-level env_files on
// first call and caches the result. Only call from commands that consume
// platform secrets — read-only commands must not trigger SOPS here.
func (rc *resolvedCluster) SharedEnv() (map[string]string, error) {
	if rc.envSource != nil {
		return rc.envSource.SharedEnv()
	}
	rc.sharedEnvOnce.Do(func() {
		rc.sharedEnv, rc.sharedEnvErr = inventory.LoadSharedEnv(
			rc.Manifest, filepath.Dir(rc.ManifestPath), rc.AgeKey,
		)
	})
	return rc.sharedEnv, rc.sharedEnvErr
}

// ClusterEnvs decrypts and merges each ClusterConfig.EnvFiles list into a
// per-cluster env map on first call and caches the result. Same secret-
// handling discipline as SharedEnv.
func (rc *resolvedCluster) ClusterEnvs() (map[string]map[string]string, error) {
	if rc.envSource != nil {
		return rc.envSource.ClusterEnvs()
	}
	rc.clusterEnvsOnce.Do(func() {
		rc.clusterEnvs, rc.clusterEnvsErr = inventory.LoadClusterEnvs(
			rc.Manifest, filepath.Dir(rc.ManifestPath), rc.AgeKey,
		)
	})
	return rc.clusterEnvs, rc.clusterEnvsErr
}

func (rc *resolvedCluster) applyReleaseMetadata(metadata map[string]any) {
	if metadata == nil || len(rc.ReleaseRepos) == 0 {
		return
	}
	repos := make([]string, len(rc.ReleaseRepos))
	copy(repos, rc.ReleaseRepos)
	metadata["gitops_repositories"] = repos
}

func resolveClusterManifestForOutput(cmd *cobra.Command, jsonOutput bool) (*resolvedCluster, error) {
	if jsonOutput {
		defer cmd.SetOut(cmd.OutOrStdout())
		cmd.SetOut(cmd.ErrOrStderr())
	}
	return resolveClusterManifest(cmd)
}

func resolveClusterManifest(cmd *cobra.Command) (*resolvedCluster, error) {
	cfg, err := fwcfg.Load()
	if err != nil {
		return nil, err
	}
	rt := fwcfg.GetRuntimeOverrides()
	ctxCfg, err := fwcfg.MaybeActiveContext(rt, fwcfg.OSEnv{}, cfg)
	if err != nil {
		return nil, err
	}

	cwd, cwdErr := os.Getwd()
	if cwdErr != nil {
		cwd = ""
	}

	manifestFlag := stringFlag(cmd, "manifest")
	gitopsDirFlag := stringFlag(cmd, "gitops-dir")
	githubRepoFlag := stringFlag(cmd, "github-repo")
	usedLastManifestPath := false
	if !manifestFlag.Changed && !gitopsDirFlag.Changed && !githubRepoFlag.Changed &&
		!manifestSourceInEnv() && ctxCfg.Gitops == nil && ctxCfg.LastManifestPath != "" {
		if _, statErr := os.Stat(ctxCfg.LastManifestPath); statErr == nil {
			ux.ContextNotice(cmd.OutOrStdout(), "manifest", ctxCfg.LastManifestPath)
			manifestFlag = inventory.StringFlag{Value: ctxCfg.LastManifestPath, Changed: true}
			usedLastManifestPath = true
		}
	}

	in := inventory.ResolveInput{
		Manifest:    manifestFlag,
		GitopsDir:   gitopsDirFlag,
		GithubRepo:  githubRepoFlag,
		GithubRef:   stringFlag(cmd, "github-ref"),
		Cluster:     stringFlag(cmd, "cluster"),
		AgeKey:      stringFlag(cmd, "age-key"),
		GithubAppID: int64Flag(cmd, "github-app-id"),
		GithubInst:  int64Flag(cmd, "github-installation-id"),
		GithubKey:   stringFlag(cmd, "github-private-key"),
		Env:         fwcfg.OSEnv{},
		Context:     ctxCfg,
		GitHubCfg:   cfg.GitHub,
		Cwd:         cwd,
		GithubFetch: fwgitops.NewGithubAppFetcher(),
		Stdout:      cmd.OutOrStdout(),
		Ctx:         cmd.Context(),
	}

	rm, err := inventory.ResolveManifestSource(in)
	if err != nil {
		return nil, err
	}

	manifest, err := inventory.LoadWithHosts(rm.Path, rm.AgeKey)
	if err != nil {
		if rm.Cleanup != nil {
			rm.Cleanup()
		}
		return nil, fmt.Errorf("load manifest %s: %w", rm.Path, err)
	}

	maybePrintSetupHint(cmd, rm, ctxCfg, rt)
	if err = validateSQLDatabaseOwnership(manifest); err != nil {
		if rm.Cleanup != nil {
			rm.Cleanup()
		}
		return nil, err
	}
	if selection := stringFlag(cmd, "database-deployment").Value; selection != "" {
		if err = validateDatabaseDeploymentCommand(cmd, manifest, selection); err != nil {
			if rm.Cleanup != nil {
				rm.Cleanup()
			}
			return nil, err
		}
		manifest, err = manifest.WithDatabaseDeployment(selection)
		if err != nil {
			if rm.Cleanup != nil {
				rm.Cleanup()
			}
			return nil, err
		}
		if selection != inventory.PrimaryDatabaseDeployment {
			manifest.Infrastructure.ClickHouse = nil
		}
	} else if err := validateDatabaseDeploymentCommand(cmd, manifest, ""); err != nil {
		if rm.Cleanup != nil {
			rm.Cleanup()
		}
		return nil, err
	}

	source := rm.Source
	if usedLastManifestPath {
		source = inventory.SourceContextLastManifest
	}

	return &resolvedCluster{
		warningWriter:           cmd.ErrOrStderr(),
		Manifest:                manifest,
		ManifestPath:            rm.Path,
		AgeKey:                  rm.AgeKey,
		Source:                  source,
		Cluster:                 rm.Cluster,
		ReleaseRepos:            resolveReleaseRepositories(cmd, cfg, ctxCfg, rm, cwd),
		Cleanup:                 rm.Cleanup,
		Persona:                 ctxCfg.Persona,
		ContextName:             ctxCfg.Name,
		ContextSystemTenantID:   ctxCfg.SystemTenantID,
		ClusterOverridesContext: clusterFlagOverridesContext(stringFlag(cmd, "cluster"), ctxCfg),
		SourcePersistsManifest:  manifestSourcePersistsToDisk(source, ctxCfg),
	}, nil
}

// clusterFlagOverridesContext reports whether --cluster names a cluster other
// than the active context's gitops cluster.
func clusterFlagOverridesContext(flag inventory.StringFlag, ctxCfg fwcfg.Context) bool {
	if !flag.Changed || strings.TrimSpace(flag.Value) == "" {
		return false
	}
	if ctxCfg.Gitops == nil {
		return true
	}
	return strings.TrimSpace(flag.Value) != strings.TrimSpace(ctxCfg.Gitops.Cluster)
}

// manifestFromActiveContext reports whether the active context supplied this
// manifest for its own cluster. Only then do the context's saved endpoints,
// cluster scope, system tenant and service token describe the same cluster as
// the manifest; a manifest from --manifest, --gitops-dir, --github-repo, their
// env, or another --cluster may belong to a different platform.
func (rc *resolvedCluster) manifestFromActiveContext() bool {
	if rc == nil || rc.ClusterOverridesContext {
		return false
	}
	return rc.Source == inventory.SourceContext || rc.Source == inventory.SourceContextLastManifest
}

// manifestSourcePersistsToDisk reports whether a resolved manifest source is a real on-disk file that outlives this
// process. GitHub sources fetch into a temp checkout removed by Cleanup, so a write to ManifestPath there is lost;
// callers that persist must refuse those explicitly rather than silently discard.
func manifestSourcePersistsToDisk(source inventory.ManifestSource, ctx fwcfg.Context) bool {
	switch source {
	case inventory.SourceManifestFlag, inventory.SourceManifestEnv,
		inventory.SourceGitopsDirFlag, inventory.SourceGitopsDirEnv,
		inventory.SourceCwdHeuristic, inventory.SourceContextLastManifest:
		return true
	case inventory.SourceGithubRepoFlag, inventory.SourceGithubRepoEnv:
		return false
	case inventory.SourceContext:
		// A context sources from a local checkout / manifest file (persistent) or a GitHub repo (temp checkout).
		return ctx.Gitops == nil || ctx.Gitops.Source != fwcfg.GitopsGitHub
	default:
		return false
	}
}

// requirePlatformIfImplicitManifest gates lifecycle commands (provision, init,
// migrate) on the manifest source. Explicit flag/env inputs are always
// allowed so fresh-machine workflows still work; the cwd heuristic is allowed
// with a warning; context-derived sources (ctx.Gitops, LastManifestPath) are
// rejected for non-platform personas because those carry the active context's
// implicit defaults into operations that mutate cluster-wide state.
func requirePlatformIfImplicitManifest(rc *resolvedCluster, out io.Writer) error {
	switch rc.Source {
	case inventory.SourceManifestFlag, inventory.SourceManifestEnv,
		inventory.SourceGitopsDirFlag, inventory.SourceGitopsDirEnv,
		inventory.SourceGithubRepoFlag, inventory.SourceGithubRepoEnv:
		return nil
	case inventory.SourceCwdHeuristic:
		if rc.Persona != "" && rc.Persona != fwcfg.PersonaPlatform {
			fmt.Fprintf(out, "[warn] using cwd-resolved manifest %q under %s persona; explicit --manifest is recommended for non-platform contexts\n",
				rc.ManifestPath, rc.Persona)
		}
		return nil
	case inventory.SourceContext, inventory.SourceContextLastManifest:
		if rc.Persona == fwcfg.PersonaPlatform {
			return nil
		}
		ctxLabel := rc.ContextName
		if ctxLabel == "" {
			ctxLabel = "(unnamed)"
		}
		personaLabel := string(rc.Persona)
		if personaLabel == "" {
			personaLabel = "no active context"
		}
		return fmt.Errorf(
			"refusing to use manifest from active context %q (persona=%s) for cluster lifecycle operations; "+
				"pass --manifest, --gitops-dir, or --github-repo explicitly, or switch to a platform context",
			ctxLabel, personaLabel,
		)
	default:
		return nil
	}
}

func manifestSourceInEnv() bool {
	for _, k := range []string{"FRAMEWORKS_MANIFEST", "FRAMEWORKS_GITOPS_DIR", "FRAMEWORKS_GITHUB_REPO"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

func resolveReleaseRepositories(cmd *cobra.Command, cfg fwcfg.Config, ctx fwcfg.Context, rm inventory.Resolved, cwd string) []string {
	var repos []string
	add := func(repo string) {
		repo = strings.TrimSpace(repo)
		if repo == "" {
			return
		}
		if slices.Contains(repos, repo) {
			return
		}
		repos = append(repos, repo)
	}

	switch rm.Source {
	case inventory.SourceGitopsDirFlag:
		add(stringFlag(cmd, "gitops-dir").Value)
	case inventory.SourceGitopsDirEnv:
		add(os.Getenv("FRAMEWORKS_GITOPS_DIR"))
	case inventory.SourceCwdHeuristic:
		add(cwd)
	case inventory.SourceGithubRepoFlag:
		add(rawGitHubRepoURL(stringFlag(cmd, "github-repo").Value, explicitGitHubRef(cmd, cfg, false)))
	case inventory.SourceGithubRepoEnv:
		add(rawGitHubRepoURL(os.Getenv("FRAMEWORKS_GITHUB_REPO"), explicitGitHubRef(cmd, cfg, true)))
	case inventory.SourceContext:
		if ctx.Gitops != nil {
			switch ctx.Gitops.Source {
			case fwcfg.GitopsLocal:
				add(ctx.Gitops.LocalPath)
			case fwcfg.GitopsGitHub:
				add(rawGitHubRepoURL(ctx.Gitops.Repo, contextGitHubRef(cfg, ctx)))
			case fwcfg.GitopsManifest:
				add(findGitopsRootFromManifest(rm.Path))
			}
		}
	case inventory.SourceManifestFlag, inventory.SourceManifestEnv:
		add(findGitopsRootFromManifest(rm.Path))
	}

	add(fwgitops.DefaultRepository)
	return repos
}

func explicitGitHubRef(cmd *cobra.Command, cfg fwcfg.Config, preferEnv bool) string {
	if preferEnv {
		if ref := strings.TrimSpace(os.Getenv("FRAMEWORKS_GITHUB_REF")); ref != "" {
			return ref
		}
	} else if ref := strings.TrimSpace(stringFlag(cmd, "github-ref").Value); ref != "" {
		return ref
	}
	if cfg.GitHub != nil && strings.TrimSpace(cfg.GitHub.Ref) != "" {
		return strings.TrimSpace(cfg.GitHub.Ref)
	}
	return "main"
}

func contextGitHubRef(cfg fwcfg.Config, ctx fwcfg.Context) string {
	if ctx.Gitops != nil && strings.TrimSpace(ctx.Gitops.Ref) != "" {
		return strings.TrimSpace(ctx.Gitops.Ref)
	}
	if cfg.GitHub != nil && strings.TrimSpace(cfg.GitHub.Ref) != "" {
		return strings.TrimSpace(cfg.GitHub.Ref)
	}
	return "main"
}

func rawGitHubRepoURL(repo, ref string) string {
	repo = strings.TrimSpace(repo)
	ref = strings.TrimSpace(ref)
	if repo == "" {
		return ""
	}
	if ref == "" {
		ref = "main"
	}
	return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s", repo, ref)
}

func findGitopsRootFromManifest(manifestPath string) string {
	if strings.TrimSpace(manifestPath) == "" {
		return ""
	}
	dir := filepath.Dir(manifestPath)
	for {
		if looksLikeReleaseRepoRoot(dir) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func looksLikeReleaseRepoRoot(dir string) bool {
	if dir == "" {
		return false
	}
	for _, name := range []string{"clusters", "channels", "releases"} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil || !st.IsDir() {
			return false
		}
	}
	return true
}

func stringFlag(cmd *cobra.Command, name string) inventory.StringFlag {
	f := cmd.Flag(name)
	if f == nil {
		return inventory.StringFlag{}
	}
	return inventory.StringFlag{Value: f.Value.String(), Changed: f.Changed}
}

func int64Flag(cmd *cobra.Command, name string) inventory.Int64Flag {
	f := cmd.Flag(name)
	if f == nil {
		return inventory.Int64Flag{}
	}
	var v int64
	if _, err := fmt.Sscanf(f.Value.String(), "%d", &v); err != nil {
		v = 0
	}
	return inventory.Int64Flag{Value: v, Changed: f.Changed}
}

func maybePrintSetupHint(cmd *cobra.Command, rm inventory.Resolved, ctx fwcfg.Context, rt fwcfg.RuntimeOverrides) {
	if rm.Source != inventory.SourceCwdHeuristic {
		return
	}
	if ctx.Gitops != nil {
		return
	}
	if rt.OutputJSON || rt.NoHints {
		return
	}
	if !isatty.IsTerminal(os.Stdin.Fd()) {
		return
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "Tip: run 'frameworks setup' to configure manifest defaults.")
}

const perHostTimeout = 15 * time.Second

func newClusterDetectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "detect",
		Short: "Detect current state of all services in the cluster",
		Long: `Scan the cluster and detect the current state of all services:
  - Which services are running (docker, native, or unknown)
  - Service versions
  - Health status
  - Configuration state`,
		Example: `  # Detect all services in the current context's cluster
  frameworks cluster detect

  # Detect using an explicit manifest
  frameworks cluster detect --manifest ./cluster.yaml`,
		RunE: func(cmd *cobra.Command, args []string) error {
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			if err := runDetect(cmd, rc.Manifest, rc.ManifestPath); err != nil {
				return err
			}
			if rc.Source == inventory.SourceManifestFlag {
				rememberLastManifest(cmd, rc.ManifestPath)
			}
			return nil
		},
	}
	return cmd
}

func newClusterDoctorCmd() *cobra.Command {
	var deep bool
	var crashSince int64
	var operations bool
	var ops clusterOperationsOptions
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Health check for cluster infrastructure and services",
		Long: `Health check for the cluster's infrastructure and application services.

Default mode (read-only, no SOPS decryption):
  - Infrastructure reachability: Postgres/Yugabyte, Kafka, ClickHouse,
    Redis — port/connection probes only, not query performance or replication state.
  - Application services: HTTP /health endpoints.
  - Database migrations: embedded SQL migrations are compared against the
    PostgreSQL/YugabyteDB _migrations ledger when credentials are available.
  - Listener exposure: every listener bound to every interface outside the
    public set, on each cluster host and each node of the edge manifest
    (edge.yaml beside the cluster manifest), read over SSH with ss.
  - Edge nodes: each edge's provisioned config version, read from the Foghorn
    serving that edge's own cluster. An edge whose health cannot be read is a
    warning, never a pass.
  - Control plane: read-only view of the system tenant the active context saved
    (when that context supplied the manifest) + Quartermaster address.
    Authenticated checks are skipped (reported as "not verified") — pass
    --deep for the full check.

--deep mode (opts into SOPS decryption to obtain SERVICE_TOKEN and database credentials):
  - All of the above, plus executable PostgreSQL/Yugabyte and ClickHouse
    capability probes for every enabled database-backed binary. PostgreSQL
    probes run as the least-privilege runtime role, not the owner/migrator.
  - Authenticated Quartermaster/Commodore/Purser checks:
    default cluster + platform-official cluster flags, operator-account presence
    in the system tenant, pricing config for clusters that declared it. Without
    a saved system tenant, the bootstrap system tenant alias is resolved
    through Quartermaster.
  - Account and billing recovery, read from the Commodore and Purser
    databases: tenant closures failing Quartermaster synchronization, session
    stops pending over 5 minutes, held downgrades, billing recovery items
    failing repeatedly and spent prepaid tenants past the -€10 threshold that
    were not suspended, each with the tenants behind it. Spent prepaid tenants
    whose new sessions are refused are listed without failing the check.
  - YugabyteDB migration checks can use DATABASE_PASSWORD from decrypted
    env_files when postgres.password is not set directly in the manifest.
  - Requires a readable age key (SOPS_AGE_KEY_FILE, --age-key, or the active
    context's set-age-key value). Fails explicitly if the key is missing or
    decryption errors — never silently falls back.

Failing checks produce actionable remediation commands where one exists (e.g.
'cluster logs <service>', 'cluster diagnose kafka').`,
		Example: `  frameworks cluster doctor
  frameworks cluster doctor --deep
  frameworks cluster doctor --manifest ./cluster.yaml --deep`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if operations {
				if deep || cmd.Flags().Changed("crashes-since") {
					return fmt.Errorf("--operations uses Foghorn health data and cannot be combined with --deep or --crashes-since")
				}
				return runClusterOperations(cmd, ops, nil)
			}
			for _, flag := range []string{"service", "since", "compare"} {
				if cmd.Flags().Changed(flag) {
					return fmt.Errorf("--%s requires --operations", flag)
				}
			}
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			return runDoctor(cmd, rc, deep)
		},
	}
	cmd.Flags().BoolVar(&deep, "deep", false, "Decrypt SOPS env_files to obtain SERVICE_TOKEN and run authenticated control-plane checks (Quartermaster/Commodore/Purser). Requires an age key.")
	cmd.Flags().Int64Var(&crashSince, "crashes-since", 0, "Check host crashes since this Unix timestamp (defaults to the last 24 hours)")
	cmd.Flags().BoolVar(&operations, "operations", false, "Read operational health from Foghorn without host access")
	attachClusterOperationsFlags(cmd, &ops)
	return cmd
}

func runDetect(cmd *cobra.Command, manifest *inventory.Manifest, manifestPath string) error {
	ux.Heading(cmd.OutOrStdout(), fmt.Sprintf("Detecting cluster state from manifest: %s", manifestPath))
	fmt.Fprintf(cmd.OutOrStdout(), "Cluster type: %s, Profile: %s\n", manifest.Type, manifest.Profile)
	fmt.Fprintf(cmd.OutOrStdout(), "Hosts: %d\n\n", len(manifest.Hosts))

	sshKey := stringFlag(cmd, "ssh-key").Value
	sshPool := fwssh.NewPool(30*time.Second, sshKey)
	defer sshPool.Close()

	for _, deployment := range manifest.SQLDeployments() {
		engine := "postgres"
		if deployment.Config.IsYugabyte() {
			engine = "yugabyte"
		}
		hosts := deployment.Config.AllHosts()
		if deployment.Config.IsYugabyte() {
			hosts = nil
			for _, node := range deployment.Config.Nodes {
				hosts = append(hosts, node.Host)
			}
		}
		for _, host := range hosts {
			detectServiceWithTimeout(cmd, sshPool, manifest, deployment.Name+"/"+engine, engine, host)
		}
	}

	if manifest.Infrastructure.ClickHouse != nil && manifest.Infrastructure.ClickHouse.Enabled {
		detectServiceWithTimeout(cmd, sshPool, manifest, "clickhouse", "clickhouse", manifest.Infrastructure.ClickHouse.CoordinatorHost())
	}

	if manifest.Infrastructure.Kafka != nil && manifest.Infrastructure.Kafka.Enabled {
		for _, ctrl := range manifest.Infrastructure.Kafka.Controllers {
			serviceName := fmt.Sprintf("kafka-controller-%d", ctrl.ID)
			detectServiceWithTimeout(cmd, sshPool, manifest, serviceName, "kafka-controller", ctrl.Host)
		}
		for _, broker := range manifest.Infrastructure.Kafka.Brokers {
			serviceName := fmt.Sprintf("kafka-broker-%d", broker.ID)
			detectServiceWithTimeout(cmd, sshPool, manifest, serviceName, "kafka", broker.Host)
		}
	}

	for name, svc := range manifest.Services {
		if !svc.Enabled {
			continue
		}
		if svc.Host != "" {
			deploy, err := resolveDeployName(name, svc)
			if err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("%s: %v", name, err))
				continue
			}
			detectServiceWithTimeout(cmd, sshPool, manifest, name, deploy, svc.Host)
		} else if len(svc.Hosts) > 0 {
			for i, hostName := range svc.Hosts {
				deploy, err := resolveDeployName(name, svc)
				if err != nil {
					ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("%s: %v", name, err))
					continue
				}
				serviceName := fmt.Sprintf("%s-%d", name, i+1)
				detectServiceWithTimeout(cmd, sshPool, manifest, serviceName, deploy, hostName)
			}
		}
	}

	for name, iface := range manifest.Interfaces {
		if !iface.Enabled {
			continue
		}
		if iface.Host != "" {
			deploy, err := resolveDeployName(name, iface)
			if err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("%s: %v", name, err))
				continue
			}
			detectServiceWithTimeout(cmd, sshPool, manifest, name, deploy, iface.Host)
		}
	}

	for name, obs := range manifest.Observability {
		if !obs.Enabled {
			continue
		}
		if obs.Host != "" {
			deploy, err := resolveDeployName(name, obs)
			if err != nil {
				ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("%s: %v", name, err))
				continue
			}
			detectServiceWithTimeout(cmd, sshPool, manifest, name, deploy, obs.Host)
		}
	}

	return nil
}

func detectServiceWithTimeout(cmd *cobra.Command, sshPool *fwssh.Pool, manifest *inventory.Manifest, serviceName, deployName, hostName string) {
	ctx, cancel := context.WithTimeout(context.Background(), perHostTimeout)
	defer cancel()

	done := make(chan struct{})
	go func() {
		detectService(ctx, cmd, sshPool, manifest, serviceName, deployName, hostName)
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("%s (%s): timed out after %s", serviceName, hostName, perHostTimeout))
	}
}

func detectService(ctx context.Context, cmd *cobra.Command, sshPool *fwssh.Pool, manifest *inventory.Manifest, serviceName, deployName, hostName string) {
	host, ok := manifest.GetHost(hostName)
	if !ok {
		ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("%s: host %q not found", serviceName, hostName))
		return
	}

	detector := detect.NewDetector(sshPool, host)
	state, err := detector.Detect(ctx, deployName)

	if err != nil {
		ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("%s (%s): detection error: %v", serviceName, hostName, err))
		return
	}

	if !state.Exists {
		ux.Warn(cmd.OutOrStdout(), fmt.Sprintf("%s (%s): not installed", serviceName, hostName))
		return
	}

	modeStr := state.Mode
	if state.Version != "" {
		modeStr = fmt.Sprintf("%s, v%s", state.Mode, state.Version)
	}

	line := fmt.Sprintf("%s (%s): running [%s, detected by: %s]", serviceName, hostName, modeStr, state.DetectedBy)
	if state.Running {
		ux.Success(cmd.OutOrStdout(), line)
	} else {
		ux.Warn(cmd.OutOrStdout(), fmt.Sprintf("%s (%s): stopped [%s, detected by: %s]", serviceName, hostName, modeStr, state.DetectedBy))
	}

	if verbose && len(state.Metadata) > 0 {
		for k, v := range state.Metadata {
			fmt.Fprintf(cmd.OutOrStdout(), "    %s: %s\n", k, v)
		}
	}
}

// runDoctor is an observed-state survey. Host-bound HTTP and SQL probes run
// through SSH so private and loopback-only listeners are checked from the
// same network namespace that serves them. Independent checks run
// concurrently and each result prints as it finishes, grouped by section. For
// a role-level diff of what would change on apply, use
// `cluster provision --dry-run` (ansible-playbook --check --diff).
func runDoctor(cmd *cobra.Command, rc *resolvedCluster, deep bool) error {
	return runDoctorWithControlPlane(cmd, rc, deep, doctorControlPlane)
}

func runDoctorWithControlPlane(cmd *cobra.Command, rc *resolvedCluster, deep bool, checkControlPlane func(*cobra.Command, *resolvedCluster, string, map[string]string, bool) (readiness.Report, []ux.NextStep)) error {
	manifest := rc.Manifest
	crashWindow := doctorCrashWindow
	if since := int64Flag(cmd, "crashes-since"); since.Changed {
		if since.Value <= 0 || since.Value > time.Now().Unix() {
			return fmt.Errorf("--crashes-since requires a positive Unix timestamp at or before the current time")
		}
		crashWindow = fmt.Sprintf("@%d", since.Value)
	}
	doctorTarget, targetErr := resolveMigrationTarget(rc, "")
	if targetErr != nil {
		doctorTarget = ""
	}
	out := cmd.OutOrStdout()
	jsonOutput := fwcfg.GetRuntimeOverrides().OutputJSON
	if jsonOutput {
		out = io.Discard
	}
	ux.Heading(out, "Running cluster health checks")
	fmt.Fprintf(out, "Manifest: %s (type: %s, profile: %s)\n", rc.ManifestPath, manifest.Type, manifest.Profile)
	if deep {
		fmt.Fprintln(out, "Mode: --deep (authenticated control-plane check enabled)")
	}
	fmt.Fprintln(out, "")

	var serviceToken string
	var sharedEnv map[string]string
	if deep {
		var err error
		sharedEnv, err = rc.SharedEnv()
		if err != nil {
			ux.FormatError(cmd.ErrOrStderr(), fmt.Errorf("--deep requires SOPS decryption, which failed: %w", err), "set an age key via 'frameworks context set-age-key <path>' or SOPS_AGE_KEY_FILE, then re-run")
			return fmt.Errorf("--deep: SOPS decrypt failed: %w", err)
		}
		serviceToken = strings.TrimSpace(sharedEnv["SERVICE_TOKEN"])
		if serviceToken == "" {
			ux.FormatError(cmd.ErrOrStderr(), fmt.Errorf("--deep: SERVICE_TOKEN missing from manifest env_files"), "confirm SERVICE_TOKEN is set in the decrypted shared env")
			return fmt.Errorf("--deep: SERVICE_TOKEN missing")
		}
	}

	doctorSSHKey := stringFlag(cmd, "ssh-key").Value
	doctorSSHPool := fwssh.NewPool(30*time.Second, doctorSSHKey)
	doctorSSHPool.LimitPerHost(doctorSSHPerHost)
	defer doctorSSHPool.Close()

	sections := doctorSections(rc, doctorSSHPool, sharedEnv, doctorTarget, doctorSSHKey, crashWindow, deep)
	outcomes, interrupted := runDoctorSections(cmd.Context(), out, sections, doctorCheckWorkers, func(name string, o doctorOutcome) {
		switch {
		case o.result != nil:
			printHealthResult(cmd, name, o.result)
		case o.miss != "":
			ux.Fail(out, fmt.Sprintf("%s: %s", name, o.miss))
		case o.note != "":
			ux.Warn(out, o.note)
		}
	})
	if interrupted {
		if jsonOutput {
			if err := writeDoctorJSON(cmd.OutOrStdout(), rc, deep, sections, outcomes, true, readiness.Report{}); err != nil {
				return err
			}
		}
		return &ExitCodeError{Code: 130, Message: "cluster doctor interrupted"}
	}

	var remediationSteps []ux.NextStep
	totalChecks := 0
	passedChecks := 0
	for _, section := range outcomes {
		for _, o := range section {
			if o.counted() {
				totalChecks++
				if o.passed {
					passedChecks++
				}
			}
			remediationSteps = append(remediationSteps, o.steps...)
		}
	}

	cpReport, cpSteps := checkControlPlane(cmd, rc, serviceToken, sharedEnv, deep)
	if cmd.Context().Err() != nil {
		if jsonOutput {
			if err := writeDoctorJSON(cmd.OutOrStdout(), rc, deep, sections, outcomes, true, cpReport); err != nil {
				return err
			}
		} else {
			ux.Warn(out, "interrupted; control-plane checks were abandoned")
		}
		return &ExitCodeError{Code: 130, Message: "cluster doctor interrupted"}
	}

	ux.Result(out, []ux.ResultField{
		{Key: "infrastructure + services", OK: passedChecks == totalChecks, Detail: fmt.Sprintf("%d/%d healthy", passedChecks, totalChecks)},
		{Key: "control-plane", OK: cpReport.OK(), Detail: doctorControlPlaneDetail(cpReport, deep)},
	})

	steps := append([]ux.NextStep{}, remediationSteps...)
	steps = append(steps, cpSteps...)
	if !deep && !cpReport.Checked {
		steps = append(steps, ux.NextStep{
			Cmd: "frameworks cluster doctor --deep",
			Why: "Run authenticated control-plane checks (default/official cluster, operator account, pricing).",
		})
	}
	ux.PrintNextSteps(out, steps)
	if jsonOutput {
		if err := writeDoctorJSON(cmd.OutOrStdout(), rc, deep, sections, outcomes, false, cpReport); err != nil {
			return err
		}
	}

	if passedChecks != totalChecks || (cpReport.Checked && !cpReport.OK()) {
		return fmt.Errorf("cluster health checks did not pass")
	}
	return nil
}

// doctorInfraOutcome reports an infrastructure or service probe. Layout drift and unchecked edges are warnings that
// count as passed; anything not OK gets the service's remediation step.
func doctorInfraOutcome(name string, result *health.CheckResult) doctorOutcome {
	o := doctorOutcome{result: result, passed: result.OK || result.Status == yugabyteLayoutWarning}
	if !result.OK {
		if step := doctorServiceRemediation(name); step.Cmd != "" || step.Why != "" {
			o.steps = append(o.steps, step)
		}
	}
	return o
}

func doctorMissOutcome(name, reason string) doctorOutcome {
	o := doctorOutcome{miss: reason}
	if step := doctorServiceRemediation(name); step.Cmd != "" || step.Why != "" {
		o.steps = append(o.steps, step)
	}
	return o
}

// doctorResultOutcome reports a check that passes only when OK and otherwise suggests step.
func doctorResultOutcome(result *health.CheckResult, step ux.NextStep) doctorOutcome {
	o := doctorOutcome{result: result, passed: result.OK}
	if !result.OK {
		o.steps = append(o.steps, step)
	}
	return o
}

func doctorStaticCheck(name string, o doctorOutcome) doctorCheck {
	return doctorCheck{name: name, run: func(context.Context) doctorOutcome { return o }}
}

// doctorSections lists every doctor check by output section. Each check only reads shared state, so any of them may
// run concurrently with the others.
func doctorSections(rc *resolvedCluster, pool *fwssh.Pool, sharedEnv map[string]string, doctorTarget, sshKey, crashWindow string, deep bool) []doctorSection {
	if hasUnscopedDatabaseDeployments(rc.Manifest) {
		var sections []doctorSection
		for _, deployment := range rc.Manifest.SQLDeployments() {
			view, _ := rc.Manifest.WithDatabaseDeployment(deployment.Name) //nolint:errcheck // SQLDeployments enumerates enabled deployments from this same manifest.
			parts := doctorSections(rc.withDatabaseManifest(view), pool, sharedEnv, doctorTarget, sshKey, crashWindow, deep)
			if deployment.Name == inventory.PrimaryDatabaseDeployment {
				sections = append(sections, parts...)
				continue
			}
			for _, part := range parts {
				if part.title == "Database Migrations" {
					part.title = deployment.Name + " Database Migrations"
					sections = append(sections, part)
				}
				if part.title == "Infrastructure Health" {
					var checks []doctorCheck
					for _, check := range part.checks {
						if strings.Contains(check.name, "Yugabyte") || strings.HasPrefix(check.name, "Postgres") {
							checks = append(checks, check)
						}
					}
					sections = append(sections, doctorSection{title: deployment.Name + " Database Health", checks: checks})
				}
			}
		}
		return sections
	}
	manifest := rc.Manifest
	infra := doctorSection{title: "Infrastructure Health"}

	if deep {
		infra.checks = append(infra.checks, doctorCheck{name: "Shared platform secrets", run: func(context.Context) doctorOutcome {
			result := &health.CheckResult{Name: "shared_platform_secrets", CheckedAt: time.Now(), Metadata: map[string]string{"check_kind": "config"}}
			if err := credentials.ValidateShared(sharedEnv); err != nil {
				result.Status = "unhealthy"
				result.Error = err.Error()
			} else {
				result.OK = true
				result.Status = "healthy"
				result.Message = "shared platform secrets are present and telemetry signing key is valid"
			}
			return doctorInfraOutcome("Shared platform secrets", result)
		}})
	}

	pg := manifest.Infrastructure.Postgres
	if pg != nil && pg.Enabled {
		if pg.IsYugabyte() {
			// Any tserver serves YSQL; probe every node and report the first
			// healthy one rather than pinning the (possibly dead) first node.
			infra.checks = append(infra.checks,
				doctorCheck{name: "Postgres/Yugabyte", run: func(ctx context.Context) doctorOutcome {
					return doctorInfraOutcome("Postgres/Yugabyte", checkYugabyteCluster(ctx, pool, manifest, pg))
				}},
				doctorCheck{name: "Yugabyte master consensus", run: func(ctx context.Context) doctorOutcome {
					return doctorInfraOutcome("Yugabyte master consensus", doctorYugabyteMasterConsensus(ctx, manifest, pool))
				}},
				doctorCheck{
					name:     "Yugabyte layout",
					progress: fmt.Sprintf("reading placement and tablets of %d database(s) on %d tserver(s)", len(yugabyteSchemaDatabases(pg.Databases, manifest)), len(postgresCandidateHosts(manifest, pg))),
					run: func(ctx context.Context) doctorOutcome {
						return doctorInfraOutcome("Yugabyte layout", doctorYugabyteLayout(ctx, pool, manifest, pg))
					},
				},
				doctorCheck{
					name:     "Yugabyte settings",
					progress: fmt.Sprintf("reading connection limits and isolation on %d tserver(s)", len(postgresCandidateHosts(manifest, pg))),
					run: func(ctx context.Context) doctorOutcome {
						return doctorInfraOutcome("Yugabyte settings", doctorYugabyteSettings(ctx, pool, manifest, pg))
					},
				})
		} else {
			// PostgreSQL listens on loopback and the WireGuard address only, so
			// the query runs from a shell on its host as the postgres user.
			infra.checks = append(infra.checks, doctorCheck{name: "Postgres/Yugabyte", run: func(ctx context.Context) doctorOutcome {
				host, ok := manifest.GetHost(pg.Host)
				if !ok {
					return doctorMissOutcome("Postgres/Yugabyte", fmt.Sprintf("host %q not found in manifest", pg.Host))
				}
				return doctorInfraOutcome("Postgres/Yugabyte", checkPostgresLocal(ctx, pool, host, pg.EffectivePort()))
			}})
		}
		infra.checks = append(infra.checks, doctorCheck{name: postgresCollationCheckName, run: func(ctx context.Context) doctorOutcome {
			return doctorResultOutcome(doctorPostgresCollations(ctx, pool, manifest, pg))
		}})
	}

	if ch := manifest.Infrastructure.ClickHouse; ch != nil && ch.Enabled {
		host, ok := manifest.GetHost(ch.CoordinatorHost())
		if !ok {
			infra.checks = append(infra.checks, doctorStaticCheck("ClickHouse", doctorMissOutcome("ClickHouse", fmt.Sprintf("host %q not found in manifest", ch.CoordinatorHost()))))
		} else {
			infra.checks = append(infra.checks, doctorCheck{name: "ClickHouse", run: func(ctx context.Context) doctorOutcome {
				return doctorInfraOutcome("ClickHouse", checkClickHouseLocal(ctx, pool, host, ch, sharedEnv, deep))
			}})
		}
	}

	if kafka := manifest.Infrastructure.Kafka; kafka != nil && kafka.Enabled {
		clusters := allKafkaClusters(manifest)
		runnerFor := func(host inventory.Host) (fwssh.Runner, error) { return getRunner(host, pool) }
		// Bound here, not read inside the check: an interrupted doctor returns
		// while a hung probe is still running.
		brokerProbe := doctorKafkaBrokerProbe
		for _, cluster := range clusters {
			label := ""
			if len(clusters) > 1 {
				label = " (" + kafkaClusterLabel(cluster) + ")"
			}
			for _, broker := range cluster.Brokers {
				brokerName := fmt.Sprintf("Kafka Broker %d%s", broker.ID, label)
				host, ok := manifest.GetHost(broker.Host)
				if !ok {
					infra.checks = append(infra.checks, doctorStaticCheck(brokerName, doctorMissOutcome(brokerName, fmt.Sprintf("host %q not found in manifest", broker.Host))))
					continue
				}
				// The broker listens on its host's WireGuard address only, so the
				// probe runs from a shell on that host.
				infra.checks = append(infra.checks, doctorCheck{name: brokerName, run: func(ctx context.Context) doctorOutcome {
					port := broker.Port
					if port == 0 {
						port = 9092
					}
					return doctorInfraOutcome(brokerName, brokerProbe(ctx, pool, host, port))
				}})
			}
			quorumName := "Kafka KRaft quorum" + label
			infra.checks = append(infra.checks, doctorCheck{name: quorumName, run: func(ctx context.Context) doctorOutcome {
				return doctorInfraOutcome(quorumName, checkKafkaQuorum(ctx, manifest, cluster, kafka.Mode, doctorKafkaQuorumWindow, runnerFor))
			}})
		}
		infra.checks = append(infra.checks, doctorCheck{name: "Kafka MirrorMaker2 workers", run: func(ctx context.Context) doctorOutcome {
			result := checkMirrorMakerWorkers(ctx, manifest, func(host inventory.Host) (fwssh.Runner, error) {
				return getRunner(host, pool)
			})
			if result == nil {
				return doctorOutcome{}
			}
			return doctorInfraOutcome("Kafka MirrorMaker2 workers", result)
		}})
	}

	serviceChecks := func(services map[string]inventory.ServiceConfig) []doctorCheck {
		names := make([]string, 0, len(services))
		for name, svc := range services {
			if svc.Enabled {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		var checks []doctorCheck
		for _, name := range names {
			svc := services[name]
			hostNames := doctorServiceHostNames(name, svc, manifest)
			if len(hostNames) == 0 {
				checks = append(checks, doctorStaticCheck(name, doctorMissOutcome(name, "no effective hosts found in manifest")))
				continue
			}
			port, err := resolvePort(name, svc)
			if err != nil {
				checks = append(checks, doctorStaticCheck(name, doctorMissOutcome(name, fmt.Sprintf("resolve port: %v", err))))
				continue
			}
			for _, hostName := range hostNames {
				label := doctorServiceLabel(name, hostName, len(hostNames))
				host, ok := manifest.GetHost(hostName)
				if !ok {
					checks = append(checks, doctorStaticCheck(label, doctorMissOutcome(label, fmt.Sprintf("host %q not found in manifest", hostName))))
					continue
				}
				checks = append(checks, doctorCheck{name: label, run: func(ctx context.Context) doctorOutcome {
					return doctorInfraOutcome(label, checkServiceEndpoint(ctx, pool, host, name, svc, port))
				}})
				deploy := svc.Deploy
				if deploy == "" {
					deploy = name
				}
				if topology.UsesSessionRevocationProjection(deploy) {
					checks = append(checks, doctorCheck{name: "Session revocation projection (" + label + ")", run: func(ctx context.Context) doctorOutcome {
						return doctorResultOutcome(doctorAuthProjection(ctx, pool, host, svc, deploy, port), ux.NextStep{
							Cmd: "frameworks cluster snapshot --since '15 minutes ago'",
							Why: "Inspect this replica's auth projection, Kafka consumption and authority snapshot failures.",
						})
					}})
				}
				if deploy == "purser" {
					checks = append(checks, doctorCheck{name: "Stripe billing webhooks (" + label + ")", run: func(ctx context.Context) doctorOutcome {
						return doctorResultOutcome(checkServiceHTTPPath(ctx, pool, host, svc, port, "/health/billing-webhooks"), ux.NextStep{
							Why: "Verify Purser supports the billing webhook diagnostic and Stripe's enabled gateway endpoint subscribes to all billing events, including invoice.finalized and credit_note.created/updated/voided.",
						})
					}})
				}
			}
		}
		return checks
	}

	infra.checks = append(infra.checks, doctorCheck{
		name:     "Host crashes",
		progress: "reading unit failures, core dumps, and kernel faults from every host's journal",
		run: func(ctx context.Context) doctorOutcome {
			targets := diagnoseHostTargets(io.Discard, rc, "")
			return doctorResultOutcome(doctorHostCrashes(ctx, targets, crashWindow, func(host inventory.Host) (fwssh.Runner, error) { return getRunner(host, pool) }), ux.NextStep{
				Cmd: fmt.Sprintf(`frameworks cluster diagnose crashes --since %q`, crashWindow),
				Why: "List each crashed unit, core dump, segfault, and OOM kill per host.",
			})
		},
	})

	sections := []doctorSection{
		infra,
		{title: "Application Services", checks: serviceChecks(manifest.Services)},
		{title: "Interface Services", checks: serviceChecks(manifest.Interfaces)},
	}
	if len(manifest.Observability) > 0 {
		sections = append(sections, doctorSection{title: "Observability Services", checks: serviceChecks(manifest.Observability)})
	}
	hostTargets := diagnoseHostTargets(io.Discard, rc, "")
	sections = append(sections,
		doctorSection{title: "Listener Exposure", checks: doctorListenerChecks(pool, manifest, hostTargets)},
		doctorSection{title: "Source-Port Range", checks: doctorEphemeralRangeChecks(pool, manifest, hostTargets)},
		doctorSection{title: "Clock Sync", checks: doctorClockChecks(pool, manifest, hostTargets)},
	)
	if checks := doctorInternalCABundleChecks(pool, manifest, filepath.Dir(rc.ManifestPath), hostTargets); len(checks) > 0 {
		sections = append(sections, doctorSection{title: "Internal CA Bundle", checks: checks})
	}

	if pg != nil && pg.Enabled {
		sections = append(sections, doctorSection{title: "Database Migrations", checks: doctorDatabaseChecks(rc, pool, sharedEnv, doctorTarget, sshKey, deep)})
	}

	if ch := manifest.Infrastructure.ClickHouse; deep && ch != nil && ch.Enabled {
		sections = append(sections, doctorSection{checks: []doctorCheck{{name: "ClickHouse runtime capabilities", run: func(ctx context.Context) doctorOutcome {
			return doctorResultOutcome(doctorClickHouseCapabilities(ctx, pool, manifest, sharedEnv, doctorTarget), ux.NextStep{
				Cmd: "frameworks cluster migrate --phase expand --dry-run",
				Why: "Preview ClickHouse migrations required by the deployed service capabilities.",
			})
		}}}})
	}

	if ch := manifest.Infrastructure.ClickHouse; deep && ch != nil && ch.Enabled && metabaseEnabled(manifest) {
		sections = append(sections, doctorSection{checks: []doctorCheck{{name: metabaseDatabaseCheckName, run: func(ctx context.Context) doctorOutcome {
			return doctorMetabaseDatabase(ctx, manifest, sharedEnv)
		}}}})
	}

	sections = append(sections, doctorSection{title: "Edge Nodes", checks: []doctorCheck{{
		name:     "Edge inventory",
		progress: "listing edges the edge checks leave out",
		run: func(ctx context.Context) doctorOutcome {
			result := doctorEdgeInventory(ctx, rc)
			return doctorOutcome{result: result, passed: result.OK || result.Status == yugabyteLayoutWarning}
		},
	}, {
		name:     "Edge config version",
		progress: "reading every edge's config version from its Foghorn",
		run: func(ctx context.Context) doctorOutcome {
			result := doctorEdgeConfigVersions(ctx, rc)
			o := doctorOutcome{result: result, passed: result.OK || result.Status == yugabyteLayoutWarning}
			if !o.passed {
				o.steps = append(o.steps, ux.NextStep{
					Cmd: "frameworks edge provision --manifest <edges.yaml> --dry-run",
					Why: "Show each edge's config drift, then re-run without --dry-run to apply this CLI's edge config one node at a time.",
				})
			}
			return o
		},
	}}})
	sections = append(sections, doctorSection{checks: []doctorCheck{{name: "Edge bandwidth capacity", progress: "reading node budgets and applied revisions", run: func(ctx context.Context) doctorOutcome {
		result := doctorEdgeCapacity(ctx, rc)
		outcome := doctorOutcome{result: result, passed: result.OK || result.Status == yugabyteLayoutWarning}
		if !result.OK {
			outcome.steps = []ux.NextStep{{Cmd: "frameworks edge capacity show <node-id>", Why: "Inspect defaults and pending application, then set the real operator-owned link budgets."}}
		}
		return outcome
	}}}})
	sections = append(sections, doctorSection{checks: []doctorCheck{{name: "Edge host facts", progress: "reading each edge's reported kernel and Mist sandbox facts", run: func(ctx context.Context) doctorOutcome {
		result := doctorEdgeHostFacts(ctx, rc)
		outcome := doctorOutcome{result: result, passed: result.OK || result.Status == yugabyteLayoutWarning}
		if !result.OK {
			outcome.steps = []ux.NextStep{{Cmd: "frameworks cluster diagnose node <node-id>", Why: "Show the node's kernel, Landlock, Mist sandbox, controller package and edge-domain facts behind the warning."}}
		}
		return outcome
	}}}})

	return sections
}

// doctorDatabaseChecks are the PostgreSQL/YugabyteDB ledger and data checks. Each probes the tservers in order and
// keeps the first answer, since any tserver serves the cluster-replicated tables.
func doctorDatabaseChecks(rc *resolvedCluster, pool *fwssh.Pool, sharedEnv map[string]string, doctorTarget, sshKey string, deep bool) []doctorCheck {
	manifest := rc.Manifest
	hosts := postgresCandidateHosts(manifest, manifest.Infrastructure.Postgres)
	if len(hosts) == 0 {
		return []doctorCheck{doctorStaticCheck("Postgres migrations", doctorMissOutcome("Postgres migrations", "no postgres/yugabyte hosts resolvable in manifest"))}
	}
	databasePassword := strings.TrimSpace(sharedEnv["DATABASE_PASSWORD"])
	checks := []doctorCheck{
		{
			name:     "Postgres migrations",
			progress: "comparing embedded migrations with the _migrations ledger",
			run: func(ctx context.Context) doctorOutcome {
				var result *health.CheckResult
				for _, h := range hosts {
					result = doctorPostgresMigrations(ctx, pool, manifest, h, databasePassword, doctorTarget)
					if result.OK {
						break
					}
				}
				o := doctorOutcome{result: result, passed: result.OK}
				switch {
				case result.OK:
				case strings.Contains(result.Error, "--deep"):
					o.steps = append(o.steps, ux.NextStep{
						Cmd: "frameworks cluster doctor --deep",
						Why: "Decrypt gitops secrets so doctor can query Yugabyte _migrations.",
					})
				default:
					o.steps = append(o.steps, ux.NextStep{
						Cmd: "frameworks cluster migrate --phase expand --dry-run",
						Why: "Preview pending embedded PostgreSQL/YugabyteDB migrations and checksum drift.",
					})
				}
				return o
			},
		},
		{name: "Data migrations", run: func(ctx context.Context) doctorOutcome {
			return doctorResultOutcome(doctorDataMigrations(ctx, pool, manifest, doctorTarget), ux.NextStep{
				Cmd: "frameworks cluster data-migrate list",
				Why: "List required data migrations and their current state.",
			})
		}},
		{name: "Media authority convergence", run: func(ctx context.Context) doctorOutcome {
			return doctorResultOutcome(doctorMediaAuthorityConvergence(ctx, rc, pool, sshKey), ux.NextStep{
				Cmd: "frameworks cluster diagnose media-authority",
				Why: "List parked refresh targets, stuck or refused deliveries, and cell apply rejections with their reasons.",
			})
		}},
		{name: "Purser ledger currency", run: func(ctx context.Context) doctorOutcome {
			var result *health.CheckResult
			for _, h := range hosts {
				result = doctorPurserLedgerCurrency(ctx, pool, manifest, h, databasePassword)
				if result.OK || result.Metadata["non_eur_balance_rows"] != "" {
					break
				}
			}
			return doctorResultOutcome(result, ux.NextStep{
				Cmd: "frameworks cluster data-migrate list",
				Why: "Check the purser_eur_ledger_conversion_v0_3_11 data migration that converts non-EUR prepaid balances.",
			})
		}},
	}
	if deep {
		checks = append(checks, doctorCheck{name: "Postgres runtime capabilities", run: func(ctx context.Context) doctorOutcome {
			var result *health.CheckResult
			for _, h := range hosts {
				result = doctorPostgresCapabilities(ctx, pool, manifest, h, databasePassword, doctorTarget)
				if result.OK {
					break
				}
			}
			return doctorResultOutcome(result, ux.NextStep{
				Cmd: "frameworks cluster provision --only infrastructure",
				Why: "Reconcile owner/runtime database roles and grants, then apply pending migrations.",
			})
		}}, doctorCheck{name: "Account and billing recovery", run: func(ctx context.Context) doctorOutcome {
			return doctorAccountRecovery(ctx, rc, pool, sshKey)
		}})
	}
	return checks
}

func doctorServiceHostNames(name string, svc inventory.ServiceConfig, manifest *inventory.Manifest) []string {
	if name == "privateer" {
		return orchestrator.EffectivePrivateerHostsForManifest(svc, manifest)
	}
	return serviceHosts(svc)
}

func doctorServiceLabel(name, hostName string, replicas int) string {
	if replicas > 1 || name == "privateer" {
		return fmt.Sprintf("%s@%s", name, hostName)
	}
	return name
}

func clickHouseDoctorChecker(ch *inventory.ClickHouseConfig, sharedEnv map[string]string) *health.ClickHouseChecker {
	database := "default"
	if ch != nil && len(ch.Databases) > 0 && strings.TrimSpace(ch.Databases[0]) != "" {
		database = strings.TrimSpace(ch.Databases[0])
	}

	user := "default"
	password := ""
	if sharedEnv != nil && sharedEnv["CLICKHOUSE_PASSWORD"] != "" {
		user = "frameworks"
		if sharedEnv["CLICKHOUSE_USER"] != "" {
			user = sharedEnv["CLICKHOUSE_USER"]
		}
		password = sharedEnv["CLICKHOUSE_PASSWORD"]
	}

	return &health.ClickHouseChecker{User: user, Password: password, Database: database}
}

func checkClickHouseLocal(ctx context.Context, sshPool *fwssh.Pool, host inventory.Host, ch *inventory.ClickHouseConfig, sharedEnv map[string]string, authenticated bool) *health.CheckResult {
	if !authenticated {
		result := checkHostLocalTCP(ctx, sshPool, host, ch.Port)
		result.Name = "clickhouse"
		return result
	}
	result := &health.CheckResult{
		Name:      "clickhouse",
		CheckedAt: time.Now(),
		Metadata:  map[string]string{"access": "ssh-local-clickhouse"},
	}
	runner, err := sshPool.Get(&fwssh.ConnectionConfig{
		Address: host.ExternalIP, Port: 22, User: host.User, HostName: host.Name, Timeout: 30 * time.Second,
	})
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("ssh connect: %v", err)
		return result
	}
	checker := clickHouseDoctorChecker(ch, sharedEnv)
	start := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err = (&provisioner.SSHCHExecutor{Runner: runner}).Exec(
		probeCtx, "127.0.0.1", ch.Port, checker.User, checker.Password, checker.Database, "SELECT 1",
	)
	result.Latency = time.Since(start)
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("local query failed: %v", err)
		return result
	}
	result.OK, result.Status = true, "healthy"
	result.Message = fmt.Sprintf("Local ClickHouse query OK (latency: %v)", result.Latency)
	return result
}

// doctorKafkaBrokerProbe connects to a broker's listener from a shell on its
// host, at the WireGuard address the listener binds; tests replace it.
var doctorKafkaBrokerProbe = func(ctx context.Context, sshPool *fwssh.Pool, host inventory.Host, port int) *health.CheckResult {
	runner, err := getRunner(host, sshPool)
	if err == nil {
		if observed, readErr := runner.Run(ctx, kafkaObservedStageScript); readErr == nil && observed != nil {
			port = kafkaDoctorBrokerPort(port, parseKafkaObservedStages(observed.Stdout)[kafkaBrokerPropertiesPath])
		}
	}
	return checkHostLocalTCPAt(ctx, sshPool, host, kafkaListenAddress(host), port)
}

func kafkaDoctorBrokerPort(base int, stage string) int {
	if stage == kafkaAuthEnforced {
		return servicedefs.KafkaSASLPort(base)
	}
	return base
}

// checkPostgresLocal runs SELECT 1 as the postgres user over the local socket
// of the PostgreSQL server on host.
func checkPostgresLocal(ctx context.Context, sshPool *fwssh.Pool, host inventory.Host, port int) *health.CheckResult {
	result := &health.CheckResult{Name: "postgres", CheckedAt: time.Now(), Metadata: map[string]string{"access": "ssh-local-psql"}}
	if sshPool == nil {
		result.Status, result.Error = "unhealthy", "ssh pool is nil"
		return result
	}
	runner, err := getRunner(host, sshPool)
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("ssh connect: %v", err)
		return result
	}
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	start := time.Now()
	var one int
	exec := &provisioner.SSHExecutor{Runner: runner, UsePeerAuth: true}
	if err := exec.QueryRow(queryCtx, provisioner.ConnParams{Port: port, User: "postgres", Database: "postgres"}, "SELECT 1", nil, &one); err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("local query failed: %v", err)
		return result
	}
	result.Latency = time.Since(start)
	result.OK, result.Status = true, "healthy"
	result.Message = fmt.Sprintf("Local PostgreSQL query OK (latency: %v)", result.Latency)
	return result
}

func checkYugabyteLocalYSQL(ctx context.Context, sshPool *fwssh.Pool, host inventory.Host, pg *inventory.PostgresConfig) *health.CheckResult {
	result := &health.CheckResult{
		Name:      "yugabyte",
		CheckedAt: time.Now(),
		Metadata:  map[string]string{"access": "ssh-local-ysqlsh"},
	}
	if sshPool == nil {
		result.OK = false
		result.Status = "unhealthy"
		result.Error = "ssh pool is nil"
		return result
	}
	runner, err := sshPool.Get(&fwssh.ConnectionConfig{
		Address:  host.ExternalIP,
		Port:     22,
		User:     host.User,
		HostName: host.Name,
		Timeout:  30 * time.Second,
	})
	if err != nil {
		result.OK = false
		result.Status = "unhealthy"
		result.Error = fmt.Sprintf("ssh connect: %v", err)
		return result
	}
	return probeYugabyteLocalYSQL(ctx, runner, pg, result)
}

func probeYugabyteLocalYSQL(ctx context.Context, runner fwssh.Runner, pg *inventory.PostgresConfig, result *health.CheckResult) *health.CheckResult {
	exec := &provisioner.SSHExecutor{Runner: runner, UseYugabyteTools: true}
	conn := provisioner.ConnParams{
		Port:     pg.EffectivePort(),
		User:     "yugabyte",
		Database: "yugabyte",
	}
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// ysqlsh is timed on the node: timing it from here would add the SQL file
	// upload and several SSH round trips, which dwarf the database's answer.
	out, err := runner.Run(queryCtx, yugabyteYSQLTimingProbe(conn))
	if err != nil || out == nil || out.ExitCode != 0 {
		result.OK = false
		result.Status = "unhealthy"
		result.Error = "local YSQL query failed: " + diagnosticCommandError(out, err)
		return result
	}
	latency, err := parseYugabyteYSQLTiming(out.Stdout)
	if err != nil {
		result.OK = false
		result.Status = "unhealthy"
		result.Error = fmt.Sprintf("local YSQL query: %v", err)
		return result
	}
	result.Latency = latency

	var version string
	if err := exec.QueryRow(queryCtx, conn, "SELECT version()", nil, &version); err == nil {
		result.Metadata["version"] = version
		if strings.Contains(version, "YugabyteDB") {
			result.Metadata["type"] = "yugabyte"
		}
	}

	result.OK = true
	result.Status = "healthy"
	result.Message = fmt.Sprintf("Local YSQL query OK (ysqlsh connect and SELECT 1 on the node: %v)", result.Latency.Round(time.Millisecond))
	return result
}

// yugabyteYSQLTimingProbe runs ysqlsh's connect and SELECT 1 on the node with
// the same client, address and role as SSHExecutor, and prints the elapsed
// microseconds as ysql_elapsed_us=N.
func yugabyteYSQLTimingProbe(conn provisioner.ConnParams) string {
	return fmt.Sprintf(`%s
yb_client="$(fw_yb_bin ysqlsh)" || exit 1
start=$(date +%%s%%N)
"$yb_client" -X -h "$(fw_ysql_host %d)" -p %d -U %s -d %s -v ON_ERROR_STOP=1 -tA -c 'SELECT 1' >/dev/null || exit 2
end=$(date +%%s%%N)
echo "ysql_elapsed_us=$(( (end - start) / 1000 ))"`,
		provisioner.YugabyteBinaryResolverShell, conn.Port, conn.Port, fwssh.ShellQuote(conn.User), fwssh.ShellQuote(conn.Database))
}

func parseYugabyteYSQLTiming(output string) (time.Duration, error) {
	for _, field := range strings.Fields(output) {
		if value, ok := strings.CutPrefix(field, "ysql_elapsed_us="); ok {
			us, err := strconv.ParseInt(value, 10, 64)
			if err != nil || us < 0 {
				return 0, fmt.Errorf("unreadable timing %q", value)
			}
			return time.Duration(us) * time.Microsecond, nil
		}
	}
	return 0, fmt.Errorf("no timing in %q", strings.TrimSpace(output))
}

// postgresCandidateHosts returns the manifest hosts to probe for a
// Postgres/Yugabyte deployment, in order: every Yugabyte node, or the single
// configured host for vanilla Postgres. Doctor and migration checks use this
// list so they iterate the cluster instead of pinning the first node.
func postgresCandidateHosts(manifest *inventory.Manifest, pg *inventory.PostgresConfig) []inventory.Host {
	names := make([]string, 0, len(pg.Nodes)+1)
	for _, n := range pg.Nodes {
		names = append(names, n.Host)
	}
	if len(names) == 0 {
		names = append(names, pg.Host)
	}
	hosts := make([]inventory.Host, 0, len(names))
	for _, hn := range names {
		if h, ok := manifest.GetHost(hn); ok {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// yugabyteYSQLSlowThreshold is the node-local ysqlsh connect-and-SELECT-1 time
// past which a tserver counts as degraded. Staging tservers answer in 26-33 ms
// (SELECT 1 itself well under 2 ms), so this only trips on a stalled node.
const yugabyteYSQLSlowThreshold = time.Second

// checkYugabyteCluster probes YSQL on every tserver and asks the masters
// which tservers are alive. It is healthy only when every node answers within
// yugabyteYSQLSlowThreshold and every manifest node is a live tserver; it is
// degraded while at least one node still serves YSQL, and unhealthy when none
// does.
func checkYugabyteCluster(ctx context.Context, sshPool *fwssh.Pool, manifest *inventory.Manifest, pg *inventory.PostgresConfig) *health.CheckResult {
	hosts := postgresCandidateHosts(manifest, pg)
	if len(hosts) == 0 {
		return &health.CheckResult{Name: "yugabyte", CheckedAt: time.Now(), OK: false, Status: "unhealthy", Error: "no yugabyte nodes resolvable in manifest"}
	}
	result := &health.CheckResult{Name: "yugabyte", CheckedAt: time.Now(), Metadata: map[string]string{}}
	var problems, latencies []string
	serving := 0
	for _, host := range hosts {
		res := yugabyteDoctorNodeProbeFn(ctx, sshPool, host, pg)
		if !res.OK {
			problems = append(problems, fmt.Sprintf("%s: %s", host.Name, firstNonEmpty(res.Error, res.Status, "probe failed")))
			continue
		}
		serving++
		if result.Latency < res.Latency {
			result.Latency = res.Latency
		}
		if version := res.Metadata["version"]; version != "" {
			result.Metadata["version"] = version
		}
		latency := res.Latency.Round(time.Millisecond)
		latencies = append(latencies, fmt.Sprintf("%s %v", host.Name, latency))
		if res.Latency > yugabyteYSQLSlowThreshold {
			problems = append(problems, fmt.Sprintf("%s: YSQL took %v (limit %v)", host.Name, latency, yugabyteYSQLSlowThreshold))
		}
	}
	if serving == 0 {
		result.Status = "unhealthy"
		result.Error = "no tserver answers YSQL: " + strings.Join(problems, "; ")
		return result
	}
	if dead, err := yugabyteTServerLivenessFn(ctx, sshPool, manifest, pg); err != nil {
		problems = append(problems, "tserver liveness unreadable: "+err.Error())
	} else {
		problems = append(problems, dead...)
	}
	if len(problems) > 0 {
		result.Status = "degraded"
		result.Error = fmt.Sprintf("%d/%d tserver(s) answer YSQL; %s", serving, len(hosts), strings.Join(problems, "; "))
		return result
	}
	result.OK, result.Status = true, "healthy"
	result.Message = fmt.Sprintf("%d/%d tservers alive and answer YSQL (%s)", serving, len(hosts), strings.Join(latencies, ", "))
	return result
}

// yugabyteDoctorNodeProbeFn is the per-tserver probe checkYugabyteCluster runs; tests substitute node health.
var yugabyteDoctorNodeProbeFn = checkYugabyteLocalYSQL

// yugabyteTServerLivenessFn reports manifest tservers the masters do not list
// as ALIVE; tests substitute the master's view.
var yugabyteTServerLivenessFn = yugabyteDeadTServers

// yugabyteHostSelectionProbeFn is the local YSQL probe firstHealthyYugabyteHost
// selects with; tests substitute node health.
var yugabyteHostSelectionProbeFn = checkYugabyteLocalYSQL

// firstHealthyYugabyteHost returns the first candidate tserver that answers a
// local YSQL probe (SELECT 1 via ysqlsh), so admin DB operations (e.g. migrations
// applied through ysqlsh on the node's own YSQL listener) target a node whose database
// is actually up, not merely one reachable over SSH. Selection only; it does not
// retry a mutation across nodes.
func firstHealthyYugabyteHost(ctx context.Context, sshPool *fwssh.Pool, hosts []inventory.Host, pg *inventory.PostgresConfig) (inventory.Host, bool) {
	for _, h := range hosts {
		if yugabyteHostSelectionProbeFn(ctx, sshPool, h, pg).OK {
			return h, true
		}
	}
	return inventory.Host{}, false
}

func checkServiceEndpoint(ctx context.Context, sshPool *fwssh.Pool, host inventory.Host, name string, svc inventory.ServiceConfig, port int) *health.CheckResult {
	probe := doctorServiceProbe(name, svc)
	if probe.Protocol == "tcp" {
		return checkHostLocalTCPAt(ctx, sshPool, host, doctorServiceProbeAddress(svc), port)
	}
	return checkServiceHTTPPath(ctx, sshPool, host, svc, port, probe.Path)
}

func checkServiceHTTPPath(ctx context.Context, sshPool *fwssh.Pool, host inventory.Host, svc inventory.ServiceConfig, port int, path string) *health.CheckResult {
	address := doctorServiceProbeAddress(svc)
	result := &health.CheckResult{
		Name:      "http",
		CheckedAt: time.Now(),
		Metadata: map[string]string{
			"access": "ssh-local-http",
			"url":    "http://" + net.JoinHostPort(address, strconv.Itoa(port)) + path,
		},
	}
	if sshPool == nil {
		result.Status, result.Error = "unhealthy", "ssh pool is nil"
		return result
	}
	runner, err := sshPool.Get(&fwssh.ConnectionConfig{
		Address: host.ExternalIP, Port: 22, User: host.User, HostName: host.Name, Timeout: 30 * time.Second,
	})
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("ssh connect: %v", err)
		return result
	}
	return checkServiceHTTPWithRunner(ctx, runner, address, port, path, result)
}

func checkServiceHTTPWithRunner(ctx context.Context, runner fwssh.Runner, address string, port int, path string, result *health.CheckResult) *health.CheckResult {
	command := doctorHTTPProbeCommandAt(address, port, path)
	start := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	commandResult, err := runner.Run(probeCtx, command)
	result.Latency = time.Since(start)
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("ssh probe: %v", err)
		return result
	}
	body, code, parseErr := splitCurlStatus(commandResult.Stdout)
	status := strconv.Itoa(code)
	if parseErr != nil {
		status = strings.TrimSpace(commandResult.Stdout)
	}
	result.Metadata["status_code"] = status
	if commandResult.ExitCode != 0 {
		result.Status = "unhealthy"
		result.Error = fmt.Sprintf("local HTTP probe failed (exit %d): %s", commandResult.ExitCode, strings.TrimSpace(commandResult.Stderr))
		return result
	}
	if strings.HasPrefix(status, "2") {
		result.OK, result.Status = true, "healthy"
		result.Message = fmt.Sprintf("HTTP %s via SSH (latency: %v)", status, result.Latency)
		return result
	}
	result.Status = "degraded"
	if strings.HasPrefix(status, "5") {
		result.Status = "unhealthy"
	}
	result.Error = fmt.Sprintf("local HTTP endpoint returned %s", status)
	if reason := doctorHTTPBodyReason(body); reason != "" {
		result.Error += ": " + reason
	}
	return result
}

// doctorHTTPBodyReason extracts the "message" (or "reason") a failing health endpoint returns in its JSON
// body, so the doctor line says why the probe failed and not only the status code.
func doctorHTTPBodyReason(body string) string {
	var payload struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil {
		return ""
	}
	reason := payload.Message
	if reason == "" {
		reason = payload.Reason
	}
	reason = strings.Join(strings.Fields(reason), " ")
	if len(reason) > 400 {
		reason = reason[:400] + "..."
	}
	return reason
}

func checkHostLocalTCP(ctx context.Context, sshPool *fwssh.Pool, host inventory.Host, port int) *health.CheckResult {
	return checkHostLocalTCPAt(ctx, sshPool, host, "127.0.0.1", port)
}

// checkHostLocalTCPAt connects to address:port from a shell on host, for a
// listener that binds the host's WireGuard address rather than loopback.
func checkHostLocalTCPAt(ctx context.Context, sshPool *fwssh.Pool, host inventory.Host, address string, port int) *health.CheckResult {
	result := &health.CheckResult{
		Name:      "tcp",
		CheckedAt: time.Now(),
		Metadata: map[string]string{
			"access":  "ssh-local-tcp",
			"address": net.JoinHostPort(address, strconv.Itoa(port)),
		},
	}
	if sshPool == nil {
		result.Status, result.Error = "unhealthy", "ssh pool is nil"
		return result
	}
	runner, err := sshPool.Get(&fwssh.ConnectionConfig{
		Address: host.ExternalIP, Port: 22, User: host.User, HostName: host.Name, Timeout: 30 * time.Second,
	})
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("ssh connect: %v", err)
		return result
	}
	command := doctorTCPProbeCommandAt(address, port)
	start := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	commandResult, err := runner.Run(probeCtx, command)
	result.Latency = time.Since(start)
	if err != nil {
		result.Status, result.Error = "unhealthy", fmt.Sprintf("ssh probe: %v", err)
		return result
	}
	if commandResult.ExitCode != 0 {
		result.Status = "unhealthy"
		result.Error = fmt.Sprintf("local TCP connect failed (exit %d): %s", commandResult.ExitCode, strings.TrimSpace(commandResult.Stderr))
		return result
	}
	result.OK, result.Status = true, "healthy"
	result.Message = fmt.Sprintf("Local TCP connect OK (latency: %v)", result.Latency)
	return result
}

func doctorTCPProbeCommand(port int) string {
	return doctorTCPProbeCommandAt("127.0.0.1", port)
}

func doctorTCPProbeCommandAt(address string, port int) string {
	return fmt.Sprintf("timeout 6 bash -c %s", fwssh.ShellQuote(fmt.Sprintf("exec 3<>/dev/tcp/%s/%d", address, port)))
}

func doctorHTTPProbeCommand(port int, path string) string {
	return doctorHTTPProbeCommandAt("127.0.0.1", port, path)
}

func doctorHTTPProbeCommandAt(address string, port int, path string) string {
	url := "http://" + net.JoinHostPort(address, strconv.Itoa(port)) + path
	return "curl -sS -w '\\n%{http_code}' --max-time 5 " + fwssh.ShellQuote(url)
}

// doctorServiceProbeAddress is where a service answers a shell on its own
// host: loopback, except a Livepeer signer whose http_addr binds the host's
// WireGuard address alone.
func doctorServiceProbeAddress(svc inventory.ServiceConfig) string {
	if host, _, err := net.SplitHostPort(strings.TrimSpace(svc.Config["http_addr"])); err == nil {
		if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
			return ip.String()
		}
	}
	return "127.0.0.1"
}

type doctorProbe struct {
	Protocol string
	Path     string
}

func doctorServiceProbe(name string, svc inventory.ServiceConfig) doctorProbe {
	def, ok := resolveServiceDefinition(name, svc)
	if !ok {
		return doctorProbe{Protocol: "http", Path: "/health"}
	}
	switch def.HealthProtocol {
	case "grpc", "tcp":
		return doctorProbe{Protocol: "tcp"}
	case "http":
		// Probe the fleet-wide readiness path: the doctor must fail a service that
		// is live but cannot serve, such as Chandler before its immutable store is
		// reachable. The doctor does not read each host's release, so services
		// whose /ready is newer than the oldest supported release are probed on
		// /health (servicedefs.ReadySince).
		if def.ReadinessPath() == "" {
			return doctorProbe{Protocol: "tcp"}
		}
		return doctorProbe{Protocol: "http", Path: def.ReadinessPath()}
	default:
		return doctorProbe{Protocol: "http", Path: "/health"}
	}
}

// doctorControlPlane runs ControlPlaneReadiness, prints its section, and
// returns the report plus next-steps derived from any warnings.
func doctorControlPlane(cmd *cobra.Command, rc *resolvedCluster, serviceToken string, sharedEnv map[string]string, deep bool) (readiness.Report, []ux.NextStep) {
	var identityWarning *readiness.Warning
	manifest := rc.Manifest
	systemTenantID := contextSystemTenantID(rc)
	if !deep && systemTenantID == "" {
		return readiness.Report{}, nil
	}

	qmAddr, _ := resolveServiceGRPCAddr(manifest, "quartermaster", 19002) //nolint:errcheck // empty on miss is the intent

	runtimeData := map[string]any{
		"service_token": serviceToken,
	}
	var sess *remoteaccess.Session
	if deep {
		if internalPKIBootstrapRequired(manifest) {
			pki, pkiErr := loadInternalPKIBootstrap(sharedEnv, filepath.Dir(rc.ManifestPath))
			if pkiErr != nil {
				report := readiness.Report{Checked: true, Warnings: []readiness.Warning{{
					Subject: "control-plane.transport",
					Detail:  fmt.Sprintf("Could not load internal PKI for control-plane checks: %v", pkiErr),
				}}}
				return renderDoctorControlPlane(cmd, systemTenantID, qmAddr, report)
			}
			runtimeData["internal_pki_bootstrap"] = pki
		}
		var err error
		sess, err = remoteaccess.OpenSession(remoteaccess.Options{
			Manifest:      manifest,
			SSHKeyPath:    stringFlag(cmd, "ssh-key").Value,
			AllowInsecure: isDevProfile(manifest),
		})
		if err != nil {
			report := readiness.Report{Checked: true, Warnings: []readiness.Warning{{
				Subject: "control-plane.transport",
				Detail:  fmt.Sprintf("Could not open tunneled control-plane session: %v", err),
			}}}
			return renderDoctorControlPlane(cmd, systemTenantID, qmAddr, report)
		}
		defer sess.Close()

		resolved, warning := doctorResolveSystemTenantID(systemTenantID, func() (string, error) {
			return resolveSystemTenantIDViaQM(cmd.Context(), manifest, runtimeData, sess)
		})
		if warning != nil && resolved == "" {
			report := readiness.Report{Checked: true, Warnings: []readiness.Warning{*warning}}
			return renderDoctorControlPlane(cmd, "(unresolved)", qmAddr, report)
		}
		systemTenantID = resolved
		identityWarning = warning
	}
	runtimeData["system_tenant_id"] = systemTenantID

	// Deep checks use the same SSH-forwarded service endpoints as provisioning.
	// Default checks remain unauthenticated and therefore unchecked.
	report := buildControlPlaneReport(cmd.Context(), manifest, runtimeData, sess)
	if identityWarning != nil {
		report.Warnings = append(report.Warnings, *identityWarning)
	}
	return renderDoctorControlPlane(cmd, systemTenantID, qmAddr, report)
}

// contextSystemTenantID is the system tenant UUID the active context
// saved, used only when that context also supplied the manifest for its own
// cluster. A manifest passed explicitly (--manifest, --gitops-dir) or another
// --cluster may name a different platform, so its system tenant is resolved
// from that platform's Quartermaster.
func contextSystemTenantID(rc *resolvedCluster) string {
	if rc == nil {
		return ""
	}
	if !rc.manifestFromActiveContext() {
		return ""
	}
	return strings.TrimSpace(rc.ContextSystemTenantID)
}

// doctorResolveSystemTenantID verifies the saved identity against Quartermaster.
// A stale identity is a warning; control-plane checks still use the live UUID.
func doctorResolveSystemTenantID(saved string, viaQuartermaster func() (string, error)) (string, *readiness.Warning) {
	saved = strings.TrimSpace(saved)
	id, err := viaQuartermaster()
	if err == nil && strings.TrimSpace(id) == "" {
		err = errors.New("empty UUID in the ResolveTenantAliases response")
	}
	if err != nil {
		return "", &readiness.Warning{
			Subject: "control-plane.system-tenant",
			Detail:  fmt.Sprintf("Could not resolve the system tenant (alias %q) from Quartermaster: %v", bootstrap.SystemTenantAlias, err),
			Remediation: readiness.Remediation{
				Cmd: "frameworks cluster provision",
				Why: "Provisioning runs the Quartermaster bootstrap that establishes the system tenant alias.",
			},
		}
	}
	id = strings.TrimSpace(id)
	if saved != "" && saved != id {
		return id, &readiness.Warning{
			Subject: "control-plane.system-tenant",
			Detail:  fmt.Sprintf("Saved system tenant %s differs from Quartermaster's %s; using Quartermaster's identity", saved, id),
		}
	}
	return id, nil
}

func renderDoctorControlPlane(cmd *cobra.Command, systemTenantID, qmAddr string, report readiness.Report) (readiness.Report, []ux.NextStep) {
	out := cmd.OutOrStdout()
	if fwcfg.GetRuntimeOverrides().OutputJSON {
		out = io.Discard
	}

	fmt.Fprintln(out, "")
	ux.Subheading(out, "Control Plane:")
	fmt.Fprintf(out, "  system tenant:  %s\n", systemTenantID)
	if qmAddr != "" {
		fmt.Fprintf(out, "  quartermaster:  %s\n", qmAddr)
	}
	switch {
	case !report.Checked:
		ux.Warn(out, "control-plane not verified (pass --deep for the authenticated check)")
	case len(report.Warnings) == 0:
		ux.Success(out, "control-plane verified")
	default:
		for _, w := range report.Warnings {
			ux.Warn(out, w.Detail)
		}
	}

	var steps []ux.NextStep
	for _, w := range report.Warnings {
		if w.Remediation.Cmd == "" && w.Remediation.Why == "" {
			continue
		}
		steps = append(steps, ux.NextStep{Cmd: w.Remediation.Cmd, Why: w.Remediation.Why})
	}
	return report, steps
}

func doctorControlPlaneDetail(r readiness.Report, deep bool) string {
	if !r.Checked {
		if deep {
			return "not verified (insufficient context; run 'cluster provision' first)"
		}
		return "not verified (pass --deep for authenticated check)"
	}
	if len(r.Warnings) == 0 {
		return "healthy"
	}
	if len(r.Warnings) == 1 {
		return "1 warning"
	}
	return fmt.Sprintf("%d warnings", len(r.Warnings))
}

// doctorServiceRemediation maps a failing service name to a next-step.
// Known infrastructure names get curated commands; everything else falls
// through to `cluster logs <name>`.
func doctorServiceRemediation(serviceName string) ux.NextStep {
	baseName, _, _ := strings.Cut(serviceName, "@")
	n := strings.ToLower(baseName)
	switch {
	case strings.HasPrefix(n, "source-port range on "), strings.HasPrefix(n, "listeners on "):
		return hostBaselineRemediation(strings.HasSuffix(n, " (edge)"))
	case n == "yugabyte layout":
		return ux.NextStep{
			Cmd: "frameworks cluster yugabyte relayout plan --database <name>",
			Why: "A database keeps its creation-time placement until it is relaid out; plan shows what a relayout would move.",
		}
	case n == "yugabyte settings":
		return ux.NextStep{
			Cmd: "frameworks cluster provision --only infrastructure",
			Why: "The yugabyte role renders the tserver flags (read committed on); a connection shortfall needs more tservers or a higher ysql_max_connections.",
		}
	case n == strings.ToLower(postgresCollationCheckName):
		return ux.NextStep{
			Cmd: "frameworks cluster doctor",
			Why: "A collation version that could not be read leaves a moved collation library undetected; restore SSH and SQL access to the server and rerun.",
		}
	case strings.HasPrefix(n, "postgres"), strings.HasPrefix(n, "yugabyte"):
		return ux.NextStep{
			Cmd: "frameworks cluster logs postgres",
			Why: "Inspect Postgres for connection/startup errors.",
		}
	case strings.HasPrefix(n, "kafka"):
		return ux.NextStep{
			Cmd: "frameworks cluster diagnose kafka",
			Why: "Kafka diagnosis checks broker health and topic state.",
		}
	case strings.HasPrefix(n, "clickhouse"):
		return ux.NextStep{
			Cmd: "frameworks cluster logs clickhouse",
			Why: "Inspect ClickHouse for startup/credential errors.",
		}
	case strings.HasPrefix(n, "redis"):
		return ux.NextStep{
			Cmd: "frameworks cluster logs redis",
			Why: "Inspect Redis for connection/persistence errors.",
		}
	}
	return ux.NextStep{
		Cmd: fmt.Sprintf("frameworks cluster logs %s", baseName),
		Why: "Review service logs for startup or dependency errors.",
	}
}

// hostBaselineRemediation is the fix for a host's source-port range or
// listener exposure: both come from the host baseline (node_tuning's sysctls
// and resolver policy) and the services' rendered binds, which the provision
// flow converges. An edge re-applies them through `edge provision`, without
// interrupting media; a self-hosted edge applies the host baseline on the
// host itself.
func hostBaselineRemediation(edge bool) ux.NextStep {
	if edge {
		return ux.NextStep{
			Cmd: "frameworks edge provision --manifest <edge.yaml>",
			Why: "Re-applies the edge role, host baseline included, to edges that drifted; a host-baseline-only change applies without a drain or media restart. On a self-hosted edge run `sudo frameworks edge tune --write` on the host.",
		}
	}
	return ux.NextStep{
		Cmd: "frameworks cluster provision",
		Why: "Converges node_tuning (source-port range, reserved ports, resolver policy) and each service's listen addresses on platform hosts.",
	}
}

func renderReadinessBlock(cmd *cobra.Command, report readiness.Report, notCheckedFallback []ux.NextStep) {
	out := cmd.OutOrStdout()
	if !report.Checked {
		ux.Warn(out, "control-plane not verified (no service token available in this command)")
		ux.PrintNextSteps(out, notCheckedFallback)
		return
	}
	if len(report.Warnings) == 0 {
		ux.Success(out, "control-plane verified")
		return
	}
	for _, w := range report.Warnings {
		ux.Warn(out, w.Detail)
	}
	steps := make([]ux.NextStep, 0, len(report.Warnings))
	for _, w := range report.Warnings {
		if w.Remediation.Cmd == "" && w.Remediation.Why == "" {
			continue
		}
		steps = append(steps, ux.NextStep{Cmd: w.Remediation.Cmd, Why: w.Remediation.Why})
	}
	ux.PrintNextSteps(out, steps)
}

func printHealthResult(cmd *cobra.Command, serviceName string, result *health.CheckResult) {
	if fwcfg.GetRuntimeOverrides().OutputJSON {
		return
	}

	statusStr := result.Status
	if result.Message != "" {
		statusStr = result.Message
	} else if result.Error != "" {
		statusStr = result.Error
	}

	line := fmt.Sprintf("%-20s: %s", serviceName, statusStr)
	switch {
	case result.OK:
		ux.Success(cmd.OutOrStdout(), line)
	case result.Status == "degraded", result.Status == yugabyteLayoutWarning:
		ux.Warn(cmd.OutOrStdout(), line)
	default:
		ux.Fail(cmd.OutOrStdout(), line)
	}

	if verbose && len(result.Metadata) > 0 {
		for k, v := range result.Metadata {
			fmt.Fprintf(cmd.OutOrStdout(), "    %s: %s\n", k, v)
		}
	}
}

// warningOutput preserves the command's configured diagnostic stream.
func (rc *resolvedCluster) warningOutput() io.Writer {
	if rc.warningWriter != nil {
		return rc.warningWriter
	}
	return os.Stderr
}
