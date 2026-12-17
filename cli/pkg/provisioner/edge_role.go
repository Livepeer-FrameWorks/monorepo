package provisioner

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"frameworks/cli/internal/configschema"
	"frameworks/cli/internal/templates"
	"frameworks/cli/pkg/ansiblerun"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/ssh"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/maintenance"
	fwversion "github.com/Livepeer-FrameWorks/monorepo/pkg/version"
	goansible_result "github.com/apenella/go-ansible/v2/pkg/execute/result"
)

// runEdgeRole is the role-backed install path used by EdgeProvisioner for
// Linux + Darwin hosts. It resolves pinned artifacts for every edge
// sub-service, renders a one-host inventory, and invokes the
// frameworks.infra.edge playbook via ansiblerun. Preflight and HTTPS
// verification stay in Go; the role applies the host baseline itself
// (tasks/host_baseline.yml, node_tuning's tasks), so one check-mode run
// covers all host state. config is passed by pointer so
// the generated MistServer API password persists on the caller's struct
// — subsequent reads of that password (e.g. logging, retry) see the same
// value.
func runEdgeRole(ctx context.Context, pool *ssh.Pool, host inventory.Host, config *EdgeProvisionConfig, remoteOS, remoteArch string, dryRun bool) error {
	run := edgeRoleRun{Tags: []string{"install", "configure", "service", "validate"}}
	if dryRun {
		run = edgeRoleRun{Tags: []string{"install", "configure"}, Check: true, Diff: true}
	}
	return runEdgeRoleWith(ctx, pool, host, config, remoteOS, remoteArch, run)
}

// edgeRoleRun selects how the edge playbook runs: which tags, whether in
// check mode, and where its output goes (nil streams to the terminal).
type edgeRoleRun struct {
	Tags     []string
	Check    bool
	Diff     bool
	Outputer goansible_result.ResultsOutputer
}

func runEdgeRoleWith(ctx context.Context, pool *ssh.Pool, host inventory.Host, config *EdgeProvisionConfig, remoteOS, remoteArch string, run edgeRoleRun) error {
	vars, err := edgeRoleVars(config, remoteOS, remoteArch)
	if err != nil {
		return err
	}

	// Darwin user-domain deploys run entirely under $HOME. Escalating there
	// would defeat the no-admin contract of local `edge deploy`. Linux and
	// Darwin system-domain still need become for /etc + /Library writes.
	become := remoteOS != "darwin" || config.DarwinDomain != DomainUser
	vars["edge_become"] = become
	return executeEdgePlaybook(ctx, pool, host, "edge.yml", vars, become, run)
}

func (e *EdgeProvisioner) ConfigureDNS(ctx context.Context, host inventory.Host, policy inventory.EdgeDNS, write bool) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	return executeEdgePlaybook(ctx, e.sshPool, host, "edge_host_baseline.yml", map[string]any{
		"edge_dns": policy, "edge_host_baseline": HostBaselineApply, "edge_become": true,
	}, true, edgeRoleRun{Tags: []string{"edge_dns"}, Check: !write, Diff: true})
}

