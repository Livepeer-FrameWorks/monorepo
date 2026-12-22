// Package templates renders the operator-local view of the edge stack
// (compose + Caddyfile + .edge.env) for `frameworks edge init`. This is
// the "generate files for manual docker-compose up" workflow.
//
// The remote-apply path uses the Jinja equivalents under
// ansible/collections/ansible_collections/frameworks/infra/roles/edge/templates/.
// The two surfaces must stay shape-compatible: same service names, same
// env keys, same ports, same bootstrap Caddyfile semantics (tls internal +
// 503). The consistency test in edge_parity_test.go pins the invariants
// so renames on either side fail the build.
package templates

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"frameworks/cli/internal/composelog"
	"frameworks/cli/internal/hostbaseline"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/maintenance"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

//go:embed edge/*
var edgeFS embed.FS

// edgeVMAgentExternalLabels renders the global external_labels block of the
// edge vmagent config. It mirrors vmagent-edge.yml.j2 in the edge role: keys in
// sorted order, empty values omitted, no block when both are empty.
func edgeVMAgentExternalLabels(vars EdgeVars) string {
	cluster := strings.TrimSpace(vars.ClusterID)
	region := strings.TrimSpace(vars.Region)
	if cluster == "" && region == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("  external_labels:\n")
	if cluster != "" {
		fmt.Fprintf(&b, "    cluster: %q\n", cluster)
	}
	if region != "" {
		fmt.Fprintf(&b, "    region: %q\n", region)
	}
	return b.String()
}

type EdgeVars struct {
	NodeID          string
	EdgeDomain      string
	AcmeEmail       string
	FoghornGRPCAddr string
	EnrollmentToken string
	GRPCTLSCAPath   string
	CABundlePEM     string
	// Optional: file-based TLS certificate paths (if using Navigator-issued certs)
	CertPath string // e.g., /etc/frameworks/certs/cert.pem
	KeyPath  string // e.g., /etc/frameworks/certs/key.pem
	// Deployment mode: "container" (default; single edge image under
	// s6-overlay) or "native" (bare metal with systemd/launchd). "docker" is
	// accepted as a deprecated alias for container.
	Mode string
	// EdgeOS selects the container compose flavor: "linux" (host networking;
	// host node_tuning sysctls apply directly) or "darwin" (bridge with the
	// bounded published port set + privileged VM-tuning oneshot, because
	// Docker Desktop host networking has broken UDP semantics on macOS).
	EdgeOS           string
	HelmsmanUpstream string // localhost:18007 in both modes (loopback inside the container)
	MistUpstream     string // localhost:8080 in both modes
	CaddyAdminAddr   string // Container: "unix//run/caddy/admin.sock", Native: "unix//run/caddy/admin.sock|0660"
	SiteAddress      string // Caddy site address: "*.cluster.root" (wildcard) or "edge.cluster.root" (single)
	MistAPIPassword  string // MistServer API auth password (MIST_API_PASSWORD for MistController's API account and helmsman)
	EdgeImage        string // Single edge image (helmsman+Mist+Caddy); manifest-pinned (image@digest) when a release is selected.
	ONNXProfile      string // Profile baked into EdgeImage; NVIDIA profiles need GPU device access.
	ONNXAccelDevice  bool   // Pass an available Intel NPU device into an OpenVINO container.
	ONNXDRIDevice    bool   // Pass an available Intel DRM device into an OpenVINO container.
	ChandlerUpstream string // localhost:18020 in both modes
	TelemetryURL     string
	TelemetryToken   string
	// ClusterID and Region become the cluster and region external labels on
	// every series the edge vmagent scrapes; empty values are omitted.
	ClusterID string
	Region    string
	// RelayTrustedCIDR is the CIDR whose RemoteAddr bypasses the relay
	// authorize gate for the local Mist→Helmsman hop. Empty in both modes
	// (Mist reaches Helmsman on loopback — native host or inside the edge
	// container). Never covers peer nodes.
	RelayTrustedCIDR string
	// StorageCapacityBytes optionally caps the hot-storage logical size
	// (HELMSMAN_STORAGE_CAPACITY_BYTES). Recommended on macOS where the
	// named volume reports the whole Docker VM disk.
	StorageCapacityBytes string
}

