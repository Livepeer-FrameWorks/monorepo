package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"frameworks/cli/internal/runtimeassets"
	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// RolloutReadinessTimeout bounds how long a rollout gate waits for a deployed service to report ready: the native and
// Compose validate steps, the upgrade command's health wait, and the orchestrator's rolling-apply gate. /ready stays 503
// until every background gRPC listener serves, which includes waiting up to two minutes for TLS files, and until the
// service's dependency checks pass.
const RolloutReadinessTimeout = 150 * time.Second

// ServiceRoleConfig customizes the generic service-role provisioner for a
// specific service. All fields are optional aside from ServiceName.
type ServiceRoleConfig struct {
	// ServiceName is the manifest key / unit suffix / systemd name piece.
	ServiceName string

	// DefaultPort is used when the manifest does not supply one.
	DefaultPort int

	// HealthPath is the rollout gate's probe path when ReadinessPathFor is nil.
	// It defaults to "/health" when empty.
	HealthPath string

	// ReadinessPathFor, when set, chooses the rollout gate's probe path from
	// the release version being deployed (servicedefs.Service.ReadinessPathFor),
	// so an upgrade gates the new binary on /ready while a rollback to a release
	// without /ready gates on /health.
	ReadinessPathFor func(version string) string

	// ContainerPort is the port the container listens on in docker mode.
	// DefaultPort remains the host-facing port published by Docker.
	ContainerPort int

	// DefaultImage is used when the manifest supplies neither Image nor a
	// gitops release-manifest entry.
	DefaultImage string

	// RuntimePackages are installed before native services start. Debian and
	// Pacman variants cover distro-specific package names for the same sonames.
	RuntimePackages       []string
	DebianRuntimePackages []string
	PacmanRuntimePackages []string

	// StateDirs are writable data directories required by native services.
	StateDirs []string

	// Args are appended to ExecStart for native services.
	Args []string

	// DataMigrations means the service binary dispatches pkg/datamigrate's
	// data-migrations command surface. The provisioner installs the host marker
	// the cluster CLI checks before invoking that command.
	DataMigrations bool
}

// NewServiceRoleProvisioner returns a Provisioner that picks compose_stack
// (docker mode) or go_service (native mode) based on ServiceConfig.Mode and
// builds role vars in Go. Replaces FlexibleProvisioner for generic FrameWorks
// microservices.
func NewServiceRoleProvisioner(cfg ServiceRoleConfig, pool *ssh.Pool) (Provisioner, error) {
	if cfg.ServiceName == "" {
		return nil, fmt.Errorf("ServiceRoleConfig.ServiceName required")
	}
	if cfg.HealthPath == "" {
		cfg.HealthPath = "/health"
	}
	root, err := FindAnsibleRoot()
	if err != nil {
		return nil, fmt.Errorf("%s: locate ansible root: %w", cfg.ServiceName, err)
	}
	exec, err := ansiblerun.NewExecutor()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.ServiceName, err)
	}
	return &RolePlaybookProvisioner{
		BaseProvisioner:  NewBaseProvisioner(cfg.ServiceName, pool),
		RoleName:         "frameworks.infra.service:" + cfg.ServiceName,
		Builder:          serviceVarsBuilderFor(cfg),
		Detector:         serviceRoleDetect(cfg.ServiceName),
		Fingerprinter:    serviceRoleFingerprint(cfg),
		InspectionVars:   serviceInspectionVars,
		PlaybookSelector: serviceRolePlaybookSelector,
		AnsibleRoot:      root,
		Executor:         exec,
		Ensurer: &ansiblerun.CollectionEnsurer{
			RequirementsFile: filepath.Join(root, "requirements.yml"),
		},
	}, nil
}

// readinessPath is the rollout gate's probe path for a binary of the given release version.
func (cfg ServiceRoleConfig) readinessPath(version string) string {
	if cfg.ReadinessPathFor != nil {
		if path := cfg.ReadinessPathFor(version); path != "" {
			return path
		}
	}
	return cfg.HealthPath
}

// gateReadinessPath is the rollout gate's probe path for config: the release
// detected on the host when config.ProbeInstalled is set, otherwise the
// release being deployed.
func (cfg ServiceRoleConfig) gateReadinessPath(config ServiceConfig, deployedVersion string) string {
	if config.ProbeInstalled {
		return cfg.readinessPath(config.InstalledVersion)
	}
	return cfg.readinessPath(deployedVersion)
}

// serviceRolePlaybookSelector picks between compose_stack.yml and
// go_service.yml based on the manifest entry's Mode. An unsupported mode
// surfaces at runtime via the executor's required-playbook check.
func serviceRolePlaybookSelector(config ServiceConfig) string {
	switch config.Mode {
	case "docker":
		return "playbooks/compose_stack.yml"
	case "native":
		return "playbooks/go_service.yml"
	default:
		return ""
	}
}