func executeEdgePlaybook(ctx context.Context, pool *ssh.Pool, host inventory.Host, playbook string, vars map[string]any, become bool, run edgeRoleRun) error {
	root, err := FindAnsibleRoot()
	if err != nil {
		return fmt.Errorf("edge: locate ansible root: %w", err)
	}
	executor, err := ansiblerun.NewExecutor()
	if err != nil {
		return fmt.Errorf("edge: %w", err)
	}
	ensurer := &ansiblerun.CollectionEnsurer{
		RequirementsFile: filepath.Join(root, "requirements.yml"),
	}
	cache, err := ensurer.Ensure(ctx)
	if err != nil {
		return fmt.Errorf("edge: ensure ansible collections + roles: %w", err)
	}

	invDir, err := os.MkdirTemp("", "frameworks-edge-*")
	if err != nil {
		return fmt.Errorf("edge: mkdtemp: %w", err)
	}
	defer os.RemoveAll(invDir)

	hostName := host.Name
	if hostName == "" {
		hostName = "edge"
	}
	address := hostAddressFor(host)
	// `edge deploy` local mode hands in a localhost host with USER from
	// env. Ansible needs connection=local to skip SSH-to-self; otherwise
	// the play fails unless Remote Login is enabled on macOS. The ssh
	// runner in BaseProvisioner already routes localhost to LocalRunner,
	// so the rest of EdgeProvisioner is fine — this just aligns Ansible.
	connection := ""
	privateKey := pool.DefaultKeyPath()
	if address == "localhost" || address == "127.0.0.1" {
		connection = "local"
		privateKey = ""
	}
	renderer := &ansiblerun.InventoryRenderer{}
	invPath, err := renderer.Render(invDir, ansiblerun.Inventory{
		Hosts: []ansiblerun.Host{
			{
				Name:       hostName,
				Address:    address,
				User:       host.User,
				PrivateKey: privateKey,
				Connection: connection,
				Vars:       ansiblePythonVars(ctx, pool, host, address, connection),
			},
		},
		Groups: []ansiblerun.Group{{
			Name:  "edge",
			Hosts: []string{hostName},
		}},
		GlobalVars: map[string]any{
			"frameworks_target_group": "edge",
		},
	})
	if err != nil {
		return fmt.Errorf("edge: render inventory: %w", err)
	}

	envVars := map[string]string{
		"ANSIBLE_COLLECTIONS_PATH": ansibleCollectionsPath(root, cache.CollectionsPath),
		"ANSIBLE_ROLES_PATH":       cache.RolesPath,
	}
	for _, k := range []string{"SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY", "HOME", "USER", "PATH"} {
		if v := os.Getenv(k); v != "" {
			envVars[k] = v
		}
	}

	return executor.Execute(ctx, ansiblerun.ExecuteOptions{
		Playbook:   filepath.Join(root, "playbooks", playbook),
		Inventory:  invPath,
		ExtraVars:  vars,
		Tags:       run.Tags,
		Check:      run.Check,
		Diff:       run.Diff,
		Outputer:   run.Outputer,
		PrivateKey: privateKey,
		User:       host.User,
		Become:     become,
		WorkDir:    root,
		EnvVars:    envVars,
	})
}

// edgeRoleVars builds the extra-vars map the frameworks.infra.edge role
// expects. Pinned artifacts are resolved from the release manifest named by
// config.Version. Both modes require a release selector: native installs
// need pinned tarballs, container installs need the pinned edge image
// digest.
func edgeRoleVars(config *EdgeProvisionConfig, remoteOS, remoteArch string) (map[string]any, error) {
	vars, err := edgeRoleVarsFrom(config, remoteOS, remoteArch, edgeReleaseSources())
	if err != nil {
		return nil, err
	}
	// The marker records this CLI's render digest so doctors compare render
	// logic, not release numbers. A tree that cannot be read here fails the
	// role run itself when it resolves the same tree.
	if renderDigest, digestErr := EdgeRenderDigest(); digestErr == nil {
		vars["edge_config_render_digest"] = renderDigest
	}
	return vars, nil
}

// edgeRoleSources supplies the release data edgeRoleVarsFrom reads: the
// release manifest named by a version and the infrastructure artifacts
// resolved from its channel.
type edgeRoleSources struct {
	manifest      func(version string) (*gitops.Manifest, error)
	infraArtifact func(name, arch, version string) (*gitops.Artifact, error)
}

func edgeReleaseSources() edgeRoleSources {
	return edgeRoleSources{
		manifest: func(version string) (*gitops.Manifest, error) { return fetchEdgeManifestFn(version) },
		infraArtifact: func(name, arch, version string) (*gitops.Artifact, error) {
			return resolveInfraArtifactFromChannel(name, arch, version, nil)
		},
	}
}