// NormalizeEdgeMode maps user-facing mode names onto the canonical set,
// folding the deprecated "docker" alias into "container".
func NormalizeEdgeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "docker", "container":
		return "container"
	case "native":
		return "native"
	default:
		return strings.ToLower(strings.TrimSpace(mode))
	}
}

// SetModeDefaults fills Mode-dependent fields if not explicitly set.
func (v *EdgeVars) SetModeDefaults() {
	v.Mode = NormalizeEdgeMode(v.Mode)
	if v.EdgeOS == "" {
		v.EdgeOS = "linux"
	}
	// Both modes are loopback now: native processes share the host, the
	// container mode shares one network namespace.
	if v.HelmsmanUpstream == "" {
		v.HelmsmanUpstream = "localhost:18007"
	}
	if v.MistUpstream == "" {
		v.MistUpstream = "localhost:8080"
	}
	if v.CaddyAdminAddr == "" {
		if v.Mode == "native" {
			// Helmsman reaches the socket through the caddy group; MistServer,
			// which shares Helmsman's account, must not have that group.
			v.CaddyAdminAddr = "unix//run/caddy/admin.sock|0660"
		} else {
			v.CaddyAdminAddr = "unix//run/caddy/admin.sock"
		}
	}
	if v.ChandlerUpstream == "" {
		v.ChandlerUpstream = "localhost:18020"
	}
	if v.EdgeImage == "" {
		v.EdgeImage = "livepeerframeworks/frameworks-edge:latest"
	}
	if v.ONNXProfile == "" {
		v.ONNXProfile = "cpu"
	}
}

// edgeNetworkBlock renders the compose network settings for the edge
// service: host networking on Linux; on macOS a bridge with the bounded
// published port set (Mist pins WebRTC to UDP 18203 and SRT to UDP 8889 —
// single ports, not ranges) plus namespaced sysctls with node_tuning's
// values.
func edgeNetworkBlock(edgeOS string, baseline hostbaseline.Baseline) string {
	if edgeOS != "darwin" {
		return "    network_mode: host"
	}
	return `    ports:
      - "80:80"
      - "443:443"
      - "1935:1935"
      - "4200:4200"
      - "5554:5554"
      - "8889:8889/udp"
      - "18203:18203/udp"
    sysctls:
      net.core.somaxconn: ` + baseline.MustValue("net.core.somaxconn") + `
      net.ipv4.ip_local_port_range: "` + baseline.MustValue("net.ipv4.ip_local_port_range") + `"
    depends_on:
      edge-tuning:
        condition: service_completed_successfully`
}

func edgeAcceleratorBlock(profile string, driDevice, accelDevice bool) string {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "cuda", "tensorrt":
		return "    gpus: all\n"
	case "openvino":
		if driDevice || accelDevice {
			block := "    devices:\n"
			if driDevice {
				block += "      - /dev/dri:/dev/dri\n"
			}
			if accelDevice {
				block += "      - /dev/accel:/dev/accel\n"
			}
			return block
		}
	}
	return ""
}

// edgeTuningService renders the privileged oneshot that applies the
// non-namespaced media sysctls inside the Docker Desktop Linux VM on macOS,
// with node_tuning's values. On Linux the edge host baseline (the edge role,
// or `frameworks edge tune --write`) owns these, so the block is empty.
func edgeTuningService(edgeOS string, baseline hostbaseline.Baseline) string {
	if edgeOS != "darwin" {
		return ""
	}
	v := baseline.MustValue
	return `  edge-tuning:
    image: busybox:1.37
    container_name: frameworks-edge-tuning
    privileged: true
    network_mode: host
    command:
      - sh
      - -c
      - |
        set -x
        sysctl -w net.core.rmem_max=` + v("net.core.rmem_max") + `
        sysctl -w net.core.wmem_max=` + v("net.core.wmem_max") + `
        sysctl -w net.core.somaxconn=` + v("net.core.somaxconn") + `
        sysctl -w net.ipv4.ip_local_port_range="` + v("net.ipv4.ip_local_port_range") + `"
        sysctl -w net.ipv4.tcp_notsent_lowat=` + v("net.ipv4.tcp_notsent_lowat") + `
        sysctl -w net.core.default_qdisc=` + v("net.core.default_qdisc") + ` || true
        sysctl -w net.ipv4.tcp_congestion_control=` + v("net.ipv4.tcp_congestion_control") + ` || true
    restart: "no"
` + composelog.Block("    ") + `
`
}

