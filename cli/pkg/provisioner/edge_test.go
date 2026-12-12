package provisioner

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/cli/internal/templates"
	"frameworks/cli/pkg/gitops"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/maintenance"
)

func TestEdgeProvisionConfig_PrimaryDomain(t *testing.T) {
	tests := []struct {
		name       string
		poolDomain string
		nodeDomain string
		want       string
	}{
		{"node takes precedence", "edge.example.com", "edge-1.example.com", "edge-1.example.com"},
		{"falls back to pool domain", "edge.example.com", "", "edge.example.com"},
		{"trims domains", " edge.example.com ", " edge-1.example.com ", "edge-1.example.com"},
		{"both empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := EdgeProvisionConfig{PoolDomain: tt.poolDomain, NodeDomain: tt.nodeDomain}
			if got := c.primaryDomain(); got != tt.want {
				t.Errorf("primaryDomain() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEdgeProvisionConfig_VerificationDomain(t *testing.T) {
	tests := []struct {
		name       string
		poolDomain string
		nodeDomain string
		want       string
	}{
		{"node takes precedence", "edge.example.com", "edge-1.example.com", "edge-1.example.com"},
		{"falls back to pool domain", "edge.example.com", "", "edge.example.com"},
		{"both empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := EdgeProvisionConfig{PoolDomain: tt.poolDomain, NodeDomain: tt.nodeDomain}
			if got := c.verificationDomain(); got != tt.want {
				t.Errorf("verificationDomain() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEdgeProvisionConfig_RequireEnrollmentToken(t *testing.T) {
	tests := []struct {
		name string
		cfg  EdgeProvisionConfig
		want bool
	}{
		{"present", EdgeProvisionConfig{EnrollmentToken: "tok"}, false},
		{"trims whitespace", EdgeProvisionConfig{EnrollmentToken: " tok "}, false},
		{"missing", EdgeProvisionConfig{}, true},
		{"blank", EdgeProvisionConfig{EnrollmentToken: " \t\n"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.requireEnrollmentToken()
			if got := err != nil; got != tt.want {
				t.Errorf("requireEnrollmentToken() error = %v, want error %v", err, tt.want)
			}
		})
	}
}

func TestEdgeProvisionConfig_ResolvedMode(t *testing.T) {
	tests := []struct {
		name string
		mode string
		want string
	}{
		{"explicit container", "container", "container"},
		{"legacy docker alias", "docker", "container"},
		{"explicit native", "native", "native"},
		{"empty defaults to container", "", "container"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := EdgeProvisionConfig{Mode: tt.mode}
			if got := c.resolvedMode(); got != tt.want {
				t.Errorf("resolvedMode() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestListenerPIDsSubset(t *testing.T) {
	listeners := `LISTEN 0 16384 *:443 *:* users:(("caddy",pid=328964,fd=8))
LISTEN 0 16384 *:80 *:* users:(("caddy",pid=328964,fd=7))`
	if !listenerPIDsSubset(listeners, map[string]struct{}{"328964": {}}) {
		t.Fatal("expected listener PIDs to be owned by frameworks-caddy")
	}
	if listenerPIDsSubset(listeners, map[string]struct{}{"1": {}}) {
		t.Fatal("unexpectedly accepted an unrelated PID")
	}
	if listenerPIDsSubset("LISTEN *:443", map[string]struct{}{"328964": {}}) {
		t.Fatal("unexpectedly accepted output without pid data")
	}
}

func TestDarwinListenersAllDockerManaged(t *testing.T) {
	t.Parallel()
	// lsof truncates COMMAND to 9 chars: com.docker.backend → "com.docke".
	allDocker := `COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME
com.docke  1234 marco   88u  IPv6 0x1      0t0  TCP *:http (LISTEN)
com.docke  1234 marco   89u  IPv6 0x2      0t0  TCP *:https (LISTEN)`
	if !darwinListenersAllDockerManaged(allDocker) {
		t.Fatal("expected all-docker listener set to be accepted")
	}
	mixed := `COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME
com.docke  1234 marco   88u  IPv6 0x1      0t0  TCP *:http (LISTEN)
nginx       555 root    12u  IPv4 0x3      0t0  TCP *:https (LISTEN)`
	if darwinListenersAllDockerManaged(mixed) {
		t.Fatal("mixed ownership must not be accepted")
	}
	if darwinListenersAllDockerManaged("") {
		t.Fatal("empty output must not be accepted")
	}
}

func TestListenerLooksDockerManaged(t *testing.T) {
	if !listenerLooksDockerManaged(`users:(("docker-proxy",pid=123,fd=4))`) {
		t.Fatal("expected docker-proxy listener to be classified as docker managed")
	}
	if listenerLooksDockerManaged(`users:(("caddy",pid=123,fd=4))`) {
		t.Fatal("unexpectedly classified native caddy listener as docker managed")
	}
}

func TestVerifyEdgeTLSDoesNotDependOnHealthRoute(t *testing.T) {
	routeHit := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		routeHit = true
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
	}))
	defer server.Close()

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	if err := VerifyEdgeTLS("127.0.0.1", server.Listener.Addr().String(), 100*time.Millisecond, roots); err != nil {
		t.Fatalf("VerifyEdgeTLS returned error: %v", err)
	}
	if routeHit {
		t.Fatal("VerifyEdgeTLS made an HTTP request instead of stopping after certificate validation")
	}
}

func TestVerifyEdgeTLSResolvesSSHAddressAndRetainsServerIdentity(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	probe := filepath.Join(bin, "ssh-args")
	t.Setenv("FRAMEWORKS_TLS_TEST_SSH_PROBE", probe)
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FRAMEWORKS_TLS_TEST_SSH_PROBE\"\nprintf 'hostname 127.0.0.1\\n'\n"
	if writeErr := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o700); writeErr != nil {
		t.Fatal(writeErr)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	address := net.JoinHostPort("qa-user@qa-edge-alias.invalid", port)
	if verifyErr := VerifyEdgeTLS("127.0.0.1", address, time.Second, roots); verifyErr != nil {
		t.Fatalf("SSH alias must reach its configured host: %v", verifyErr)
	}
	args, err := os.ReadFile(probe)
	if err != nil || !strings.Contains(string(args), "qa-user@qa-edge-alias.invalid") {
		t.Fatalf("SSH configuration was not consulted: %q, %v", args, err)
	}
	if verifyErr := VerifyEdgeTLS("wrong-identity.invalid", address, time.Second, roots); verifyErr == nil {
		t.Fatal("resolving the transport address must not change the verified certificate identity")
	}
}

func TestSetEdgeComponentVersionVarRejectsControlCharacters(t *testing.T) {
	t.Parallel()

	vars := map[string]any{}
	if err := setEdgeComponentVersionVar(vars, "edge_helmsman_version", "v1.2.3\nEXTRA=1"); err == nil {
		t.Fatal("setEdgeComponentVersionVar accepted multiline version")
	}
}

// stubEdgeManifest swaps fetchEdgeManifestFn for a canned manifest carrying
// the pinned edge image, so edgeRoleVars tests run without network access.
func stubEdgeManifest(t *testing.T) func() {
	t.Helper()
	prev := fetchEdgeManifestFn
	fetchEdgeManifestFn = func(string) (*gitops.Manifest, error) {
		return &gitops.Manifest{
			PlatformVersion: "vtest",
			Services: []gitops.ServiceEntry{
				{
					Name:           "edge",
					ServiceVersion: "vtest",
					Image:          "livepeerframeworks/frameworks-edge:vtest",
					Digest:         "sha256:0000000000000000000000000000000000000000000000000000000000000000",
				},
				{
					Name:           "helmsman",
					ServiceVersion: "vtest",
					Image:          "livepeerframeworks/frameworks-helmsman:vtest",
					Digest:         "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				},
			},
			NativeBinaries: []gitops.NativeBinary{
				{Name: "helmsman", Artifacts: []gitops.Artifact{{Arch: "linux-amd64", File: "h.tar.gz", URL: "https://example.test/h.tar.gz", Checksum: "sha256:aa"}}},
			},
		}, nil
	}
	return func() { fetchEdgeManifestFn = prev }
}

// TestEdgeRoleVarsNativeToleratesManifestWithoutEdgeImage pins that native
// provisioning keeps working against release manifests that predate the
// single-image container mode (no services: edge entry) — the edge image is
// container-only metadata.
func TestEdgeRoleVarsNativeToleratesManifestWithoutEdgeImage(t *testing.T) {
	prev := fetchEdgeManifestFn
	fetchEdgeManifestFn = func(string) (*gitops.Manifest, error) {
		return &gitops.Manifest{
			PlatformVersion: "vtest",
			Services: []gitops.ServiceEntry{
				{
					Name:           "helmsman",
					ServiceVersion: "vtest",
					Image:          "livepeerframeworks/frameworks-helmsman:vtest",
					Digest:         "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				},
			},
			NativeBinaries: []gitops.NativeBinary{
				{Name: "helmsman", Artifacts: []gitops.Artifact{{Arch: "linux-amd64", File: "h.tar.gz", URL: "https://example.test/h.tar.gz", Checksum: "sha256:aa"}}},
			},
			ExternalDependencies: []gitops.ExternalDependency{
				{Name: "mistserver", ReleaseTag: "m1", Binaries: []gitops.ExternalBinary{
					{Name: "mistserver-linux-amd64-m1.tar.gz", URL: "https://example.test/m.tar.gz", Checksum: "sha256:bb"},
					{Name: "mistserver-linux-amd64-debug-m1.tar.gz", URL: "https://example.test/md.tar.gz", Checksum: "sha256:bc"},
				}},
			},
			Infrastructure: []gitops.InfrastructureEntry{
				{Name: "caddy", Version: "2.11.3", Artifacts: []gitops.Artifact{{Arch: "linux-amd64", File: "c.tar.gz", URL: "https://example.test/c.tar.gz", Checksum: "sha512:cc"}}},
			},
		}, nil
	}
	defer func() { fetchEdgeManifestFn = prev }()

	vars, err := edgeRoleVars(&EdgeProvisionConfig{
		Mode:      "native",
		Version:   "vtest",
		NodeID:    "edge-native-1",
		ClusterID: "media-eu-1",
		Region:    "eu-west",
	}, "linux", "amd64")
	if err != nil {
		t.Fatalf("edgeRoleVars returned error: %v", err)
	}
	if img, ok := vars["edge_image"]; ok && img != "livepeerframeworks/frameworks-edge:latest" {
		t.Fatalf("native mode must not resolve a manifest edge image; got %#v", img)
	}
	// vmagent-edge.yml.j2 stamps these as the cluster and region labels.
	if got := vars["edge_cluster_id"]; got != "media-eu-1" {
		t.Fatalf("edge_cluster_id = %#v, want media-eu-1", got)
	}
	if got := vars["edge_region"]; got != "eu-west" {
		t.Fatalf("edge_region = %#v, want eu-west", got)
	}
	// Native Caddy serves the page the edge image seeds, so both edge
	// layouts show the same maintenance page.
	encoded, _ := vars["edge_maintenance_html_b64"].(string)
	page, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(page) == 0 || !bytes.Equal(page, maintenance.HTML) {
		t.Fatalf("edge_maintenance_html_b64 does not decode to pkg/maintenance's page (err=%v, %d bytes)", err, len(page))
	}
}

func TestEdgeRoleVarsCapacityControls(t *testing.T) {
	restore := stubEdgeManifest(t)
	defer restore()
	vars, err := edgeRoleVars(&EdgeProvisionConfig{
		Mode:          "container",
		Version:       "vtest",
		NodeID:        "edge-eu-1",
		Capabilities:  []string{"edge", "storage"},
		MaxTranscodes: 4,
		StorageBytes:  500 * 1000 * 1000 * 1000,
	}, "linux", "amd64")
	if err != nil {
		t.Fatalf("edgeRoleVars returned error: %v", err)
	}
	if got, exists := vars["edge_bandwidth_limit_bytes_per_sec"]; exists {
		t.Fatalf("provisioning still renders API-owned bandwidth: %#v", got)
	}
	if got := vars["edge_max_transcodes"]; got != 4 {
		t.Fatalf("edge_max_transcodes = %#v, want 4", got)
	}
	if got := vars["edge_storage_capacity_bytes"]; got != uint64(500000000000) {
		t.Fatalf("edge_storage_capacity_bytes = %#v, want 500000000000", got)
	}
	if got := vars["edge_cap_ingest"]; got != false {
		t.Fatalf("edge_cap_ingest = %#v, want false", got)
	}
	if got := vars["edge_cap_edge"]; got != true {
		t.Fatalf("edge_cap_edge = %#v, want true", got)
	}
	if got := vars["edge_cap_storage"]; got != true {
		t.Fatalf("edge_cap_storage = %#v, want true", got)
	}
	if got := vars["edge_cap_processing"]; got != false {
		t.Fatalf("edge_cap_processing = %#v, want false", got)
	}
}

func TestNativeVMAgentUnitDoesNotTemplateRestartIntoBearerTokenPath(t *testing.T) {
	content := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/edge/tasks/install-native-linux-vmagent.yml")
	if strings.Contains(content, "bearerTokenFile=/etc/frameworks/telemetry/token{% endif %}") {
		t.Fatal("vmagent bearer token flag must not end at an inline Jinja block; Ansible trim_blocks can concatenate Restart=always into the file path")
	}
	if !strings.Contains(content, "edge_vmagent_bearer_token_arg: >-") ||
		!strings.Contains(content, "-remoteWrite.bearerTokenFile=/etc/frameworks/telemetry/token") ||
		!strings.Contains(content, "edge_existing_telemetry_token.stat.exists | default(false)") ||
		!strings.Contains(content, "-remoteWrite.url={{ edge_telemetry_url }}{{ edge_vmagent_bearer_token_arg }}") {
		t.Fatalf("vmagent unit should use new or preserved bearer tokens and append the flag variable in ExecStart:\n%s", content)
	}
}

func TestEdgeVMAgentRoleFilesUseStandardListenerPort(t *testing.T) {
	for _, path := range []string{
		"ansible/collections/ansible_collections/frameworks/infra/roles/edge/tasks/install-native-linux-vmagent.yml",
		"ansible/collections/ansible_collections/frameworks/infra/roles/edge/templates/compose.yml.j2",
	} {
		t.Run(path, func(t *testing.T) {
			content := readRepoFile(t, path)
			// Loopback-pinned: edge vmagent runs host-networked (or on a
			// host unit), so a wildcard listener would expose its
			// control/metrics endpoint on the public edge host.
			if !strings.Contains(content, "-httpListenAddr=127.0.0.1:8429") {
				t.Fatalf("edge vmagent role file should use loopback listener 127.0.0.1:8429:\n%s", content)
			}
			if strings.Contains(content, "-httpListenAddr=:8429") {
				t.Fatalf("edge vmagent role file must not bind all interfaces:\n%s", content)
			}
			if strings.Contains(content, ":8430") {
				t.Fatalf("edge vmagent role file should not use retired listener :8430:\n%s", content)
			}
			if !strings.Contains(content, "-remoteWrite.maxDiskUsagePerURL=512MB") {
				t.Fatalf("edge vmagent role file must cap its remote-write buffer at 512MB:\n%s", content)
			}
		})
	}
}

// The templates package is still used by `edge init` for operators who
// render the compose/env/Caddyfile locally before running the role against
// their own host. These tests pin the bootstrap shape so renames don't
// silently drop fields from that local-render path.

func TestWriteEdgeTemplates_ContainerMode(t *testing.T) {
	tmpDir := t.TempDir()
	vars := templates.EdgeVars{
		NodeID:          "test-node",
		EdgeDomain:      "edge-1.example.com",
		SiteAddress:     "edge-1.example.com",
		AcmeEmail:       "ops@example.com",
		FoghornGRPCAddr: "foghorn.example.com:18008",
		EnrollmentToken: "tok-abc",
		Mode:            "container",
	}

	if err := templates.WriteEdgeTemplates(tmpDir, vars, true); err != nil {
		t.Fatalf("WriteEdgeTemplates failed: %v", err)
	}

	for _, f := range []string{"docker-compose.edge.yml", ".edge.env"} {
		path := filepath.Join(tmpDir, f)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Errorf("expected file %s to exist", f)
		}
	}
	// The bootstrap Caddyfile is baked into the edge image; container mode
	// renders none on the host.
	if _, err := os.Stat(filepath.Join(tmpDir, "Caddyfile")); err == nil {
		t.Error("container mode should not render a host-side Caddyfile")
	}

	envContent, _ := os.ReadFile(filepath.Join(tmpDir, ".edge.env"))
	if !strings.Contains(string(envContent), "DEPLOY_MODE=container") {
		t.Error(".edge.env should contain DEPLOY_MODE=container")
	}

	composeContent, err := os.ReadFile(filepath.Join(tmpDir, "docker-compose.edge.yml"))
	if err != nil {
		t.Fatalf("failed to read docker-compose.edge.yml: %v", err)
	}
	compose := string(composeContent)
	if !strings.Contains(compose, "container_name: frameworks-edge") {
		t.Error("container compose should run the single frameworks-edge container")
	}
	if !strings.Contains(compose, "network_mode: host") {
		t.Error("linux container compose should use host networking")
	}
}

func TestWriteEdgeTemplates_ContainerModeDefaultsEdgeImage(t *testing.T) {
	tmpDir := t.TempDir()
	vars := templates.EdgeVars{Mode: "container", NodeID: "edge-1", EdgeDomain: "edge-1.example.com", FoghornGRPCAddr: "foghorn.example.com:18008"}

	if err := templates.WriteEdgeTemplates(tmpDir, vars, true); err != nil {
		t.Fatalf("WriteEdgeTemplates failed: %v", err)
	}

	composeContent, err := os.ReadFile(filepath.Join(tmpDir, "docker-compose.edge.yml"))
	if err != nil {
		t.Fatalf("failed to read docker-compose.edge.yml: %v", err)
	}
	if !strings.Contains(string(composeContent), "image: livepeerframeworks/frameworks-edge:latest") {
		t.Error("container compose should default to the edge image for local edge init")
	}
}

func TestWriteEdgeTemplates_NativeMode(t *testing.T) {
	tmpDir := t.TempDir()
	vars := templates.EdgeVars{
		NodeID:          "test-node",
		EdgeDomain:      "edge-1.example.com",
		SiteAddress:     "edge-1.example.com",
		AcmeEmail:       "ops@example.com",
		FoghornGRPCAddr: "foghorn.example.com:18008",
		EnrollmentToken: "tok-abc",
		Mode:            "native",
	}

	if err := templates.WriteEdgeTemplates(tmpDir, vars, true); err != nil {
		t.Fatalf("WriteEdgeTemplates failed: %v", err)
	}

	composePath := filepath.Join(tmpDir, "docker-compose.edge.yml")
	if _, err := os.Stat(composePath); !os.IsNotExist(err) {
		t.Error("docker-compose.edge.yml should NOT exist in native mode")
	}

	for _, f := range []string{"Caddyfile", ".edge.env"} {
		path := filepath.Join(tmpDir, f)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Errorf("expected file %s to exist in native mode", f)
		}
	}

	caddyfile, err := os.ReadFile(filepath.Join(tmpDir, "Caddyfile"))
	if err != nil {
		t.Fatalf("failed to read Caddyfile: %v", err)
	}
	content := string(caddyfile)
	if !strings.Contains(content, "tls internal") {
		t.Error("Bootstrap Caddyfile should contain 'tls internal'")
	}
	if !strings.Contains(content, "edge-1.example.com:443") {
		t.Error("Bootstrap Caddyfile should bind HTTPS to EDGE_DOMAIN so Caddy can issue an SNI certificate")
	}
	if strings.Contains(content, "/webhooks") || strings.Contains(content, "18007") {
		t.Error("Bootstrap Caddyfile must not route public requests to Helmsman's unauthenticated Mist trigger handlers")
	}
	if !strings.Contains(content, "admin unix//run/caddy/admin.sock|0660") || strings.Contains(content, "admin localhost:2019") {
		t.Error("Bootstrap Caddyfile should serve the native admin API on the unix socket, not on TCP")
	}
	if !strings.Contains(content, "http://127.0.0.1:2019 {\n  bind 127.0.0.1\n  handle /metrics {\n    metrics\n  }\n  respond 404\n}") {
		t.Errorf("Bootstrap Caddyfile should serve only metrics on 127.0.0.1:2019:\n%s", content)
	}
	if !strings.Contains(content, "handle /health") || !strings.Contains(content, `respond "ok" 200`) {
		t.Error("Bootstrap Caddyfile should expose a 200 /health endpoint")
	}

	envContent, _ := os.ReadFile(filepath.Join(tmpDir, ".edge.env"))
	if !strings.Contains(string(envContent), "DEPLOY_MODE=native") {
		t.Error(".edge.env should contain DEPLOY_MODE=native")
	}
	if !strings.Contains(string(envContent), "\nCADDY_ADMIN_SOCKET=/run/caddy/admin.sock\n") {
		t.Error(".edge.env should point native Helmsman at the Caddy admin socket")
	}
}

func TestWriteEdgeTemplates_BootstrapCaddyfile(t *testing.T) {
	tmpDir := t.TempDir()
	// Only native mode renders the bootstrap Caddyfile on the host.
	vars := templates.EdgeVars{
		NodeID:          "edge-1",
		FoghornGRPCAddr: "foghorn.example.com:18008",
		EdgeDomain:      "edge-1.example.com",
		SiteAddress:     "edge-1.example.com",
		AcmeEmail:       "ops@example.com",
		Mode:            "native",
	}

	if err := templates.WriteEdgeTemplates(tmpDir, vars, true); err != nil {
		t.Fatalf("WriteEdgeTemplates failed: %v", err)
	}

	caddyfile, _ := os.ReadFile(filepath.Join(tmpDir, "Caddyfile"))
	content := string(caddyfile)
	if !strings.Contains(content, "tls internal") {
		t.Error("Bootstrap Caddyfile should use 'tls internal'")
	}
	if !strings.Contains(content, "edge-1.example.com:443") {
		t.Error("Bootstrap Caddyfile should bind HTTPS to EDGE_DOMAIN so Caddy can issue an SNI certificate")
	}
	if strings.Contains(content, "tls /etc") {
		t.Error("Bootstrap Caddyfile should NOT contain file-based TLS directive")
	}
	if !strings.Contains(content, "handle /health") || !strings.Contains(content, `respond "ok" 200`) {
		t.Error("Bootstrap Caddyfile should expose a 200 /health endpoint")
	}
	if !strings.Contains(content, "503") {
		t.Error("Bootstrap Caddyfile should serve 503")
	}
}

func TestParseUnameOutput(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantOS   string
		wantArch string
		wantErr  bool
	}{
		{"linux amd64", "Linux x86_64", "linux", "amd64", false},
		{"linux arm64 aarch64", "Linux aarch64", "linux", "arm64", false},
		{"linux arm64 native", "Linux arm64", "linux", "arm64", false},
		{"linux armv7l", "Linux armv7l", "linux", "arm", false},
		{"trailing newline", "Linux x86_64\n", "linux", "amd64", false},
		{"leading whitespace", "  Linux x86_64  ", "linux", "amd64", false},
		{"empty", "", "", "", true},
		{"single field", "Linux", "", "", true},
		{"three fields", "Linux x86_64 extra", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			osName, arch, err := ParseUnameOutput(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseUnameOutput() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if osName != tt.wantOS {
				t.Errorf("ParseUnameOutput() osName = %q, want %q", osName, tt.wantOS)
			}
			if arch != tt.wantArch {
				t.Errorf("ParseUnameOutput() arch = %q, want %q", arch, tt.wantArch)
			}
		})
	}
}

func TestEdgeExternalImagePinsDigest(t *testing.T) {
	manifest := &gitops.Manifest{
		ExternalDependencies: []gitops.ExternalDependency{{
			Name:   "mistserver",
			Image:  "ghcr.io/livepeer-frameworks/mistserver:development-c97caf1",
			Digest: "sha256:abc123",
		}},
	}

	got, err := edgeExternalImage(manifest, "mistserver")
	if err != nil {
		t.Fatalf("edgeExternalImage returned error: %v", err)
	}
	want := "ghcr.io/livepeer-frameworks/mistserver:development-c97caf1@sha256:abc123"
	if got != want {
		t.Fatalf("edgeExternalImage = %q, want %q", got, want)
	}
}

func TestEdgeCaddyBinaryPrefersInfrastructureEntry(t *testing.T) {
	manifest := &gitops.Manifest{
		Infrastructure: []gitops.InfrastructureEntry{{
			Name:    "caddy",
			Version: "2.8.4",
			Image:   "caddy:2.8.4",
			Digest:  "sha256:226d1f059b75399fe19182893c7184591c07b97afc8dfcf44eeb80c9a77a530f",
			Artifacts: []gitops.Artifact{
				{Arch: "linux-amd64", URL: "https://example.test/caddy_linux_amd64.tar.gz", Checksum: "sha512:b8bec15d"},
				{Arch: "linux-arm64", URL: "https://example.test/caddy_linux_arm64.tar.gz", Checksum: "sha512:5466234b"},
			},
		}},
	}

	url, checksum, err := edgeCaddyBinary(manifest, "linux-amd64", "linux", "amd64")
	if err != nil {
		t.Fatalf("edgeCaddyBinary returned error: %v", err)
	}
	if url != "https://example.test/caddy_linux_amd64.tar.gz" {
		t.Fatalf("url = %q", url)
	}
	if checksum != "sha512:b8bec15d" {
		t.Fatalf("checksum = %q", checksum)
	}
}

func TestEdgeExternalBinaryMatchesMistServerReleaseAssetName(t *testing.T) {
	manifest := &gitops.Manifest{
		ExternalDependencies: []gitops.ExternalDependency{{
			Name: "mistserver",
			Binaries: []gitops.ExternalBinary{
				{Name: "docker-tag.txt", URL: "https://example.test/docker-tag.txt"},
				{Name: "mistserver-darwin-arm64-development-c97caf1.tar.gz", URL: "https://example.test/darwin.tar.gz"},
				{Name: "mistserver-linux-amd64-debug-development-c97caf1.tar.gz", URL: "https://example.test/linux-amd64-debug.tar.gz", Checksum: "sha256:def"},
				{Name: "mistserver-linux-amd64-onnx-cuda-development-c97caf1.tar.gz", URL: "https://example.test/linux-amd64-cuda.tar.gz", Checksum: "sha256:cuda"},
				{Name: "mistserver-linux-amd64-development-c97caf1.tar.gz", URL: "https://example.test/linux-amd64.tar.gz", Checksum: "sha256:abc"},
				{Name: "mistserver-linux-arm64-development-c97caf1.tar.gz", URL: "https://example.test/linux-arm64.tar.gz"},
			},
		}},
	}

	url, checksum, err := edgeExternalBinary(manifest, "mistserver", "linux-amd64")
	if err != nil {
		t.Fatalf("edgeExternalBinary returned error: %v", err)
	}
	if url != "https://example.test/linux-amd64.tar.gz" {
		t.Fatalf("url = %q", url)
	}
	if checksum != "sha256:abc" {
		t.Fatalf("checksum = %q", checksum)
	}
}

func TestEdgeVariantResolversUseExactProfilePins(t *testing.T) {
	manifest := &gitops.Manifest{
		Services: []gitops.ServiceEntry{{
			Name: "edge",
			Variants: map[string]gitops.ServiceVariant{
				"cuda": {Image: "ghcr.io/example/edge:v1-onnx-cuda", Digest: "sha256:edgecuda"},
			},
		}},
		ExternalDependencies: []gitops.ExternalDependency{{
			Name:       "mistserver",
			ReleaseTag: "mist-v1",
			ReleaseIndex: &gitops.ExternalReleaseIndex{
				Schema:     "mistserver.release/v1",
				ReleaseTag: "mist-v1",
				Profiles: map[string]gitops.ExternalProfile{
					"cuda": {
						Platforms: map[string]gitops.ExternalPlatform{
							"linux/amd64": {
								Host:     gitops.ExternalHost{PackageManager: "apt", SystemPackages: []string{"ffmpeg", "libcjson1"}},
								Artifact: &gitops.ExternalBinary{Name: "mist-cuda.tar.gz", URL: "https://example.test/mist-cuda.tar.gz", Checksum: "sha256:mistcuda"},
							},
						},
					},
				},
			},
		}},
	}

	image, err := edgeServiceVariantImage(manifest, "edge", "cuda")
	if err != nil {
		t.Fatal(err)
	}
	if image != "ghcr.io/example/edge:v1-onnx-cuda@sha256:edgecuda" {
		t.Fatalf("image = %q", image)
	}
	url, checksum, host, err := edgeExternalVariantBinary(manifest, "mistserver", "linux-amd64", "cuda")
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://example.test/mist-cuda.tar.gz" || checksum != "sha256:mistcuda" {
		t.Fatalf("artifact = %q %q", url, checksum)
	}
	if len(host.SystemPackages) != 2 || host.SystemPackages[1] != "libcjson1" {
		t.Fatalf("packages = %#v", host.SystemPackages)
	}
	if host.PackageManager != "apt" {
		t.Fatalf("package manager = %q, want apt", host.PackageManager)
	}
}

func TestEdgeExternalDebugBinaryMatchesMistServerDebugAssetName(t *testing.T) {
	manifest := &gitops.Manifest{
		ExternalDependencies: []gitops.ExternalDependency{{
			Name: "mistserver",
			Binaries: []gitops.ExternalBinary{
				{Name: "mistserver-linux-amd64-v0.2.13.tar.gz", URL: "https://example.test/linux-amd64.tar.gz", Checksum: "sha256:runtime"},
				{Name: "mistserver-linux-amd64-debug-v0.2.13.tar.gz", URL: "https://example.test/linux-amd64-debug.tar.gz", Checksum: "sha256:debug"},
			},
		}},
	}

	url, checksum, err := edgeExternalDebugBinary(manifest, "mistserver", "linux-amd64")
	if err != nil {
		t.Fatalf("edgeExternalDebugBinary returned error: %v", err)
	}
	if url != "https://example.test/linux-amd64-debug.tar.gz" {
		t.Fatalf("url = %q", url)
	}
	if checksum != "sha256:debug" {
		t.Fatalf("checksum = %q", checksum)
	}
}