// edgeRoleVarsFrom derives the role variables from config and the release
// data in src without network or host access; EdgeRenderDigest evaluates it
// on a fixed fixture.
func edgeRoleVarsFrom(config *EdgeProvisionConfig, remoteOS, remoteArch string, src edgeRoleSources) (map[string]any, error) {
	mode := config.resolvedMode()
	profile := resolvedEdgeONNXProfile(config.ONNXProfile, mode, remoteOS, remoteArch)
	// Provision defaults an empty Version to the stable channel; this guard
	// only trips for direct callers that bypass that.
	if strings.TrimSpace(config.Version) == "" {
		return nil, fmt.Errorf("edge: --version (release channel or tag) is required; %s mode installs pinned release artifacts", mode)
	}

	darwinDomain := string(config.DarwinDomain)
	if darwinDomain == "" {
		darwinDomain = string(DomainSystem)
	}

	hostPolicy, err := NormalizeHostPolicy(config.HostPolicy)
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}
	hostBaseline, err := NormalizeHostBaseline(config.HostBaseline)
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}

	mistPass, err := ensureEdgeMistPassword(config)
	if err != nil {
		return nil, fmt.Errorf("edge: generate MistServer API password: %w", err)
	}
	telemetryAddress := strings.TrimSpace(config.TelemetryAddress)
	telemetryHostname := ""
	if telemetryAddress != "" {
		if net.ParseIP(telemetryAddress) == nil {
			return nil, fmt.Errorf("edge: telemetry_address must be an IP address, got %q", telemetryAddress)
		}
		parsedTelemetryURL, parseErr := url.Parse(strings.TrimSpace(config.TelemetryURL))
		if parseErr != nil || parsedTelemetryURL.Hostname() == "" {
			return nil, fmt.Errorf("edge: telemetry_address requires a valid telemetry HTTPS URL")
		}
		if parsedTelemetryURL.Scheme != "https" {
			return nil, fmt.Errorf("edge: telemetry_address requires an HTTPS telemetry URL")
		}
		telemetryHostname = parsedTelemetryURL.Hostname()
	}

	vars := map[string]any{
		"edge_manage_docker":                false,
		"edge_host_policy":                  hostPolicy,
		"edge_host_baseline":                hostBaseline,
		"edge_keep_local_discovery":         config.KeepLocalDiscovery,
		"edge_mode":                         mode,
		"edge_node_id":                      config.NodeID,
		"edge_cluster_id":                   config.ClusterID,
		"edge_region":                       config.Region,
		"edge_domain":                       config.primaryDomain(),
		"edge_acme_email":                   config.Email,
		"edge_foghorn_grpc_addr":            config.FoghornGRPCAddr,
		"edge_foghorn_grpc_tls_server_name": config.FoghornGRPCTLSServerName,
		"edge_enrollment_token":             config.EnrollmentToken,
		// Write-once bootstrap files (enrollment token env, bootstrap
		// Caddyfile) are only re-rendered on an explicit re-enroll.
		"edge_force_reenroll":               config.ForceReenroll,
		"edge_force_bootstrap_caddyfile":    config.ForceReenroll,
		"edge_telemetry_url":                config.TelemetryURL,
		"edge_telemetry_token":              config.TelemetryToken,
		"edge_telemetry_address":            telemetryAddress,
		"edge_telemetry_hostname":           telemetryHostname,
		"edge_cert_pem":                     config.CertPEM,
		"edge_key_pem":                      config.KeyPEM,
		"edge_ca_bundle_pem":                config.CABundlePEM,
		"edge_mist_api_password":            mistPass,
		"edge_image":                        "livepeerframeworks/frameworks-edge:latest",
		"edge_darwin_domain":                darwinDomain,
		"edge_mistserver_onnx_profile":      profile,
		"edge_mistserver_onnx_dri_device":   config.onnxDRIDevice,
		"edge_mistserver_onnx_accel_device": config.onnxAccelDevice,
		"edge_cli_version":                  fwversion.Version,
	}
	if config.DNS != nil {
		if dnsErr := config.DNS.Validate(); dnsErr != nil {
			return nil, dnsErr
		}
		vars["edge_dns"] = *config.DNS
	}
	// The role asserts Helmsman's env contract before it starts anything:
	// against the image env plus rendered env files in container mode, and
	// against the Helmsman role's env map in native mode.
	schema, err := configschema.Load()
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}
	requiredEnv := schema.RequiredEnv("helmsman")
	if len(requiredEnv) == 0 {
		return nil, fmt.Errorf("edge: config schema declares no required Helmsman env")
	}
	vars["edge_helmsman_required_env"] = requiredEnv
	vars["edge_image_env"] = templates.EdgeImageEnv()

	if config.MaxTranscodes < 0 {
		return nil, fmt.Errorf("edge: max_transcodes must be non-negative")
	}

	if config.MaxTranscodes > 0 {
		vars["edge_max_transcodes"] = config.MaxTranscodes
	}
	if config.StorageBytes > 0 {
		vars["edge_storage_capacity_bytes"] = config.StorageBytes
	}
	capEnv, capErr := edgeCapabilityEnv(config.Capabilities)
	if capErr != nil {
		return nil, capErr
	}
	maps.Copy(vars, capEnv)

	// The local Mist→Helmsman relay hop is loopback in both modes (native
	// host, or inside the single edge container), so no trusted CIDR.
	vars["edge_relay_trusted_cidr"] = ""

	// Container compose flavor: Linux uses host networking; macOS (Docker
	// Desktop) publishes the bounded media port set because its host
	// networking has broken UDP semantics.
	if remoteOS == "darwin" {
		vars["edge_container_flavor"] = "darwin"
	} else {
		vars["edge_container_flavor"] = "linux"
	}

	var manifest *gitops.Manifest
	if strings.TrimSpace(config.Version) != "" {
		var manifestErr error
		manifest, manifestErr = src.manifest(config.Version)
		if manifestErr != nil {
			return nil, manifestErr
		}
		// The edge image entry only exists in releases that ship the
		// single-image container mode; native installs must keep working
		// against older manifests without it.
		if mode != "native" {
			edgeImage, edgeImageErr := edgeServiceVariantImage(manifest, "edge", profile)
			if edgeImageErr != nil {
				return nil, edgeImageErr
			}
			vars["edge_image"] = edgeImage
		}
		for key, value := range map[string]string{
			"edge_config_schema_version": strings.TrimSpace(manifest.PlatformVersion),
			"edge_mistserver_version":    edgeExternalVersion(manifest, "mistserver"),
			"edge_helmsman_version":      edgeServiceVersion(manifest, "helmsman"),
			"edge_caddy_version":         edgeComponentVersion(manifest, "caddy"),
		} {
			if versionErr := setEdgeComponentVersionVar(vars, key, value); versionErr != nil {
				return nil, versionErr
			}
		}
	}

	arch := remoteOS + "-" + remoteArch
	if remoteOS == "linux" && strings.TrimSpace(config.TelemetryURL) != "" {
		nodeExporter, exporterErr := src.infraArtifact(NodeExporterArtifact, arch, config.Version)
		if exporterErr != nil {
			return nil, fmt.Errorf("edge: resolve node-exporter artifact: %w", exporterErr)
		}
		vars["edge_node_exporter_artifact_url"] = nodeExporter.URL
		vars["edge_node_exporter_artifact_checksum"] = nodeExporter.Checksum
		vars["edge_node_exporter_port"] = NodeExporterPort
	}
	if mode != "native" {
		return vars, nil
	}

	// Native Caddy serves this page for upstream errors; the edge image seeds
	// the same pkg/maintenance page itself. Base64 keeps Ansible from
	// templating the HTML.
	vars["edge_maintenance_html_b64"] = base64.StdEncoding.EncodeToString(maintenance.HTML)

	if manifest == nil {
		var manifestErr error
		manifest, manifestErr = src.manifest(config.Version)
		if manifestErr != nil {
			return nil, manifestErr
		}
	}

	mistURL, mistSum, runtimeHost, err := edgeExternalVariantBinary(manifest, "mistserver", arch, profile)
	if err != nil {
		return nil, err
	}
	vars["edge_mistserver_artifact_url"] = mistURL
	vars["edge_mistserver_artifact_checksum"] = mistSum
	if len(runtimeHost.SystemPackages) > 0 {
		vars["edge_mistserver_runtime_packages"] = runtimeHost.SystemPackages
	}
	vars["edge_mistserver_runtime_package_manager"] = strings.TrimSpace(runtimeHost.PackageManager)
	if profile == "cpu" {
		mistDebugURL, mistDebugSum, debugErr := edgeExternalDebugBinary(manifest, "mistserver", arch)
		if debugErr != nil {
			return nil, debugErr
		}
		vars["edge_mistserver_debug_artifact_url"] = mistDebugURL
		vars["edge_mistserver_debug_artifact_checksum"] = mistDebugSum
	}

	helmURL, helmSum, err := edgeServiceBinary(manifest, "helmsman", remoteOS, remoteArch)
	if err != nil {
		return nil, err
	}
	vars["edge_helmsman_artifact_url"] = helmURL
	vars["edge_helmsman_artifact_checksum"] = helmSum

	caddyURL, caddySum, err := edgeCaddyBinary(manifest, arch, remoteOS, remoteArch)
	if err != nil {
		return nil, err
	}
	vars["edge_caddy_artifact_url"] = caddyURL
	vars["edge_caddy_artifact_checksum"] = caddySum

	// A fresh node receives URL + token together. An enrolled node keeps its
	// token on disk, so reruns with the URL alone must still resolve and
	// reconcile vmagent.
	if strings.TrimSpace(config.TelemetryURL) != "" {
		artifact, err := src.infraArtifact("vmagent", arch, config.Version)
		if err != nil {
			return nil, fmt.Errorf("edge: resolve vmagent artifact: %w", err)
		}
		vars["edge_vmagent_artifact_url"] = artifact.URL
		vars["edge_vmagent_artifact_checksum"] = artifact.Checksum
	}

	return vars, nil
}

