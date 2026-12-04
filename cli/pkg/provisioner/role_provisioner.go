package provisioner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"frameworks/cli/internal/runtimeassets"
	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
	goansible_result "github.com/apenella/go-ansible/v2/pkg/execute/result"
)

// RoleVarsBuilder maps a service's manifest entry into the variable bag a
// frameworks.infra.<role> role expects. Implementations are per-service and
// are the one place orchestration knowledge crosses into Ansible variable
// form.
type RoleVarsBuilder func(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (map[string]any, error)

// RoleDetector is the Go-layer reconnaissance hook. Runs before any playbook
// and does not mutate state — reports ServiceState for the orchestrator's
// "does this already exist?" decision. The rendered ServiceConfig is included
// so instance-scoped roles can detect the exact unit they are about to manage.
type RoleDetector func(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (*detect.ServiceState, error)

// RoleFingerprinter is the optional Go-layer desired-state hook used by
// `cluster diff` and `cluster apply` to classify a confirmed change. It
// produces an ExpectedFile per FileKind the service models: binary, env file,
// systemd unit, certs. Signature mirrors RoleVarsBuilder so the fingerprinter
// sees the same ServiceConfig the vars builder sees.
//
// Returning no entries leaves the change classified as infrastructure; it
// does not bypass the authoritative Ansible check-mode planner.
type RoleFingerprinter func(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (*detect.Fingerprint, error)

// RoleBuildHelpers is a tiny handle the builder/detector uses to reach the
// surrounding machinery (SSH pool for detection reads, distro/arch probes,
// artifact resolution). Passing it as a parameter keeps the builder pure
// (easier to test) while still letting it resolve runtime facts.
type RoleBuildHelpers struct {
	SSHPool         *ssh.Pool
	DetectRemoteOS  func(ctx context.Context, host inventory.Host) (string, string, error)
	DetectDistro    func(ctx context.Context, host inventory.Host) (string, error)
	ResolveArtifact func(name, arch, channel string, metadata map[string]any) (ResolvedArtifact, error)
}

// meshOrExternal returns metadata["advertised_host"] when populated (CLI sets
// this on mesh-addressed infra tasks), otherwise the host's ExternalIP / name.
// Role builders emitting advertised peer addresses should use this so existing
// manifests keep rendering ExternalIP verbatim when no mesh address is set.
func meshOrExternal(metadata map[string]any, host inventory.Host) string {
	if advertised, ok := metadata["advertised_host"].(string); ok && advertised != "" {
		return advertised
	}
	return hostAddressFor(host)
}

// ResolvedArtifact is the subset of gitops artifact metadata roles consume:
// URL + checksum together pin both identity and integrity, and the version
// string surfaces in validation output + Goss files.
type ResolvedArtifact struct {
	URL      string
	Checksum string
	Version  string
	Arch     string
}

// RolePlaybookProvisioner is the generic Provisioner backed by an Ansible
// role. One instance per service; the role name and vars builder carry all
// the per-service details.
//
// Detect stays Go for the fast path (no playbook, no subprocess). Provision,
// Validate, and Initialize are the same role invoked with different tags:
//
//	Provision  → tags: install,configure,service,validate
//	Validate   → tags: validate
//	Initialize → tags: init
//	Cleanup    → tags: cleanup
//	Stop       → tags: stop
type RolePlaybookProvisioner struct {
	*BaseProvisioner

	// RoleName is only used for logging; the playbook file drives role
	// selection via its own `roles:` block. Kept here so error messages
	// carry service identity.
	RoleName string

	// PlaybookRel is the playbook path relative to the ansible/ root, e.g.
	// "playbooks/yugabyte.yml". Ignored when PlaybookSelector is set.
	PlaybookRel string

	// PlaybookSelector picks the playbook per apply. Used by mode-dispatch
	// provisioners that route between compose_stack (docker) and go_service
	// (native) based on ServiceConfig.Mode.
	PlaybookSelector func(config ServiceConfig) string

	// Builder produces the extra-vars map for Provision/Validate/Initialize.
	// Same builder for all three — the role's own tag dispatch decides
	// which tasks run.
	Builder RoleVarsBuilder

	// Detector is optional. When nil, Detect returns {Exists:false,Running:false}
	// which causes the orchestrator to always run the role. Provisioners used by
	// cluster provisioning must register a detector so rollback can distinguish
	// preexisting services from services created in the current run.
	Detector RoleDetector

	// Fingerprinter is optional. When nil, Fingerprint returns no typed file
	// evidence; the Ansible check-mode planner still determines whether the
	// role would change managed state. Services opt in by registering a
	// fingerprinter that returns expected hashes for the file kinds they model.
	Fingerprinter RoleFingerprinter

	// InspectionVars is optional. It returns the role variables as a check
	// depends on them, for a role that reads a variable for something other
	// than its bytes (inspection.go). Nil means every variable counts as is.
	InspectionVars RoleInspectionVars

	// AnsibleRoot is the absolute path to the ansible/ tree. Resolved once
	// in NewRolePlaybookProvisioner via FindAnsibleRoot.
	AnsibleRoot string

	// Executor is the ansiblerun executor — shared across services.
	Executor *ansiblerun.Executor

	// Ensurer resolves requirements.yml (collections + galaxy roles) into a
	// per-user cache on first use. Cached by sha256 so steady-state applies
	// skip ansible-galaxy entirely.
	Ensurer *ansiblerun.CollectionEnsurer
}

// NewRolePlaybookProvisioner constructs a provisioner that runs the named
// role via ansible-playbook. Returns an error if the ansible root cannot be
// located or if ansible-playbook is missing on PATH.
func NewRolePlaybookProvisioner(name string, pool *ssh.Pool, roleName, playbookRel string, builder RoleVarsBuilder, detector RoleDetector) (Provisioner, error) {
	root, err := FindAnsibleRoot()
	if err != nil {
		return nil, fmt.Errorf("%s: locate ansible root: %w", name, err)
	}
	exec, err := ansiblerun.NewExecutor()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &RolePlaybookProvisioner{
		BaseProvisioner: NewBaseProvisioner(name, pool),
		RoleName:        roleName,
		PlaybookRel:     playbookRel,
		Builder:         builder,
		Detector:        detector,
		AnsibleRoot:     root,
		Executor:        exec,
		Ensurer: &ansiblerun.CollectionEnsurer{
			RequirementsFile: filepath.Join(root, "requirements.yml"),
		},
	}, nil
}

// FindAnsibleRoot returns the ansible/ root the provisioners run playbooks
// from. Resolution lives in runtimeassets.AnsibleRoot: $FRAMEWORKS_ANSIBLE_ROOT,
// then (development builds only) an ansible/ checkout above the working
// directory, then the tree embedded in the CLI binary.
func FindAnsibleRoot() (string, error) {
	return runtimeassets.AnsibleRoot()
}

// Detect delegates to the per-service detector or reports unknown.
func (r *RolePlaybookProvisioner) Detect(ctx context.Context, host inventory.Host) (*detect.ServiceState, error) {
	return r.DetectWithConfig(ctx, host, ServiceConfig{})
}

// DetectWithConfig delegates to the per-service detector with the rendered
// ServiceConfig so rollback detection can stay instance-scoped.
func (r *RolePlaybookProvisioner) DetectWithConfig(ctx context.Context, host inventory.Host, config ServiceConfig) (*detect.ServiceState, error) {
	if r.Detector == nil {
		return &detect.ServiceState{Exists: false, Running: false}, nil
	}
	return r.Detector(ctx, host, config, r.helpers())
}

// Fingerprint delegates to the per-service fingerprinter. A nil result means
// the provisioner has no typed file evidence; Ansible check mode still decides
// whether the host differs from desired state.
func (r *RolePlaybookProvisioner) Fingerprint(ctx context.Context, host inventory.Host, config ServiceConfig) (*detect.Fingerprint, error) {
	if r.Fingerprinter == nil {
		return nil, nil
	}
	return r.Fingerprinter(ctx, host, config, r.helpers())
}

// Provision runs the role with install+configure+service+validate tags.
func (r *RolePlaybookProvisioner) Provision(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	return r.runWithTags(ctx, host, config, []string{"install", "configure", "service", "validate"})
}

// Deploy runs install+configure+service WITHOUT the validate tag, so a caller (cluster upgrade) can gate on validation
// and roll back a failed readiness check itself. Provision is Deploy + the validate tag.
func (r *RolePlaybookProvisioner) Deploy(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	return r.runWithTags(ctx, host, config, []string{"install", "configure", "service"})
}

// Validate re-runs only the validate tag. No state mutation.
func (r *RolePlaybookProvisioner) Validate(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	render, err := r.Render(ctx, host, config)
	if err != nil {
		return err
	}
	return render.Validate(ctx)
}

// Initialize runs the init tag (one-time data setup — databases, topics,
// schemas). The role tags this "init" + "never" so it only runs when
// explicitly selected; regular Provision skips it.
func (r *RolePlaybookProvisioner) Initialize(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	return r.runWithTags(ctx, host, config, []string{"init"})
}

// Cleanup runs the role with the cleanup tag. Each role's tasks/cleanup.yml
// uses the correct unit/compose names for that service; this replaces the
// old generic `frameworks-<service>` systemd guess in BaseProvisioner.
func (r *RolePlaybookProvisioner) Cleanup(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	return r.runWithTags(ctx, host, config, []string{"cleanup"})
}

// Stop preserves the installed service definitions so Restart can start them again.
func (r *RolePlaybookProvisioner) Stop(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	return r.runWithTags(ctx, host, config, []string{"stop"})
}

// ApplySeeds runs the role with the seed tag. Seed items (database + SQL
// content) are supplied via config.Metadata and forwarded into role vars by
// the service-specific VarsBuilder. Only services whose role ships a
// tasks/seed.yml respond meaningfully; others are a no-op.
func (r *RolePlaybookProvisioner) ApplySeeds(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	return r.runWithTags(ctx, host, config, []string{"seed"})
}

// ApplySchemas runs the role with the schema tag. Schema items (database +
// SQL content) are supplied via config.Metadata and applied before service
// bootstrap or seed data depends on the tables existing.
func (r *RolePlaybookProvisioner) ApplySchemas(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	return r.runWithTags(ctx, host, config, []string{"schema"})
}

// ApplyMigrations runs the role with the migrate tag. When dryRun is true, the role reads the migration ledger and
// reports pending files under --check --diff without sending migration SQL to the database.
func (r *RolePlaybookProvisioner) ApplyMigrations(ctx context.Context, host inventory.Host, config ServiceConfig, dryRun bool) error {
	return r.runWithOptions(ctx, host, config, roleRunOptions{
		Tags:  []string{"migrate"},
		Check: dryRun,
		Diff:  true,
	})
}

// CheckDiff runs the role's provision tags (install/configure/service) with
// --check --diff so the operator sees exactly which files, packages, and
// unit changes Ansible would apply without touching the host. No state
// mutation. Powers `cluster provision --dry-run` and `cluster upgrade
// --dry-run`.
func (r *RolePlaybookProvisioner) CheckDiff(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	render, err := r.Render(ctx, host, config)
	if err != nil {
		return err
	}
	return render.CheckDiff(ctx)
}

// WouldChange runs selected tags in Ansible check mode and parses the recap.
// A false result means the role reported changed=0 and the live step can be
// skipped without suppressing required restarts or init changes.
func (r *RolePlaybookProvisioner) WouldChange(ctx context.Context, host inventory.Host, config ServiceConfig, tags []string) (bool, error) {
	inspection, err := r.InspectChanges(ctx, host, config, tags)
	return inspection.Changed, err
}

// InspectChanges runs the same check-mode plan as WouldChange and preserves
// the names of tasks that reported changes for operator-facing diagnostics.
func (r *RolePlaybookProvisioner) InspectChanges(ctx context.Context, host inventory.Host, config ServiceConfig, tags []string) (ChangeInspection, error) {
	render, err := r.Render(ctx, host, config)
	if err != nil {
		return ChangeInspection{Changed: true}, err
	}
	return render.InspectChanges(ctx, tags)
}

// Restart runs the role's restart tag, which knows the correct unit or
// compose names for the managed service(s). Used by `cluster restart` so
// operators don't have to guess frameworks-<service> vs postgresql vs
// yb-master+yb-tserver.
func (r *RolePlaybookProvisioner) Restart(ctx context.Context, host inventory.Host, config ServiceConfig) error {
	return r.runWithTags(ctx, host, config, []string{"restart"})
}

type roleRunOptions struct {
	Tags     []string
	Check    bool
	Diff     bool
	Outputer goansible_result.ResultsOutputer
}

func (r *RolePlaybookProvisioner) runWithTags(ctx context.Context, host inventory.Host, config ServiceConfig, tags []string) error {
	return r.runWithOptions(ctx, host, config, roleRunOptions{Tags: tags})
}

func (r *RolePlaybookProvisioner) runWithOptions(ctx context.Context, host inventory.Host, config ServiceConfig, opts roleRunOptions) error {
	playbookRel, vars, err := r.render(ctx, host, config)
	if err != nil {
		return err
	}
	return r.runRendered(ctx, host, playbookRel, vars, opts)
}

// render selects the playbook and builds the role variables for config.
func (r *RolePlaybookProvisioner) render(ctx context.Context, host inventory.Host, config ServiceConfig) (string, map[string]any, error) {
	vars, err := r.Builder(ctx, host, config, r.helpers())
	if err != nil {
		return "", nil, fmt.Errorf("%s: build role vars: %w", r.RoleName, err)
	}
	playbookRel := r.PlaybookRel
	if r.PlaybookSelector != nil {
		playbookRel = r.PlaybookSelector(config)
	}
	if playbookRel == "" {
		return "", nil, fmt.Errorf("%s: no playbook selected for mode %q", r.RoleName, config.Mode)
	}
	return playbookRel, vars, nil
}

// runRendered runs playbookRel against host with vars as its extra-vars.
func (r *RolePlaybookProvisioner) runRendered(ctx context.Context, host inventory.Host, playbookRel string, vars map[string]any, opts roleRunOptions) error {
	// Preflight: resolve requirements.yml into the user-level cache. No-op
	// when the sha256 matches the last install's sentinel.
	cache, err := r.Ensurer.Ensure(ctx)
	if err != nil {
		return fmt.Errorf("%s: ensure ansible collections + roles: %w", r.RoleName, err)
	}

	groupName := r.GetName()

	host.Cluster = firstNonEmpty(host.Cluster, groupName)

	invDir, err := os.MkdirTemp("", fmt.Sprintf("frameworks-%s-*", groupName))
	if err != nil {
		return fmt.Errorf("%s: mkdtemp: %w", r.RoleName, err)
	}
	defer os.RemoveAll(invDir)

	renderer := &ansiblerun.InventoryRenderer{}
	invPath, err := renderer.Render(invDir, ansiblerun.Inventory{
		Hosts: []ansiblerun.Host{
			{
				Name:       host.Name,
				Address:    hostAddressFor(host),
				User:       host.User,
				PrivateKey: r.sshPool.DefaultKeyPath(),
			},
		},
	})
	if err != nil {
		return fmt.Errorf("%s: render inventory: %w", r.RoleName, err)
	}

	envVars := map[string]string{
		"ANSIBLE_COLLECTIONS_PATH": ansibleCollectionsPath(r.AnsibleRoot, cache.CollectionsPath),
		"ANSIBLE_ROLES_PATH":       cache.RolesPath,
	}
	for _, k := range []string{"SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "HOME", "USER", "PATH"} {
		if v := os.Getenv(k); v != "" {
			envVars[k] = v
		}
	}

	if !opts.Check && !slices.Equal(opts.Tags, []string{"validate"}) {
		// Recorded before the run: a play that fails midway has changed the host too.
		RecordMutation(host.Name, r.GetName())
	}
	return r.Executor.Execute(ctx, ansiblerun.ExecuteOptions{
		Playbook:   filepath.Join(r.AnsibleRoot, playbookRel),
		Inventory:  invPath,
		ExtraVars:  vars,
		Tags:       opts.Tags,
		Check:      opts.Check,
		Diff:       opts.Diff,
		Verbose:    0,
		PrivateKey: r.sshPool.DefaultKeyPath(),
		User:       host.User,
		Become:     true,
		WorkDir:    r.AnsibleRoot,
		EnvVars:    envVars,
		Outputer:   opts.Outputer,
	})
}

func ansibleCollectionsPath(ansibleRoot, cacheCollectionsPath string) string {
	localCollectionsPath := filepath.Join(ansibleRoot, "collections")
	if cacheCollectionsPath == "" || cacheCollectionsPath == localCollectionsPath {
		return localCollectionsPath
	}
	return localCollectionsPath + string(os.PathListSeparator) + cacheCollectionsPath
}

func (r *RolePlaybookProvisioner) helpers() RoleBuildHelpers {
	return RoleBuildHelpers{
		SSHPool:        r.sshPool,
		DetectRemoteOS: r.DetectRemoteArch,
		DetectDistro:   r.DetectDistroFamily,
		ResolveArtifact: func(name, arch, channel string, metadata map[string]any) (ResolvedArtifact, error) {
			return resolveReleaseArtifactFromChannel(name, arch, channel, metadata)
		},
	}
}

// hostAddressFor returns the address to reach the host on for SSH / bootstrap.
// Always ExternalIP (falling back to the hostname for local dev). This is
// distinct from meshAddressFor, which returns peer/advertised addresses.
func hostAddressFor(h inventory.Host) string {
	if h.ExternalIP != "" {
		return h.ExternalIP
	}
	return h.Name
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
