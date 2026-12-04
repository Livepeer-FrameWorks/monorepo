package provisioner

import (
	"context"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
)

// Provisioner handles detection, provisioning, validation, and initialization of a service
type Provisioner interface {
	// Detect checks if service exists and returns current state
	Detect(ctx context.Context, host inventory.Host) (*detect.ServiceState, error)

	// Provision installs/configures/starts AND validates the service (idempotent).
	Provision(ctx context.Context, host inventory.Host, config ServiceConfig) error

	// Deploy installs/configures/starts WITHOUT the validate phase, so a caller (cluster upgrade) can own validation
	// — and the rollback it drives — separately. Provision is Deploy + validate; a readiness failure inside Provision
	// would return before the orchestrator's rollback block, so upgrade uses Deploy then validates explicitly.
	Deploy(ctx context.Context, host inventory.Host, config ServiceConfig) error

	// Validate checks if service is healthy and reachable
	Validate(ctx context.Context, host inventory.Host, config ServiceConfig) error

	// Initialize creates data/schemas/topics (idempotent)
	Initialize(ctx context.Context, host inventory.Host, config ServiceConfig) error

	// Cleanup removes a service's deployment definitions for provisioning rollback,
	// while preserving its data. Use Stopper for a temporary maintenance stop.
	// Returns nil if cleanup not supported or not needed.
	Cleanup(ctx context.Context, host inventory.Host, config ServiceConfig) error

	// GetName returns the provisioner name
	GetName() string
}

// ConfigDetector is implemented by provisioners whose detection needs the
// rendered ServiceConfig. Instance-scoped roles use this to avoid treating an
// unrelated unit on the same host as the service being changed.
type ConfigDetector interface {
	DetectWithConfig(ctx context.Context, host inventory.Host, config ServiceConfig) (*detect.ServiceState, error)
}

// DetectWithConfig runs a config-aware detector when available, otherwise it
// falls back to the legacy config-free Provisioner detector.
func DetectWithConfig(ctx context.Context, p Provisioner, host inventory.Host, config ServiceConfig) (*detect.ServiceState, error) {
	if detector, ok := p.(ConfigDetector); ok {
		return detector.DetectWithConfig(ctx, host, config)
	}
	return p.Detect(ctx, host)
}

// ServiceConfig holds service-specific configuration
type ServiceConfig struct {
	Mode       string            // "docker" or "native"
	Version    string            // Service version
	Image      string            // Docker image (optional override)
	BinaryURL  string            // Native binary URL (optional override)
	DeployName string            // Container/service name (optional override)
	Port       int               // Primary port
	Ports      []int             // Additional ports
	EnvFile    string            // Path to env file
	EnvVars    map[string]string // Merged env vars to write to the service env file
	DependsOn  []string          // Service dependencies
	Metadata   map[string]any    // Service-specific config
	Force      bool              // Force re-provision even if exists
	DeferStart bool              // Deploy but don't start (missing required config)
	// ProbeInstalled makes the rollout gate probe the binary already on the
	// host instead of the artifact this config resolves. Commands that
	// restart without deploying (cluster restart --validate) set it, with
	// InstalledVersion from host detection. An empty or non-release
	// InstalledVersion gates on liveness.
	ProbeInstalled   bool
	InstalledVersion string
}

// ProvisionContext holds context for provisioning operations
type ProvisionContext struct {
	Host    inventory.Host
	Config  ServiceConfig
	SSHPool *ssh.Pool
	DryRun  bool
	Verbose bool
	Force   bool // Force re-provision even if exists
}

// ProvisionResult holds the result of a provisioning operation
type ProvisionResult struct {
	Provisioner string
	Host        string
	Success     bool
	Skipped     bool // Skipped because already provisioned
	Changed     bool // Changes were made
	Error       error
	Message     string
	Logs        []string
}