func edgeCapabilityEnv(caps []string) (map[string]any, error) {
	if len(caps) == 0 {
		return nil, nil
	}
	enabled := map[string]bool{
		"ingest":     false,
		"edge":       false,
		"storage":    false,
		"processing": false,
	}
	for _, raw := range caps {
		capability := strings.ToLower(strings.TrimSpace(raw))
		if _, ok := enabled[capability]; !ok {
			return nil, fmt.Errorf("edge: unsupported capability %q", raw)
		}
		enabled[capability] = true
	}
	return map[string]any{
		"edge_cap_ingest":     enabled["ingest"],
		"edge_cap_edge":       enabled["edge"],
		"edge_cap_storage":    enabled["storage"],
		"edge_cap_processing": enabled["processing"],
	}, nil
}

// fetchEdgeManifestFn is a seam so tests can supply a fake manifest without
// network access.
var fetchEdgeManifestFn = fetchEdgeManifest

func fetchEdgeManifest(version string) (*gitops.Manifest, error) {
	if strings.TrimSpace(version) == "" {
		return nil, fmt.Errorf("edge native provisioning requires --version to resolve binary pins")
	}
	channel, resolved := gitops.ResolveVersion(version)
	fetcher, err := gitops.NewFetcher(gitops.FetchOptions{})
	if err != nil {
		return nil, fmt.Errorf("edge: create gitops fetcher: %w", err)
	}
	manifest, err := fetcher.Fetch(channel, resolved)
	if err != nil {
		return nil, fmt.Errorf("edge: fetch gitops manifest %s/%s: %w", channel, resolved, err)
	}
	return manifest, nil
}