// caddyAdminEnvBlock points a native Helmsman at Caddy's admin socket; the
// edge image sets CADDY_ADMIN_SOCKET in its own environment.
func caddyAdminEnvBlock(v EdgeVars) string {
	socket, ok := strings.CutPrefix(v.CaddyAdminAddr, "unix/")
	if v.Mode != "native" || !ok {
		return ""
	}
	socket, _, _ = strings.Cut(socket, "|")
	return "\n# Caddy admin API socket (caddy group; Helmsman's unit grants the group)\nCADDY_ADMIN_SOCKET=" + socket + "\n"
}

// caddyMetricsSite serves a native edge Caddy's metrics on the loopback port
// the edge vmagent scrapes, which its admin API serves when that is on TCP.
// The site address only names the host it answers; bind keeps the listener
// on loopback.
func caddyMetricsSite(v EdgeVars) string {
	if v.Mode != "native" || !strings.HasPrefix(v.CaddyAdminAddr, "unix/") {
		return ""
	}
	return "\n\nhttp://127.0.0.1:2019 {\n  bind 127.0.0.1\n  handle /metrics {\n    metrics\n  }\n  respond 404\n}"
}

// storageCapacityBlock renders the optional hot-storage logical cap. On
// macOS container deployments the named volume's Statfs reports the whole
// Docker VM disk, so an explicit cap keeps the eviction thresholds honest.
func storageCapacityBlock(vars EdgeVars) string {
	if v := strings.TrimSpace(vars.StorageCapacityBytes); v != "" {
		return "\n# Logical cap for hot storage eviction thresholds (bytes)\nHELMSMAN_STORAGE_CAPACITY_BYTES=" + v + "\n"
	}
	if vars.Mode == "container" && vars.EdgeOS == "darwin" {
		return "\n# Recommended on macOS: cap hot storage so eviction thresholds track a\n# real budget instead of the whole Docker VM disk (bytes).\n#HELMSMAN_STORAGE_CAPACITY_BYTES=107374182400\n"
	}
	return ""
}

// helmsmanBindAddr keeps helmsman's :18007 (Mist's trigger calls, the artifact
// relay and unauthenticated metrics) on loopback everywhere except the darwin
// bridge flavor, where vmagent scrapes it by service DNS and the
// port is never host-published.
func helmsmanBindAddr(vars EdgeVars) string {
	if vars.Mode != "native" && vars.EdgeOS == "darwin" {
		return ""
	}
	return "127.0.0.1"
}

// EdgeWriteMode selects WriteEdgeTemplates' per-file write semantic.
type EdgeWriteMode int

const (
	// EdgeWriteOverwriteCheck errors if the file exists unless overwrite=true.
	EdgeWriteOverwriteCheck EdgeWriteMode = iota
	// EdgeWriteAlways writes unconditionally.
	EdgeWriteAlways
	// EdgeWriteIfMissingOrOverwrite skips silently if the file exists and overwrite=false.
	EdgeWriteIfMissingOrOverwrite
	// EdgeWriteIfMissing never overwrites an existing file, even with
	// overwrite=true — for secrets that must not rotate on re-render.
	EdgeWriteIfMissing
)

// EdgeRenderedFile is one file produced by RenderEdgeTemplates. Path is
// relative to the target directory.
type EdgeRenderedFile struct {
	Path      string
	Content   []byte
	Mode      os.FileMode
	WriteMode EdgeWriteMode
}