func serviceVarsBuilderFor(cfg ServiceRoleConfig) RoleVarsBuilder {
	return func(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (map[string]any, error) {
		if metaBool(config.Metadata, "_cleanup_only", false) {
			return serviceCleanupVars(cfg, config)
		}
		switch config.Mode {
		case "docker":
			return serviceComposeVars(ctx, cfg, host, config, helpers)
		case "native":
			return serviceNativeVars(ctx, cfg, host, config, helpers)
		default:
			return nil, fmt.Errorf("%s: unsupported mode %q (want docker|native)", cfg.ServiceName, config.Mode)
		}
	}
}

func serviceCleanupVars(cfg ServiceRoleConfig, config ServiceConfig) (map[string]any, error) {
	switch config.Mode {
	case "docker":
		return map[string]any{
			"compose_stack_name":        cfg.ServiceName,
			"compose_stack_project_dir": "/opt/frameworks/" + cfg.ServiceName,
		}, nil
	case "native":
		return map[string]any{
			"go_service_name": cfg.ServiceName,
		}, nil
	default:
		return nil, fmt.Errorf("%s: unsupported mode %q (want docker|native)", cfg.ServiceName, config.Mode)
	}
}

func serviceComposeVars(_ context.Context, cfg ServiceRoleConfig, host inventory.Host, config ServiceConfig, _ RoleBuildHelpers) (map[string]any, error) {
	port := config.Port
	if port == 0 {
		port = cfg.DefaultPort
	}
	containerPort := metaIntOr(config.Metadata, "container_port", cfg.ContainerPort)
	if containerPort == 0 {
		containerPort = port
	}
	// The Compose rollout gate (compose_stack validate.yml) waits on the readiness path of the release being deployed,
	// which is the restored release during an automatic rollback, or of the release installed on the host for a
	// restart (gateReadinessPath). It is not metadata-overridable, so nothing can silently downgrade a /ready gate to
	// plain liveness.
	healthPath := cfg.gateReadinessPath(config, firstNonEmpty(config.Version, metaString(config.Metadata, "version")))
	image, err := resolveGenericImage(cfg, config)
	if err != nil {
		return nil, err
	}
	envMap := buildServiceEnvMap(config)
	composeFiles := map[string]string{}
	composeVolumes := []string{}
	composeStateDirs := []map[string]string{}
	composeExtraHosts := []string{}
	if cfg.ServiceName == "skipper" {
		composeFiles, composeVolumes, err = skipperComposeSourceFiles(envMap)
		if err != nil {
			return nil, err
		}
	}
	if cfg.ServiceName == "metabase" {
		if err = applyMetabaseComposeDefaults(envMap, host); err != nil {
			return nil, err
		}
		composeFiles[metabaseLog4j2File] = metabaseLog4j2Config
		composeVolumes = append(composeVolumes, "/var/lib/frameworks/metabase:/metabase-data", "./"+metabaseLog4j2File+":"+metabaseLog4j2MountPath+":ro")
		composeStateDirs = append(composeStateDirs, map[string]string{
			"path":  "/var/lib/frameworks/metabase",
			"owner": "2000",
			"group": "2000",
			"mode":  "0750",
		})
		if metabaseUsesDockerHostGateway(envMap) {
			composeExtraHosts = append(composeExtraHosts, "host.docker.internal:host-gateway")
		}
	}
	if cfg.ServiceName == "grafana" {
		composeVolumes = append(composeVolumes, "/var/lib/frameworks/grafana:/var/lib/grafana")
		composeStateDirs = append(composeStateDirs, map[string]string{
			"path":  "/var/lib/frameworks/grafana",
			"owner": "472",
			"group": "0",
			"mode":  "0750",
		})
	}
	composeSecretFiles := map[string]string{}
	var loopbackPorts []map[string]any
	if cfg.ServiceName == "livepeer-gateway" || cfg.ServiceName == "livepeer-signer" {
		livepeer, livepeerErr := applyLivepeerComposeEnv(cfg.ServiceName, envMap, cfg.StateDirs)
		if livepeerErr != nil {
			return nil, livepeerErr
		}
		composeVolumes = append(composeVolumes, livepeer.volumes...)
		composeStateDirs = append(composeStateDirs, livepeer.stateDirs...)
		composeSecretFiles = livepeer.secretFiles
		loopbackPorts = livepeer.loopbackPorts
		if httpPort := livepeerHTTPPort(envMap); httpPort > 0 {
			containerPort = httpPort
		}
	}
	processEnv := scopeProcessEnv(cfg.ServiceName, envMap)
	// The container binds every interface of its own network namespace; the
	// published ports decide which host addresses reach it.
	delete(processEnv, BindAddrsEnv)
	ports, bindOverrides, err := composePublishedPorts(cfg.ServiceName, host, port, containerPort, processEnv)
	if err != nil {
		return nil, err
	}
	ports = append(ports, loopbackPorts...)
	maps.Copy(processEnv, bindOverrides)
	pkiVolumes, pki := composeInternalPKI(processEnv, config.Metadata)
	composeVolumes = append(composeVolumes, pkiVolumes...)
	envAny := make(map[string]any, len(processEnv))
	for k, v := range processEnv {
		envAny[k] = v
	}
	return map[string]any{
		"compose_stack_name":        cfg.ServiceName,
		"compose_stack_project_dir": "/opt/frameworks/" + cfg.ServiceName,
		"compose_stack_wait":        false,
		"compose_stack_registry_auth": composeRegistryAuthFromEnv(
			config.EnvVars,
			image,
		),
		"compose_stack_require_registry_auth": composeRegistryAuthRequired(image),
		"compose_stack_files":                 composeStackFiles(composeFiles),
		"compose_stack_secret_files":          composeStackFiles(composeSecretFiles),
		"compose_stack_service": map[string]any{
			"image":          image,
			"port":           port,
			"container_port": containerPort,
			"ports":          ports,
			"health_path":    healthPath,
			"volumes":        composeVolumes,
			"extra_hosts":    composeExtraHosts,
		},
		"compose_stack_pki":                    pki,
		"compose_stack_env":                    envAny,
		"compose_stack_state_dirs":             composeStateDirs,
		"compose_stack_data_migrations_marker": dataMigrationsMarker(cfg, config),
		"compose_stack_validate_timeout":       int(RolloutReadinessTimeout.Seconds()),
	}, nil
}

func applyMetabaseComposeDefaults(env map[string]string, host inventory.Host) error {
	if env["MB_DB_TYPE"] == "" {
		env["MB_DB_TYPE"] = "postgres"
	}
	if env["MB_DB_HOST"] == "" {
		dbHost, err := dockerHostAddr(firstNonEmpty(env["DATABASE_HOST"], "127.0.0.1"), host)
		if err != nil {
			return fmt.Errorf("metabase Postgres: %w", err)
		}
		env["MB_DB_HOST"] = dbHost
	}
	if env["MB_DB_PORT"] == "" {
		env["MB_DB_PORT"] = firstNonEmpty(env["DATABASE_PORT"], "5432")
	}
	if env["MB_DB_DBNAME"] == "" {
		env["MB_DB_DBNAME"] = firstNonEmpty(env["DATABASE_NAME"], "metabase")
	}
	if env["MB_DB_USER"] == "" {
		env["MB_DB_USER"] = firstNonEmpty(env["DATABASE_USER"], "metabase")
	}
	if env["MB_DB_PASS"] == "" {
		env["MB_DB_PASS"] = env["DATABASE_PASSWORD"]
	}
	logConfig := "-Dlog4j.configurationFile=file:" + metabaseLog4j2MountPath
	if !strings.Contains(env["JAVA_OPTS"], logConfig) {
		env["JAVA_OPTS"] = strings.TrimSpace(env["JAVA_OPTS"] + " " + logConfig)
	}
	return nil
}

const (
	metabaseLog4j2File      = "metabase/log4j2.xml"
	metabaseLog4j2MountPath = "/etc/metabase/log4j2.xml"
)

// metabaseLog4j2Config replaces the image's bundled log4j2.xml, which runs the
// request middleware, query processor, plugin and metabot loggers at DEBUG and
// so logs every API request. Every Metabase logger here is at INFO.
const metabaseLog4j2Config = `<?xml version="1.0" encoding="UTF-8"?>
<Configuration>
  <Appenders>
    <Console name="STDOUT" target="SYSTEM_OUT" follow="true">
      <PatternLayout pattern="%date %level %logger{2} :: %message %notEmpty{%X}%n%throwable">
        <replace regex=":basic-auth \\[.*\\]" replacement=":basic-auth [redacted]"/>
      </PatternLayout>
    </Console>
  </Appenders>
  <Loggers>
    <Logger name="com.mchange" level="ERROR"/>
    <Logger name="liquibase" level="INFO"/>
    <Logger name="metabase" level="INFO"/>
    <Logger name="metabase-enterprise" level="INFO"/>
    <Logger name="org.quartz" level="INFO"/>
    <Root level="WARN">
      <AppenderRef ref="STDOUT"/>
    </Root>
  </Loggers>
</Configuration>
`

func metabaseUsesDockerHostGateway(env map[string]string) bool {
	return env["MB_DB_HOST"] == "host.docker.internal" || strings.HasPrefix(env["MB_DB_HOST"], "host.docker.internal:")
}

func composeRegistryAuthFromEnv(env map[string]string, image string) map[string]any {
	if env == nil {
		env = map[string]string{}
	}

	registry := firstNonEmpty(
		registryEnv(env, "DOCKER_REGISTRY"),
		registryEnv(env, "CONTAINER_REGISTRY"),
		registryEnv(env, "REGISTRY_URL"),
		registryEnv(env, "REGISTRY_HOST"),
	)
	if registry == "" && strings.HasPrefix(image, "ghcr.io/") {
		registry = "ghcr.io"
	}

	username := firstNonEmpty(
		registryEnv(env, "DOCKER_USERNAME"),
		registryEnv(env, "DOCKER_USER"),
		registryEnv(env, "REGISTRY_USERNAME"),
		registryEnv(env, "REGISTRY_USER"),
		registryEnv(env, "GHCR_USERNAME"),
		registryEnv(env, "GHCR_USER"),
		registryEnv(env, "GHCR_OWNER"),
		registryEnv(env, "GITHUB_ACTOR"),
		registryEnv(env, "GITHUB_USERNAME"),
		registryEnv(env, "GITHUB_USER"),
	)
	password := firstNonEmpty(
		registryEnv(env, "DOCKER_PASSWORD"),
		registryEnv(env, "DOCKER_TOKEN"),
		registryEnv(env, "REGISTRY_PASSWORD"),
		registryEnv(env, "REGISTRY_TOKEN"),
		registryEnv(env, "GHCR_TOKEN"),
		registryEnv(env, "GHCR_PAT"),
		registryEnv(env, "CR_PAT"),
		registryEnv(env, "GITHUB_TOKEN"),
		registryEnv(env, "GITHUB_PAT"),
		registryEnv(env, "GITHUB_PACKAGES_TOKEN"),
		registryEnv(env, "PACKAGE_REGISTRY_TOKEN"),
		registryEnv(env, "CONTAINER_REGISTRY_TOKEN"),
		registryEnv(env, "REGISTRY_PAT"),
	)

	if username == "" || password == "" {
		return map[string]any{}
	}

	auth := map[string]any{
		"username": username,
		"password": password,
	}
	if registry != "" {
		auth["registry_url"] = registry
	}
	return auth
}

func registryEnv(env map[string]string, key string) string {
	if v := env[key]; v != "" {
		return v
	}
	return os.Getenv(key)
}

func composeRegistryAuthRequired(image string) bool {
	return strings.HasPrefix(image, "ghcr.io/livepeer-frameworks/")
}

func serviceNativeVars(ctx context.Context, cfg ServiceRoleConfig, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (map[string]any, error) {
	url, checksum, binaryName, artifactVersion, err := resolveGenericBinary(ctx, cfg.ServiceName, host, config, helpers)
	if err != nil {
		return nil, err
	}
	port := config.Port
	if port == 0 {
		port = cfg.DefaultPort
	}
	envMap := buildServiceEnvMap(config)
	if ReadsBindAddrs(cfg.ServiceName) && strings.TrimSpace(envMap[BindAddrsEnv]) == "" {
		envMap[BindAddrsEnv] = strings.Join(loopbackAndMeshAddrs(host), ",")
	}
	if cfg.ServiceName == "livepeer-gateway" || cfg.ServiceName == "livepeer-signer" {
		applyLivepeerNativeEnvDefaults(cfg.ServiceName, envMap, cfg.StateDirs)
	}
	files := []map[string]string{}
	livepeerKeystorePath := ""
	livepeerKeystoreDir := ""
	if cfg.ServiceName == "livepeer-gateway" || cfg.ServiceName == "livepeer-signer" {
		var err error
		files, livepeerKeystorePath, livepeerKeystoreDir, err = livepeerNativeFiles(envMap, cfg.StateDirs)
		if err != nil {
			return nil, err
		}
		applyLivepeerNativeSecretEnv(envMap)
	}
	if cfg.ServiceName == "skipper" {
		skipperFiles, err := skipperNativeSourceFiles(envMap)
		if err != nil {
			return nil, err
		}
		files = append(files, skipperFiles...)
	}
	processEnv := scopeProcessEnv(cfg.ServiceName, envMap)
	envAny := make(map[string]any, len(processEnv))
	for k, v := range processEnv {
		envAny[k] = v
	}
	args := cfg.Args
	if cfg.ServiceName == "livepeer-gateway" || cfg.ServiceName == "livepeer-signer" {
		args = livepeerNativeArgs(cfg.ServiceName, envMap, cfg.StateDirs)
	}
	validateTimeout := int(RolloutReadinessTimeout.Seconds())
	if cfg.ServiceName == "livepeer-gateway" {
		validateTimeout = 300
	}
	serviceVersion := firstNonEmpty(artifactVersion, config.Version, metaString(config.Metadata, "version"))
	// Readiness probe for the native rollout gate (go_service validate.yml): the readiness path of the release being
	// deployed, which is the restored release during an automatic rollback (servicedefs.ReadinessPathFor), or of the
	// release installed on the host for a restart (gateReadinessPath). It is
	// deliberately NOT overridable by request metadata: a stale or accidental value must never downgrade a /ready gate
	// to plain liveness and let a broken instance deploy green. The protocol decides HOW validate.yml probes: "http" ⇒
	// GET the path and require 200; anything else ⇒ the TCP listener check. This aligns the native gate with the
	// Compose gate and the orchestrator's HTTPReady.
	readinessPath := cfg.gateReadinessPath(config, serviceVersion)
	readinessProtocol := ""
	if def, ok := servicedefs.Lookup(cfg.ServiceName); ok {
		readinessProtocol = def.HealthProtocol
	}
	vars := map[string]any{
		"go_service_name":                             cfg.ServiceName,
		"go_service_artifact_url":                     url,
		"go_service_artifact_checksum":                checksum,
		"go_service_version":                          serviceVersion,
		"go_service_port":                             port,
		"go_service_health_path":                      readinessPath,
		"go_service_health_protocol":                  readinessProtocol,
		"go_service_validate_timeout":                 validateTimeout,
		"go_service_env":                              envAny,
		"go_service_args":                             nonNilStringSlice(args),
		"go_service_files":                            files,
		"go_service_defer_start":                      config.DeferStart,
		"go_service_binary_name":                      binaryName,
		"go_service_runtime_packages":                 nonNilStringSlice(cfg.RuntimePackages),
		"go_service_debian_runtime_packages":          nonNilStringSlice(cfg.DebianRuntimePackages),
		"go_service_pacman_runtime_packages":          nonNilStringSlice(cfg.PacmanRuntimePackages),
		"go_service_state_dirs":                       nonNilStringSlice(cfg.StateDirs),
		"go_service_livepeer_expected_keystore_path":  livepeerKeystorePath,
		"go_service_livepeer_expected_keystore_dir":   livepeerKeystoreDir,
		"go_service_livepeer_expected_wallet_address": envMap["eth_acct_addr"],
		"go_service_data_migrations_marker":           dataMigrationsMarker(cfg, config),
		"go_service_supports_sighup_reload":           servicedefs.SupportsSIGHUPReload(cfg.ServiceName),
		"go_service_sandbox":                          cfg.ServiceName == "livepeer-gateway" || cfg.ServiceName == "livepeer-signer",
		"go_service_memory_max":                       goServiceMemoryMax(cfg.ServiceName),
	}
	if probeHost := livepeerHTTPProbeHost(cfg.ServiceName, envMap); probeHost != "" {
		vars["go_service_health_host"] = probeHost
	}
	if ca := metaString(config.Metadata, "internal_ca_bundle_pem"); ca != "" {
		vars["go_service_internal_ca_bundle_pem"] = ca
	}
	if cert := metaString(config.Metadata, "internal_tls_cert_pem"); cert != "" {
		vars["go_service_internal_tls_cert_pem"] = cert
	}
	if key := metaString(config.Metadata, "internal_tls_key_pem"); key != "" {
		vars["go_service_internal_tls_key_pem"] = key
	}
	return vars, nil
}

// livepeerHTTPProbeHost is the address the rollout gate probes a go-livepeer
// service on: the host its http_addr binds, when that is one specific
// non-loopback address (a signer on its WireGuard address), so the probe does
// not dial a loopback where nothing listens. Empty keeps loopback.
func livepeerHTTPProbeHost(serviceName string, env map[string]string) string {
	if serviceName != "livepeer-gateway" && serviceName != "livepeer-signer" {
		return ""
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(env["http_addr"]))
	if err != nil {
		return ""
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return ""
	}
	return ip.String()
}

const (
	skipperSourceMountPath = "/etc/skipper"
	skipperSourceLocalPath = "skipper"
)

func skipperNativeSourceFiles(env map[string]string) ([]map[string]string, error) {
	files, err := readSkipperSourceFiles(func(rel, content string) map[string]string {
		return map[string]string{
			"path":    filepath.Join(skipperSourceMountPath, rel),
			"content": content,
			"mode":    "0644",
		}
	})
	if err != nil {
		return nil, err
	}
	if len(files) > 0 && env["SKIPPER_SITEMAPS_DIR"] == "" {
		env["SKIPPER_SITEMAPS_DIR"] = filepath.Join(skipperSourceMountPath, "sitemaps")
	}
	return files, nil
}

func skipperComposeSourceFiles(env map[string]string) (map[string]string, []string, error) {
	files, err := readSkipperSourceFiles(func(rel, content string) map[string]string {
		return map[string]string{
			"path":    filepath.Join(skipperSourceLocalPath, rel),
			"content": content,
		}
	})
	if err != nil {
		return nil, nil, err
	}
	out := make(map[string]string, len(files))
	for _, file := range files {
		out[file["path"]] = file["content"]
	}
	if len(out) == 0 {
		return out, nil, nil
	}
	if env["SKIPPER_SITEMAPS_DIR"] == "" {
		env["SKIPPER_SITEMAPS_DIR"] = filepath.Join(skipperSourceMountPath, "sitemaps")
	}
	return out, []string{"./" + skipperSourceLocalPath + ":" + skipperSourceMountPath + ":ro"}, nil
}

func readSkipperSourceFiles(mapFile func(rel, content string) map[string]string) ([]map[string]string, error) {
	sources, err := runtimeassets.ReadSkipperFiles()
	if err != nil {
		return nil, fmt.Errorf("skipper source files: %w", err)
	}
	files := make([]map[string]string, 0, len(sources))
	for _, src := range sources {
		files = append(files, mapFile(src.Path, string(src.Content)))
	}
	return files, nil
}

func dataMigrationsMarker(cfg ServiceRoleConfig, config ServiceConfig) string {
	if !cfg.DataMigrations && !metaBool(config.Metadata, "data_migrations", false) {
		return ""
	}
	runtimeName := firstNonEmpty(config.DeployName, cfg.ServiceName)
	return datamigrate.AdoptionMarkerPath(runtimeName)
}

func nonNilStringSlice(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func applyLivepeerNativeEnvDefaults(serviceName string, env map[string]string, stateDirs []string) {
	if len(stateDirs) == 0 || stateDirs[0] == "" {
		return
	}
	if env["LP_DATADIR"] == "" {
		env["LP_DATADIR"] = stateDirs[0]
	}
	if env["HOME"] == "" {
		env["HOME"] = stateDirs[0]
	}
	if serviceName == "livepeer-gateway" && env["FRAMEWORKS_TELEMETRY_SPOOL_DIR"] == "" {
		env["FRAMEWORKS_TELEMETRY_SPOOL_DIR"] = livepeerGatewayTelemetrySpoolDir(stateDirs[0])
	}
}

// livepeerGatewayTelemetrySpoolDir is the gateway's durable Decklog telemetry
// spool: a state directory the go_service role creates with the service
// user's ownership and the unit's sandbox can write, so undelivered
// observations survive restarts and upgrades.
func livepeerGatewayTelemetrySpoolDir(stateDir string) string {
	return stateDir + "/frameworks-telemetry"
}

func livepeerNativeFiles(env map[string]string, stateDirs []string) ([]map[string]string, string, string, error) {
	if len(stateDirs) == 0 || stateDirs[0] == "" {
		return nil, "", "", nil
	}

	stateDir := stateDirs[0]
	files := []map[string]string{}
	keystorePath := ""
	keystoreDir := ""
	if env["keystore_path"] == "" && env["LIVEPEER_ETH_KEYSTORE_B64"] != "" {
		content, err := base64.StdEncoding.DecodeString(env["LIVEPEER_ETH_KEYSTORE_B64"])
		if err != nil {
			return nil, "", "", fmt.Errorf("livepeer keystore: decode LIVEPEER_ETH_KEYSTORE_B64: %w", err)
		}
		path := filepath.Join(stateDir, "keystore", "key.json")
		env["keystore_path"] = path
		keystorePath = path
		keystoreDir = filepath.Dir(path)
		files = append(files, map[string]string{
			"path":    path,
			"content": string(content),
			"mode":    "0600",
		})
		delete(env, "LIVEPEER_ETH_KEYSTORE_B64")
	}
	if env["eth_password"] == "" && env["LIVEPEER_ETH_KEYSTORE_PASSWORD"] != "" {
		path := filepath.Join(stateDir, "eth-password")
		env["eth_password"] = path
		files = append(files, map[string]string{
			"path":    path,
			"content": env["LIVEPEER_ETH_KEYSTORE_PASSWORD"],
			"mode":    "0600",
		})
		delete(env, "LIVEPEER_ETH_KEYSTORE_PASSWORD")
	}
	return files, keystorePath, keystoreDir, nil
}

// livepeerNativeSecretFlags are go-livepeer flags whose values can carry
// credentials: RPC API keys, keystore passwords, auth headers, and URLs with
// userinfo or token query strings. go-livepeer parses flags with
// ff.WithEnvVarPrefix("LP"), so each one is read from LP_<flag name in upper
// case> in the 0600 EnvironmentFile and never appears in the unit file or argv.
var livepeerNativeSecretFlags = []struct {
	envKey string
	flag   string
}{
	{"eth_url", "ethUrl"},
	{"eth_password", "ethPassword"},
	{"remote_signer_url", "remoteSignerUrl"},
	{"remote_signer_headers", "remoteSignerHeaders"},
	{"remote_signer_webhook_url", "remoteSignerWebhookUrl"},
	{"remote_signer_webhook_headers", "remoteSignerWebhookHeaders"},
	{"auth_webhook_url", "authWebhookUrl"},
	{"auth_webhook_fallback_urls", "authWebhookFallbackUrls"},
	{"orch_webhook_url", "orchWebhookUrl"},
}

// applyLivepeerNativeSecretEnv sets LP_* env vars for the configured
// secret-bearing flags. go-livepeer ignores an empty env var, so empty
// settings are skipped like their argv counterparts.
func applyLivepeerNativeSecretEnv(env map[string]string) {
	for _, mapping := range livepeerNativeSecretFlags {
		value := env[mapping.envKey]
		if strings.TrimSpace(value) == "" {
			continue
		}
		env["LP_"+strings.ToUpper(mapping.flag)] = value
	}
}

func livepeerNativeArgs(serviceName string, env map[string]string, stateDirs []string) []string {
	args := []string{}
	switch serviceName {
	case "livepeer-gateway":
		args = append(args, "-gateway")
	case "livepeer-signer":
		args = append(args, "-remoteSigner")
	}

	if env["LP_DATADIR"] == "" && len(stateDirs) > 0 && stateDirs[0] != "" {
		args = append(args, "-dataDir="+stateDirs[0])
	} else if v := env["LP_DATADIR"]; v != "" {
		args = append(args, "-dataDir="+v)
	} else if v := firstNonEmpty(env["data_dir"], env["datadir"]); v != "" {
		args = append(args, "-dataDir="+v)
	}

	for _, mapping := range []struct {
		envKey string
		flag   string
	}{
		{"network", "network"},
		{"http_addr", "httpAddr"},
		{"http_ingest", "httpIngest"},
		{"cli_addr", "cliAddr"},
		{"trusted_proxy_cidrs", "trustedProxyCIDRs"},
		{"rtmp_addr", "rtmpAddr"},
		{"enable_cli_tx_routes", "enableCliTxRoutes"},
		{"max_total_ev", "maxTotalEV"},
		{"remote_signer_allow_no_auth", "remoteSignerAllowNoAuth"},
		{"gateway_host", "gatewayHost"},
		{"max_sessions", "maxSessions"},
		{"max_price_per_unit", "maxPricePerUnit"},
		{"pixels_per_unit", "pixelsPerUnit"},
		{"max_ticket_ev", "maxTicketEV"},
		{"deposit_multiplier", "depositMultiplier"},
		{"block_polling_interval", "blockPollingInterval"},
		{"monitor", "monitor"},
		{"eth_acct_addr", "ethAcctAddr"},
		{"remote_discovery", "remoteDiscovery"},
		{"keystore_path", "ethKeystorePath"},
	} {
		value, configured := env[mapping.envKey]
		// rtmp_addr deliberately supports an explicit empty value to disable
		// go-livepeer's listener. Other empty settings must not emit malformed
		// or misleading command-line flags.
		if !configured || (strings.TrimSpace(value) == "" && mapping.envKey != "rtmp_addr") {
			continue
		}
		args = append(args, "-"+mapping.flag+"="+value)
	}

	return args
}

// BindAddrsEnv is the variable through which a FrameWorks Go service receives
// the addresses its listeners bind (pkg/config ListenAddrs).
const BindAddrsEnv = "BIND_ADDRS"

// ReadsBindAddrs reports whether serviceName's process binds its listeners to
// BIND_ADDRS, as its typed configuration declares.
func ReadsBindAddrs(serviceName string) bool {
	keys, err := serviceSchemaEnvKeys(serviceName)
	if err != nil {
		return false
	}
	_, ok := keys[BindAddrsEnv]
	return ok
}

// loopbackAndMeshAddrs is where a service answers on a host: loopback for
// local callers (the native reverse proxy, vmagent, the rollout gate), and the
// WireGuard address for mesh peers (a docker-mode proxy on the same host, the
// peers' proxy backups, gRPC clients at <service>.internal, Quartermaster's
// health probes). The LAN and public interfaces stay closed, so no client
// bypasses the reverse proxy's TLS and client-IP headers. A host without a
// WireGuard address is a single-host cluster (validateProvisionMeshIdentity),
// where every caller is on loopback.
func loopbackAndMeshAddrs(host inventory.Host) []string {
	addrs := []string{"127.0.0.1"}
	if ip := strings.TrimSpace(host.WireguardIP); ip != "" {
		addrs = append(addrs, ip)
	}
	return addrs
}

// composePublishAddrs is where a Compose-deployed service publishes its
// listeners: loopback and the host's WireGuard address, in Compose ports
// syntax, which needs IPv6 addresses bracketed. Docker publishes a port on
// every interface unless it is given addresses, and its forwarding rules sit
// ahead of the host firewall, so a port published without one answers on the
// LAN and public interfaces and bypasses the reverse proxy's TLS and
// client-IP headers. Every caller of these listeners is on loopback (the
// host's native proxy, vmagent, the rollout gate) or the mesh (a docker-mode
// proxy, the peers' proxy backups, gRPC clients at <service>.internal,
// Quartermaster's health probes).
func composePublishAddrs(host inventory.Host) []string {
	addrs := loopbackAndMeshAddrs(host)
	for i, addr := range addrs {
		if ip := net.ParseIP(addr); ip != nil && ip.To4() == nil {
			addrs[i] = "[" + addr + "]"
		}
	}
	return addrs
}

// composeOnlyServices are deployed only as Compose stacks, by their own roles.
var composeOnlyServices = []string{"listmonk", "chatwoot"}

// LocalUpstreamOnLoopbackAndMesh reports whether serviceName, deployed in
// mode, answers a proxy on its own host only on loopback and the host's
// WireGuard address: every service deployed as a Compose stack
// (composePublishAddrs), and a native service that binds BIND_ADDRS. A
// docker-mode proxy cannot reach such an upstream through the Docker gateway.
func LocalUpstreamOnLoopbackAndMesh(serviceName, mode string) bool {
	if slices.Contains(composeOnlyServices, serviceName) {
		return true
	}
	if !isGenericServiceRole(serviceName) {
		return false
	}
	return mode == "" || mode == "docker" || ReadsBindAddrs(serviceName)
}

func buildServiceEnvMap(config ServiceConfig) map[string]string {
	out := map[string]string{}
	maps.Copy(out, config.EnvVars)
	if clusterID, ok := config.Metadata["cluster_id"].(string); ok && clusterID != "" {
		out["CLUSTER_ID"] = clusterID
	}
	if nodeID, ok := config.Metadata["node_id"].(string); ok && nodeID != "" {
		out["NODE_ID"] = nodeID
	}
	return out
}

func resolveGenericImage(cfg ServiceRoleConfig, config ServiceConfig) (string, error) {
	if config.Image != "" {
		return config.Image, nil
	}
	if cfg.DefaultImage != "" {
		return cfg.DefaultImage, nil
	}
	image, err := imageFromReleaseManifest(cfg.ServiceName, config.Version, config.Metadata)
	if err != nil {
		return "", fmt.Errorf("resolve %s image: %w", cfg.ServiceName, err)
	}
	return image, nil
}

func resolveGenericBinary(ctx context.Context, serviceName string, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (string, string, string, string, error) {
	if config.BinaryURL != "" {
		return config.BinaryURL, "", serviceName, firstNonEmpty(config.Version, metaString(config.Metadata, "version")), nil
	}
	channel, version := gitops.ResolveVersion(config.Version)
	manifest, err := fetchGitopsManifest(channel, version, config.Metadata)
	if err != nil {
		return "", "", "", "", err
	}
	remoteOS, remoteArch, err := helpers.DetectRemoteOS(ctx, host)
	if err != nil {
		return "", "", "", "", fmt.Errorf("detect arch: %w", err)
	}
	svc, err := manifest.GetServiceInfo(serviceName)
	if err == nil {
		bin, binErr := svc.GetBinary(remoteOS, remoteArch)
		if binErr != nil {
			return "", "", "", "", binErr
		}
		return bin.URL, bin.Checksum, serviceName, svc.Version, nil
	}
	if bin, depName := binaryFromExternalDependency(serviceName, remoteOS, remoteArch, manifest); bin != nil {
		dep := manifest.GetExternalDependency(depName)
		depVersion := ""
		if dep != nil {
			depVersion = dep.ReleaseTag
		}
		return bin.URL, bin.Checksum, "livepeer", depVersion, nil
	} else if depName != "" {
		return "", "", "", "", fmt.Errorf("external dependency %s has no %s-%s binary for %s", depName, remoteOS, remoteArch, serviceName)
	}
	return "", "", "", "", err
}

func serviceRoleDetect(serviceName string) RoleDetector {
	return func(ctx context.Context, host inventory.Host, _ ServiceConfig, helpers RoleBuildHelpers) (*detect.ServiceState, error) {
		if serviceName == "" || helpers.SSHPool == nil {
			return &detect.ServiceState{Exists: false, Running: false}, nil
		}
		return detect.NewDetector(helpers.SSHPool, host).Detect(ctx, serviceName)
	}
}

// serviceRoleFingerprint produces a desired-state fingerprint for native
// go_service-backed services. The rendered bytes mirror the go_service role's
// env-file and systemd-unit templates so the diff classifier compares the
// files the role actually owns, not a parallel approximation.
func serviceRoleFingerprint(cfg ServiceRoleConfig) RoleFingerprinter {
	return func(ctx context.Context, host inventory.Host, config ServiceConfig, helpers RoleBuildHelpers) (*detect.Fingerprint, error) {
		if cfg.ServiceName == "" {
			return nil, nil
		}
		if config.Mode != "" && config.Mode != "native" {
			return nil, nil
		}

		vars, err := serviceNativeVars(ctx, cfg, host, config, helpers)
		if err != nil {
			return nil, fmt.Errorf("fingerprint %s: render native vars: %w", cfg.ServiceName, err)
		}

		artifactURL := stringFromVars(vars, "go_service_artifact_url")
		artifactChecksum := stringFromVars(vars, "go_service_artifact_checksum")
		if artifactURL == "" || artifactChecksum == "" {
			return nil, fmt.Errorf("binary artifact identity for %s is incomplete", cfg.ServiceName)
		}

		serviceName := stringFromVars(vars, "go_service_name")
		if serviceName == "" {
			serviceName = cfg.ServiceName
		}
		env := stringMapFromAny(vars["go_service_env"])
		args := stringSliceFromAny(vars["go_service_args"])
		supportsReload := boolFromVars(vars, "go_service_supports_sighup_reload")
		sandbox := boolFromVars(vars, "go_service_sandbox")
		stateDirs := stringSliceFromAny(vars["go_service_state_dirs"])

		files := map[detect.FileKind]detect.ExpectedFile{
			detect.FileKindBinary: {
				Path:   goServiceInstallSentinelPath(serviceName, artifactChecksum, artifactURL),
				SHA256: sha256Hex(""),
			},
			detect.FileKindEnv: {
				Path:   "/etc/frameworks/" + serviceName + ".env",
				SHA256: sha256Hex(renderGoServiceEnvFile(env)),
			},
			detect.FileKindUnit: {
				Path:   "/etc/systemd/system/frameworks-" + serviceName + ".service",
				SHA256: sha256Hex(renderGoServiceUnit(serviceName, args, supportsReload, sandbox, stateDirs)),
			},
		}

		return &detect.Fingerprint{
			ServiceName: serviceName,
			Host:        host.Name,
			Files:       files,
			ComputedAt:  time.Now(),
		}, nil
	}
}

func goServiceInstallSentinelPath(serviceName, checksum, artifactURL string) string {
	identity := checksum + ":" + artifactURL
	return "/opt/frameworks/" + serviceName + "/.installed-" + sha256Hex(identity)
}

func renderGoServiceEnvFile(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		left := strings.ToLower(keys[i])
		right := strings.ToLower(keys[j])
		if left == right {
			return keys[i] < keys[j]
		}
		return left < right
	})

	var b strings.Builder
	for _, key := range keys {
		value := strings.ReplaceAll(env[key], "\r", "")
		value = strings.ReplaceAll(value, "\n", `\n`)
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(shellQuoteForAnsible(value))
		b.WriteByte('\n')
	}
	return b.String()
}

// goServiceMemoryMax is the systemd MemoryMax of a go_service unit. Only
// FrameWorks' own service binaries are capped: their measured peaks stay
// below 300 MB outside a leak, so 40% of host memory never limits real load.
// Managed dependencies such as go-livepeer, Metabase and Grafana grow with
// their own workloads and run uncapped.
func goServiceMemoryMax(serviceName string) string {
	if servicedefs.DeliveryClassFor(serviceName) != servicedefs.DeliveryPlatformArtifact {
		return ""
	}
	return "40%"
}

func renderGoServiceUnit(serviceName string, args []string, supportsReload, sandbox bool, stateDirs []string) string {
	installDir := "/opt/frameworks/" + serviceName
	argv := append([]string{installDir + "/" + serviceName}, args...)
	quoted := make([]string, 0, len(argv))
	for _, arg := range argv {
		quoted = append(quoted, shellQuoteForAnsible(arg))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\n")
	fmt.Fprintf(&b, "Description=Frameworks %s\n", serviceName)
	fmt.Fprintf(&b, "After=network-online.target\n")
	fmt.Fprintf(&b, "Wants=network-online.target\n\n")
	fmt.Fprintf(&b, "[Service]\n")
	fmt.Fprintf(&b, "User=frameworks\n")
	fmt.Fprintf(&b, "Group=frameworks\n")
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", installDir)
	fmt.Fprintf(&b, "EnvironmentFile=/etc/frameworks/%s.env\n", serviceName)
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(quoted, " "))
	if supportsReload {
		fmt.Fprintf(&b, "ExecReload=/bin/kill -HUP $MAINPID\n")
	}
	fmt.Fprintf(&b, "Restart=always\n")
	fmt.Fprintf(&b, "RestartSec=5\n")
	fmt.Fprintf(&b, "# Covers pkg/server's 65 s pre-stop readiness delay plus its 30 s shutdown\n")
	fmt.Fprintf(&b, "# timeout (TestPreStopDelayCoversPollersAndFitsStopBudget).\n")
	fmt.Fprintf(&b, "TimeoutStopSec=120s\n")
	fmt.Fprintf(&b, "LimitNOFILE=1048576\n")
	if memoryMax := goServiceMemoryMax(serviceName); memoryMax != "" {
		fmt.Fprintf(&b, "# A runaway service hits its own cgroup cap and is OOM-killed and restarted\n")
		fmt.Fprintf(&b, "# alone, before it drains the page cache of the Kafka, MirrorMaker and\n")
		fmt.Fprintf(&b, "# Valkey processes it shares the host with.\n")
		fmt.Fprintf(&b, "MemoryMax=%s\n", memoryMax)
	}
	if sandbox {
		fmt.Fprintf(&b, "NoNewPrivileges=yes\n")
		fmt.Fprintf(&b, "ProtectSystem=strict\n")
		fmt.Fprintf(&b, "ProtectHome=yes\n")
		fmt.Fprintf(&b, "PrivateTmp=yes\n")
		fmt.Fprintf(&b, "ProtectKernelTunables=yes\n")
		fmt.Fprintf(&b, "ProtectControlGroups=yes\n")
		fmt.Fprintf(&b, "RestrictSUIDSGID=yes\n")
		fmt.Fprintf(&b, "UMask=0077\n")
		if len(stateDirs) > 0 {
			fmt.Fprintf(&b, "ReadWritePaths=%s\n", strings.Join(stateDirs, " "))
		}
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "[Install]\n")
	fmt.Fprintf(&b, "WantedBy=multi-user.target\n")
	return b.String()
}

func shellQuoteForAnsible(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < 'A' || r > 'Z') &&
			(r < 'a' || r > 'z') &&
			(r < '0' || r > '9') &&
			!strings.ContainsRune("_@%+=:,./-", r)
	}) == -1 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum[:])
}

func stringFromVars(vars map[string]any, key string) string {
	if v, ok := vars[key].(string); ok {
		return v
	}
	return ""
}

func boolFromVars(vars map[string]any, key string) bool {
	if v, ok := vars[key].(bool); ok {
		return v
	}
	return false
}

func stringMapFromAny(v any) map[string]string {
	switch m := v.(type) {
	case map[string]string:
		out := make(map[string]string, len(m))
		maps.Copy(out, m)
		return out
	case map[string]any:
		out := make(map[string]string, len(m))
		for k, value := range m {
			out[k] = fmt.Sprint(value)
		}
		return out
	default:
		return map[string]string{}
	}
}

func stringSliceFromAny(v any) []string {
	switch s := v.(type) {
	case []string:
		out := make([]string, len(s))
		copy(out, s)
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			out = append(out, fmt.Sprint(item))
		}
		return out
	default:
		return nil
	}
}