// InitializeResult holds the result of an initialization operation
type InitializeResult struct {
	Provisioner  string
	Host         string
	Success      bool
	Skipped      bool
	Error        error
	Message      string
	ItemsCreated []string // Databases, topics, tables created
}

// Seeder is the optional capability a Provisioner implements when it can
// apply out-of-band SQL seeds to the service it manages. The cluster seed
// command type-asserts to this. Seed payloads (database + SQL) travel via
// ServiceConfig.Metadata — the role's VarsBuilder forwards them into role
// variables the tasks/seed.yml path consumes.
type Seeder interface {
	ApplySeeds(ctx context.Context, host inventory.Host, config ServiceConfig) error
}

// SchemaApplier is the optional capability a Provisioner implements when it
// can apply embedded baseline database schemas before services start using
// those databases.
type SchemaApplier interface {
	ApplySchemas(ctx context.Context, host inventory.Host, config ServiceConfig) error
}

// Migrator is the optional capability a Provisioner implements when it can
// apply versioned SQL migrations. The cluster migrate command type-asserts
// to this. When dryRun is true, the underlying Ansible invocation runs in
// --check --diff mode so pending migrations are reported without applying.
type Migrator interface {
	ApplyMigrations(ctx context.Context, host inventory.Host, config ServiceConfig, dryRun bool) error
}

// CheckDiffer is the optional capability a Provisioner implements when it
// can report the would-change set for a host via ansible-playbook
// --check --diff. cluster provision --dry-run and cluster upgrade
// --dry-run type-assert to this.
type CheckDiffer interface {
	CheckDiff(ctx context.Context, host inventory.Host, config ServiceConfig) error
}

// ChangePlanner is the live-provision preflight capability. It runs the
// selected role tags in check mode and returns true only when Ansible reports
// that managed state would change.
type ChangePlanner interface {
	WouldChange(ctx context.Context, host inventory.Host, config ServiceConfig, tags []string) (bool, error)
}

// ChangeInspection is the authoritative Ansible check-mode result plus the
// role task names that reported changes. Task names provide operator-facing
// evidence when no file fingerprint can describe the affected state.
type ChangeInspection struct {
	Changed bool
	Tasks   []string
}

// ChangeInspector exposes the detailed form of ChangePlanner for commands
// that need to explain a change instead of making only a yes/no decision.
type ChangeInspector interface {
	InspectChanges(ctx context.Context, host inventory.Host, config ServiceConfig, tags []string) (ChangeInspection, error)
}

// HealthProber is the optional capability a Provisioner implements when Go can
// ask a running service whether it is ready, without a playbook. asked is
// false when the provisioner has no such probe for config; err is the probe
// not passing. Commands use it on a service their precheck found converged,
// where the role's validate play would only re-read unchanged state.
type HealthProber interface {
	ProbeHealth(ctx context.Context, host inventory.Host, config ServiceConfig) (asked bool, err error)
}

// Restarter is the optional capability a Provisioner implements when it can
// cleanly restart its managed service(s) via Ansible. cluster restart
// type-asserts to this so services with non-standard unit names
// (clickhouse-server, postgresql, yb-master + yb-tserver) are handled by
// their role's tasks/restart.yml instead of a Go-side unit-name guess.
type Restarter interface {
	Restart(ctx context.Context, host inventory.Host, config ServiceConfig) error
}

// Stopper stops managed services without removing their units or containers.
type Stopper interface {
	Stop(ctx context.Context, host inventory.Host, config ServiceConfig) error
}

// Fingerprinter is the optional capability a Provisioner implements when it
// can produce typed file-hash evidence for a host. The Ansible ChangePlanner
// remains authoritative for whether managed state differs; fingerprints let
// `cluster diff` identify binary, env, unit, and certificate changes precisely.
type Fingerprinter interface {
	Fingerprint(ctx context.Context, host inventory.Host, config ServiceConfig) (*detect.Fingerprint, error)
}