// RenderEdgeTemplates returns the full set of files the edge stack writes
// into the target directory, keyed by relative path. No filesystem side
// effects. It fails when the rendered stack would start Helmsman without a
// variable the config schema requires.
func RenderEdgeTemplates(vars EdgeVars) ([]EdgeRenderedFile, error) {
	vars.SetModeDefaults()
	// A typo'd mode must fail here, not silently render a container stack
	// (everything non-native falls through to the container templates).
	if vars.Mode != "native" && vars.Mode != "container" {
		return nil, fmt.Errorf("invalid edge mode %q (valid: container, native; 'docker' is a deprecated alias for container)", vars.Mode)
	}

	var out []EdgeRenderedFile

	// Container mode seeds the maintenance page inside the image
	// (edgeseed); only native serves it from the host filesystem.
	if vars.Mode == "native" {
		out = append(out, EdgeRenderedFile{
			Path:      "maintenance.html",
			Content:   append([]byte(nil), maintenance.HTML...),
			Mode:      0o644,
			WriteMode: EdgeWriteIfMissingOrOverwrite,
		})
	}

	if strings.TrimSpace(vars.CABundlePEM) != "" {
		out = append(out, EdgeRenderedFile{
			Path:      filepath.Join("pki", "ca.crt"),
			Content:   []byte(vars.CABundlePEM),
			Mode:      0o644,
			WriteMode: EdgeWriteAlways,
		})
	}

	vmagentServiceBlock := ""
	if strings.TrimSpace(vars.TelemetryURL) != "" && strings.TrimSpace(vars.TelemetryToken) != "" {
		out = append(out, EdgeRenderedFile{
			Path:      filepath.Join("telemetry", "token"),
			Content:   []byte(vars.TelemetryToken + "\n"),
			Mode:      0o600,
			WriteMode: EdgeWriteAlways,
		})
		// Scrape targets: with host networking (linux) vmagent shares the
		// host namespace, so localhost reaches the edge container's ports;
		// on the darwin bridge it dials the edge service by name.
		scrapeHost := "localhost"
		vmagentNetworkBlock := "    network_mode: host\n"
		if vars.EdgeOS == "darwin" {
			scrapeHost = "edge"
			vmagentNetworkBlock = ""
		}
		vmagentConfig := fmt.Sprintf(`global:
  scrape_interval: 30s
%sscrape_configs:
  - job_name: edge-mist
    metrics_path: %s
    static_configs:
      - targets:
          - "%s:4242"
        labels:
          frameworks_mode: "edge"
          frameworks_node: %q
          frameworks_service: "mistserver"
  - job_name: edge-helmsman
    metrics_path: /metrics
    static_configs:
      - targets:
          - "%s:18007"
        labels:
          frameworks_mode: "edge"
          frameworks_node: %q
          frameworks_service: "helmsman"
`, edgeVMAgentExternalLabels(vars), mist.MetricsPath, scrapeHost, vars.NodeID, scrapeHost, vars.NodeID)
		out = append(out, EdgeRenderedFile{
			Path:      "vmagent-edge.yml",
			Content:   []byte(vmagentConfig),
			Mode:      0o644,
			WriteMode: EdgeWriteAlways,
		})
		// Loopback listener: with host networking anything else would
		// expose vmagent's control/metrics endpoint on the public edge
		// host. Nothing dials vmagent — it scrapes and remote-writes
		// outbound.
		vmagentServiceBlock = `  vmagent:
    image: victoriametrics/vmagent:v1.143.0
    container_name: frameworks-edge-vmagent
` + vmagentNetworkBlock + `    command:
      - -httpListenAddr=127.0.0.1:8429
      - -promscrape.config=/etc/frameworks/vmagent-edge.yml
      - -remoteWrite.maxDiskUsagePerURL=512MB
      - -remoteWrite.url={{TELEMETRY_URL}}
      - -remoteWrite.bearerTokenFile=/etc/frameworks/telemetry/token
    volumes:
      - ./vmagent-edge.yml:/etc/frameworks/vmagent-edge.yml:ro
      - ./telemetry:/etc/frameworks/telemetry:ro
    restart: unless-stopped
` + composelog.Block("    ") + `
`
	}

	// The enrollment token lives in its own write-once file so a fresh token
	// on re-render never changes .edge.env (compose recreates the helmsman
	// container on env changes; Foghorn ignores tokens for enrolled nodes).
	out = append(out, EdgeRenderedFile{
		Path:      ".edge-enroll.env",
		Content:   []byte("# Fill the enrollment token issued by FrameWorks\nEDGE_ENROLLMENT_TOKEN=" + vars.EnrollmentToken + "\n"),
		Mode:      0o600,
		WriteMode: EdgeWriteIfMissingOrOverwrite,
	})

	// Secrets stay out of the world-readable compose file: the container
	// loads them via this 0600 env file. Strictly write-once (even with
	// --overwrite) so re-renders never rotate a live MistServer password;
	// delete the file to rotate.
	if vars.Mode != "native" {
		out = append(out, EdgeRenderedFile{
			Path:      ".edge-secrets.env",
			Content:   []byte("# Shared MistServer controller password (Mist API account / helmsman API client).\n# Write-once: delete this file and re-run edge init to rotate.\nMIST_API_PASSWORD=" + vars.MistAPIPassword + "\n"),
			Mode:      0o600,
			WriteMode: EdgeWriteIfMissing,
		})
	}

	// Native mode renders the bootstrap Caddyfile on the host; the container
	// image bakes its own bootstrap (edge/rootfs) and helmsman owns the
	// activated config on the caddy_etc volume, so container mode renders
	// only compose + env.
	tplFiles := []struct{ in, out string }{
		{"edge/.edge.env.tmpl", ".edge.env"},
	}
	if vars.Mode == "native" {
		tplFiles = append(tplFiles, struct{ in, out string }{"edge/Caddyfile.tmpl", "Caddyfile"})
	} else {
		tplFiles = append([]struct{ in, out string }{
			{"edge/docker-compose.edge.yml.tmpl", "docker-compose.edge.yml"},
		}, tplFiles...)
	}
	// Only the macOS compose file carries baseline values; a Linux host gets
	// them from the host baseline.
	var baseline hostbaseline.Baseline
	if vars.Mode != "native" && vars.EdgeOS == "darwin" {
		loaded, err := hostbaseline.Load()
		if err != nil {
			return nil, err
		}
		baseline = loaded
	}
	for _, f := range tplFiles {
		b, err := edgeFS.ReadFile(f.in)
		if err != nil {
			return nil, err
		}
		content := string(b)
		content = strings.ReplaceAll(content, "{{NODE_ID}}", vars.NodeID)
		content = strings.ReplaceAll(content, "{{EDGE_DOMAIN}}", vars.EdgeDomain)
		content = strings.ReplaceAll(content, "{{ACME_EMAIL}}", vars.AcmeEmail)
		content = strings.ReplaceAll(content, "{{FOGHORN_GRPC_ADDR}}", vars.FoghornGRPCAddr)
		content = strings.ReplaceAll(content, "{{ENROLLMENT_TOKEN}}", vars.EnrollmentToken)
		content = strings.ReplaceAll(content, "{{GRPC_TLS_CA_PATH}}", vars.GRPCTLSCAPath)
		content = strings.ReplaceAll(content, "{{CERT_PATH}}", vars.CertPath)
		content = strings.ReplaceAll(content, "{{KEY_PATH}}", vars.KeyPath)
		content = strings.ReplaceAll(content, "{{HELMSMAN_UPSTREAM}}", vars.HelmsmanUpstream)
		content = strings.ReplaceAll(content, "{{MIST_UPSTREAM}}", vars.MistUpstream)
		content = strings.ReplaceAll(content, "{{CADDY_ADMIN_ADDR}}", vars.CaddyAdminAddr)
		content = strings.ReplaceAll(content, "{{CADDY_ADMIN_ENV_BLOCK}}", caddyAdminEnvBlock(vars))
		content = strings.ReplaceAll(content, "{{CADDY_METRICS_SITE}}", caddyMetricsSite(vars))
		content = strings.ReplaceAll(content, "{{SITE_ADDRESS}}", vars.SiteAddress)
		content = strings.ReplaceAll(content, "{{DEPLOY_MODE}}", vars.Mode)
		content = strings.ReplaceAll(content, "{{MIST_ONNX_PROFILE}}", vars.ONNXProfile)
		content = strings.ReplaceAll(content, "{{RELAY_TRUSTED_CIDR}}", vars.RelayTrustedCIDR)
		content = strings.ReplaceAll(content, "{{MIST_API_PASSWORD}}", vars.MistAPIPassword)
		content = strings.ReplaceAll(content, "{{EDGE_IMAGE}}", vars.EdgeImage)
		content = strings.ReplaceAll(content, "{{EDGE_ACCELERATOR_BLOCK}}", edgeAcceleratorBlock(vars.ONNXProfile, vars.ONNXDRIDevice, vars.ONNXAccelDevice))
		content = strings.ReplaceAll(content, "{{EDGE_NETWORK_BLOCK}}", edgeNetworkBlock(vars.EdgeOS, baseline))
		content = strings.ReplaceAll(content, "{{EDGE_TUNING_SERVICE}}", edgeTuningService(vars.EdgeOS, baseline))
		content = strings.ReplaceAll(content, "{{CONTAINER_LOGGING}}", composelog.Block("    "))
		content = strings.ReplaceAll(content, "{{CHANDLER_UPSTREAM}}", vars.ChandlerUpstream)
		content = strings.ReplaceAll(content, "{{TELEMETRY_URL}}", vars.TelemetryURL)
		content = strings.ReplaceAll(content, "{{VMAGENT_EDGE_SERVICE}}", vmagentServiceBlock)
		content = strings.ReplaceAll(content, "{{TELEMETRY_TOKEN}}", vars.TelemetryToken)
		content = strings.ReplaceAll(content, "{{STORAGE_CAPACITY_BLOCK}}", storageCapacityBlock(vars))
		content = strings.ReplaceAll(content, "{{HELMSMAN_BIND_ADDR}}", helmsmanBindAddr(vars))
		if vars.CertPath != "" && vars.KeyPath != "" {
			content = strings.ReplaceAll(content, "{{TLS_DIRECTIVE}}", fmt.Sprintf("tls %s %s", vars.CertPath, vars.KeyPath))
		} else {
			content = strings.ReplaceAll(content, "{{TLS_DIRECTIVE}}", "")
		}
		out = append(out, EdgeRenderedFile{
			Path:      f.out,
			Content:   []byte(content),
			Mode:      0o644,
			WriteMode: EdgeWriteOverwriteCheck,
		})
	}

	if err := validateEdgeHelmsmanEnv(vars.Mode, out); err != nil {
		return nil, err
	}
	return out, nil
}