func edgeExternalImage(manifest *gitops.Manifest, name string) (string, error) {
	dep := manifest.GetExternalDependency(name)
	if dep == nil {
		return "", fmt.Errorf("edge: release manifest has no external_dependency entry for %q", name)
	}
	if dep.Image == "" {
		return "", nil
	}
	if dep.Digest == "" {
		return dep.Image, nil
	}
	return dep.Image + "@" + dep.Digest, nil
}

func edgeServiceVariantImage(manifest *gitops.Manifest, name, profile string) (string, error) {
	info, err := manifest.GetServiceInfo(name)
	if err != nil {
		return "", fmt.Errorf("release manifest has no service image for %s: %w", name, err)
	}
	profile = strings.ToLower(strings.TrimSpace(profile))
	if variant, ok := info.Variants[profile]; ok {
		if variant.Image == "" || variant.Digest == "" {
			return "", fmt.Errorf("release manifest service %s variant %s is not digest-pinned", name, profile)
		}
		return variant.Image + "@" + variant.Digest, nil
	}
	if profile != "cpu" {
		return "", fmt.Errorf("release manifest service %s has no %s variant", name, profile)
	}
	return edgeServiceImage(manifest, name)
}

// edgeServiceImage returns image@digest for a first-party service entry.
func edgeServiceImage(manifest *gitops.Manifest, name string) (string, error) {
	svc, err := manifest.GetServiceInfo(name)
	if err != nil {
		return "", fmt.Errorf("release manifest has no service image for %s: %w", name, err)
	}
	if svc.Digest == "" {
		return "", fmt.Errorf("release manifest service %s has image %q but no digest", name, svc.Image)
	}
	return svc.FullImage, nil
}