// WriteEdgeTemplates writes edge stack templates into the target directory.
// It will not overwrite existing files unless overwrite is true.
func WriteEdgeTemplates(targetDir string, vars EdgeVars, overwrite bool) error {
	files, err := RenderEdgeTemplates(vars)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	for _, f := range files {
		outPath := filepath.Join(targetDir, f.Path)
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return err
		}
		switch f.WriteMode {
		case EdgeWriteAlways:
			if err := os.WriteFile(outPath, f.Content, f.Mode); err != nil {
				return err
			}
		case EdgeWriteIfMissingOrOverwrite:
			if _, statErr := os.Stat(outPath); statErr != nil || overwrite {
				if err := os.WriteFile(outPath, f.Content, f.Mode); err != nil {
					return err
				}
			}
		case EdgeWriteIfMissing:
			if _, statErr := os.Stat(outPath); statErr != nil {
				if err := os.WriteFile(outPath, f.Content, f.Mode); err != nil {
					return err
				}
			}
		case EdgeWriteOverwriteCheck:
			if _, statErr := os.Stat(outPath); statErr == nil && !overwrite {
				return fmt.Errorf("file exists: %s (use overwrite)", outPath)
			}
			if err := os.WriteFile(outPath, f.Content, f.Mode); err != nil {
				return err
			}
		}
	}
	return nil
}