func edgeComponentVersion(manifest *gitops.Manifest, name string) string {
	if version := edgeExternalVersion(manifest, name); version != "" {
		return version
	}
	if infra := manifest.GetInfrastructure(name); infra != nil {
		return strings.TrimSpace(infra.Version)
	}
	return edgeServiceVersion(manifest, name)
}

func edgeExternalVersion(manifest *gitops.Manifest, name string) string {
	dep := manifest.GetExternalDependency(name)
	if dep == nil {
		return ""
	}
	for _, value := range []string{dep.ReleaseTag, dep.Digest, dep.ReleaseURL} {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if dep.Image != "" {
		return dep.Image
	}
	return ""
}

func edgeServiceVersion(manifest *gitops.Manifest, name string) string {
	info, err := manifest.GetServiceInfo(name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(info.Version)
}

func setEdgeComponentVersionVar(vars map[string]any, key, value string) error {
	value = strings.TrimSpace(value)
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("edge: %s contains unsupported control characters", key)
	}
	vars[key] = value
	return nil
}

func edgeExternalBinary(manifest *gitops.Manifest, name, arch string) (string, string, error) {
	dep := manifest.GetExternalDependency(name)
	if dep == nil {
		return "", "", fmt.Errorf("edge: release manifest has no external_dependency entry for %q", name)
	}
	if bin := dep.RuntimeBinaryForPlatform(arch); bin != nil {
		// Pinned artifacts are the contract: the Mist role's get_url would
		// silently skip verification on an empty checksum, so refuse here.
		if strings.TrimSpace(bin.Checksum) == "" {
			return "", "", fmt.Errorf("edge: release manifest %s artifact for %q carries no checksum; refusing unverified native install", name, arch)
		}
		return bin.URL, bin.Checksum, nil
	}
	return "", "", fmt.Errorf("edge: release manifest %s entry has no binary URL for arch %q", name, arch)
}

func edgeExternalVariantBinary(manifest *gitops.Manifest, name, platform, profile string) (string, string, gitops.ExternalHost, error) {
	dep := manifest.GetExternalDependency(name)
	if dep == nil {
		return "", "", gitops.ExternalHost{}, fmt.Errorf("edge: release manifest has no external_dependency entry for %q", name)
	}
	profile = strings.ToLower(strings.TrimSpace(profile))
	if dep.ReleaseIndex != nil {
		if dep.ReleaseIndex.Schema != "mistserver.release/v1" {
			return "", "", gitops.ExternalHost{}, fmt.Errorf("edge: release manifest %s has unsupported release index schema %q", name, dep.ReleaseIndex.Schema)
		}
		if dep.ReleaseTag != "" && dep.ReleaseIndex.ReleaseTag != dep.ReleaseTag {
			return "", "", gitops.ExternalHost{}, fmt.Errorf("edge: release manifest %s index tag %q does not match dependency tag %q", name, dep.ReleaseIndex.ReleaseTag, dep.ReleaseTag)
		}
	}
	if variant := dep.RuntimeVariantForPlatform(profile, strings.Replace(platform, "-", "/", 1)); variant != nil {
		if variant.Artifact == nil || strings.TrimSpace(variant.Artifact.URL) == "" {
			return "", "", gitops.ExternalHost{}, fmt.Errorf("edge: release manifest %s %s variant has no artifact URL for %q", name, profile, platform)
		}
		if strings.TrimSpace(variant.Artifact.Checksum) == "" {
			return "", "", gitops.ExternalHost{}, fmt.Errorf("edge: release manifest %s %s artifact for %q carries no checksum", name, profile, platform)
		}
		return variant.Artifact.URL, variant.Artifact.Checksum, variant.Host, nil
	}
	if dep.ReleaseIndex != nil || profile != "cpu" {
		return "", "", gitops.ExternalHost{}, fmt.Errorf("edge: release manifest %s has no %s variant for %q", name, profile, platform)
	}
	url, checksum, err := edgeExternalBinary(manifest, name, platform)
	return url, checksum, gitops.ExternalHost{}, err
}

func edgeExternalDebugBinary(manifest *gitops.Manifest, name, arch string) (string, string, error) {
	dep := manifest.GetExternalDependency(name)
	if dep == nil {
		return "", "", fmt.Errorf("edge: release manifest has no external_dependency entry for %q", name)
	}
	for i := range dep.Binaries {
		bin := &dep.Binaries[i]
		if strings.Contains(bin.Name, arch) && isDebugArtifactName(bin.Name) && bin.URL != "" {
			return bin.URL, bin.Checksum, nil
		}
	}
	return "", "", nil
}

func isDebugArtifactName(name string) bool {
	return gitops.IsDebugAssetName(name)
}

func edgeServiceBinary(manifest *gitops.Manifest, name, remoteOS, remoteArch string) (string, string, error) {
	info, err := manifest.GetServiceInfo(name)
	if err != nil {
		return "", "", fmt.Errorf("edge: resolve %s service info: %w", name, err)
	}
	bin, err := info.GetBinary(remoteOS, remoteArch)
	if err != nil {
		return "", "", fmt.Errorf("edge: %s has no binary for %s/%s: %w", name, remoteOS, remoteArch, err)
	}
	return bin.URL, bin.Checksum, nil
}

// edgeCaddyBinary resolves the caddy tarball pin in lookup order:
// infrastructure[] (current home — caddy is a platform-pinned third-party
// component), external_dependencies[] (release manifests with external pins),
// service_info[] (deployments that ship caddy via the service channel).
func edgeCaddyBinary(manifest *gitops.Manifest, arch, remoteOS, remoteArch string) (string, string, error) {
	if infra := manifest.GetInfrastructure("caddy"); infra != nil {
		if art := infra.GetArtifact(arch); art != nil && art.URL != "" {
			return art.URL, art.Checksum, nil
		}
	}
	if dep := manifest.GetExternalDependency("caddy"); dep != nil {
		if bin := dep.GetBinary(arch); bin != nil && bin.URL != "" {
			return bin.URL, bin.Checksum, nil
		}
	}
	return edgeServiceBinary(manifest, "caddy", remoteOS, remoteArch)
}

// ensureEdgeMistPassword returns the shared MistServer API password used by
// mistserver + helmsman (both via MIST_API_PASSWORD). Generated lazily on the
// first call per config so docker + native installs see the same value
// within a single Provision invocation. Fails closed — an entropy error
// aborts the install rather than installing a predictable credential.
func ensureEdgeMistPassword(config *EdgeProvisionConfig) (string, error) {
	if config.mistPassword != "" {
		return config.mistPassword, nil
	}
	pass, err := generateEdgePassword()
	if err != nil {
		return "", err
	}
	config.mistPassword = pass
	return pass, nil
}
