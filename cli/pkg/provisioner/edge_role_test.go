package provisioner

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"frameworks/cli/internal/configschema"
	"frameworks/cli/internal/templates"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"

	fwversion "github.com/Livepeer-FrameWorks/monorepo/pkg/version"
)

func TestEdgeCapabilityEnv(t *testing.T) {
	t.Run("empty_returns_nil_map", func(t *testing.T) {
		got, err := edgeCapabilityEnv(nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			t.Fatalf("got %v, want nil", got)
		}
	})

	t.Run("unsupported_capability_rejected", func(t *testing.T) {
		if _, err := edgeCapabilityEnv([]string{"ingest", "bogus"}); err == nil {
			t.Fatal("expected error for unsupported capability")
		}
	})

	t.Run("enables_selected_and_lowercases", func(t *testing.T) {
		// Mixed case + whitespace must normalize; unlisted caps stay false.
		got, err := edgeCapabilityEnv([]string{"ingest", " Storage "})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := map[string]bool{
			"edge_cap_ingest":     true,
			"edge_cap_storage":    true,
			"edge_cap_edge":       false,
			"edge_cap_processing": false,
		}
		for k, w := range want {
			if got[k] != w {
				t.Errorf("%s = %v, want %v", k, got[k], w)
			}
		}
	})
}

func TestEdgeRoleVarsPassHelmsmanEnvContract(t *testing.T) {
	restore := stubEdgeManifest(t)
	defer restore()
	vars, err := edgeRoleVars(&EdgeProvisionConfig{
		Mode:    "container",
		Version: "vtest",
		NodeID:  "edge-eu-1",
	}, "linux", "amd64")
	if err != nil {
		t.Fatalf("edgeRoleVars returned error: %v", err)
	}
	schema, err := configschema.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	required, ok := vars["edge_helmsman_required_env"].([]string)
	if !ok || len(required) == 0 || !slices.Equal(required, schema.RequiredEnv("helmsman")) {
		t.Fatalf("edge_helmsman_required_env = %#v, want schema %v", vars["edge_helmsman_required_env"], schema.RequiredEnv("helmsman"))
	}
	imageEnv, ok := vars["edge_image_env"].(map[string]string)
	if !ok || !maps.Equal(imageEnv, templates.EdgeImageEnv()) {
		t.Fatalf("edge_image_env = %#v, want %v", vars["edge_image_env"], templates.EdgeImageEnv())
	}
	if vars["edge_manage_docker"] != false {
		t.Fatal("edge installation must reuse the Docker runtime checked by preflight, not replace its package provider")
	}
}

// The role stamps this CLI's release into the provisioned-config marker
// Helmsman reports, so doctor can list edges rendered by an older CLI.
func TestEdgeRoleVarsCarryCLIVersionForConfigMarker(t *testing.T) {
	restore := stubEdgeManifest(t)
	defer restore()
	prev := fwversion.Version
	fwversion.Version = "v9.8.7"
	defer func() { fwversion.Version = prev }()
	vars, err := edgeRoleVars(&EdgeProvisionConfig{Mode: "container", Version: "vtest", NodeID: "edge-eu-1"}, "linux", "amd64")
	if err != nil {
		t.Fatalf("edgeRoleVars returned error: %v", err)
	}
	if vars["edge_cli_version"] != "v9.8.7" {
		t.Fatalf("edge_cli_version = %#v, want v9.8.7", vars["edge_cli_version"])
	}
	want, digestErr := EdgeRenderDigest()
	if got, ok := vars["edge_config_render_digest"]; digestErr == nil && got != want || digestErr != nil && ok {
		t.Fatalf("edge_config_render_digest = %#v, want %q (digest error: %v)", got, want, digestErr)
	}
}

func TestEdgeRoleVarsPrivateTelemetryResolution(t *testing.T) {
	restore := stubEdgeManifest(t)
	defer restore()
	vars, err := edgeRoleVarsFrom(&EdgeProvisionConfig{
		Mode:             "container",
		Version:          "vtest",
		TelemetryURL:     "https://telemetry.media-eu.example.com/api/v1/write",
		TelemetryAddress: "192.168.10.17",
	}, "linux", "amd64", edgeTelemetryTestSources())
	if err != nil {
		t.Fatalf("edgeRoleVars returned error: %v", err)
	}
	want := []map[string]string{{"hostname": "telemetry.media-eu.example.com", "address": "192.168.10.17"}}
	if got := vars["edge_host_pins"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("edge_host_pins = %#v, want %#v", got, want)
	}
}

func TestEdgeRoleVarsHostPins(t *testing.T) {
	restore := stubEdgeManifest(t)
	defer restore()
	vars, err := edgeRoleVarsFrom(&EdgeProvisionConfig{
		Mode:             "native",
		Version:          "vtest",
		TelemetryURL:     "https://telemetry.staging-media-us.example.com/api/v1/write",
		TelemetryAddress: "192.168.10.20",
		HostPins: map[string]string{
			"foghorn.staging-media-us.example.com":           "192.168.10.20",
			"livepeer-gateway.fw-stg-us-1.infra.example.com": "192.168.10.20",
		},
	}, "linux", "amd64", edgeTelemetryTestSources())
	if err != nil {
		t.Fatalf("edgeRoleVars returned error: %v", err)
	}
	want := []map[string]string{
		{"hostname": "foghorn.staging-media-us.example.com", "address": "192.168.10.20"},
		{"hostname": "livepeer-gateway.fw-stg-us-1.infra.example.com", "address": "192.168.10.20"},
		{"hostname": "telemetry.staging-media-us.example.com", "address": "192.168.10.20"},
	}
	if got := vars["edge_host_pins"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("edge_host_pins = %#v, want %#v", got, want)
	}

	if _, err := edgeRoleVarsFrom(&EdgeProvisionConfig{
		Mode:     "native",
		Version:  "vtest",
		HostPins: map[string]string{"foghorn.example.com": "not-an-ip"},
	}, "linux", "amd64", edgeTelemetryTestSources()); err == nil {
		t.Fatal("a host pin without an IP address was accepted")
	}
}

func TestEdgeRoleVarsNoHostPins(t *testing.T) {
	restore := stubEdgeManifest(t)
	defer restore()
	vars, err := edgeRoleVarsFrom(&EdgeProvisionConfig{Mode: "native", Version: "vtest"}, "linux", "amd64", edgeTelemetryTestSources())
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := vars["edge_host_pins"].([]map[string]string); !ok || len(got) != 0 {
		t.Fatalf("edge_host_pins = %#v, want an empty list so the role removes stale pins", vars["edge_host_pins"])
	}
}

func edgeTelemetryTestSources() edgeRoleSources {
	return edgeRoleSources{
		manifest: func(string) (*gitops.Manifest, error) { return edgeRenderFixtureManifest(), nil },
		infraArtifact: func(name, arch, _ string) (*gitops.Artifact, error) {
			return &gitops.Artifact{Arch: arch, URL: "https://artifacts.example.invalid/" + name + ".tar.gz", Checksum: "sha256:" + name}, nil
		},
	}
}

func TestEdgeRoleVarsResolveHostExporterForLinuxTelemetry(t *testing.T) {
	for _, mode := range []string{"container", "native"} {
		t.Run(mode, func(t *testing.T) {
			config := edgeRenderFixtureConfig(mode)
			config.TelemetryURL = "https://telemetry.example.invalid/api/v1/write"
			vars, err := edgeRoleVarsFrom(config, "linux", "amd64", edgeTelemetryTestSources())
			if err != nil {
				t.Fatal(err)
			}
			if vars["edge_node_exporter_artifact_url"] != "https://artifacts.example.invalid/node-exporter.tar.gz" || vars["edge_node_exporter_artifact_checksum"] != "sha256:node-exporter" || vars["edge_node_exporter_port"] != NodeExporterPort {
				t.Fatalf("%s telemetry cannot provision its pinned host exporter: %#v / %#v / %#v", mode, vars["edge_node_exporter_artifact_url"], vars["edge_node_exporter_artifact_checksum"], vars["edge_node_exporter_port"])
			}
			if mode == "container" {
				if _, ok := vars["edge_vmagent_artifact_url"]; ok {
					t.Fatal("container telemetry unexpectedly installs a native vmagent")
				}
			}
		})
	}
}

func TestEdgeRoleVarsPrivateTelemetryRequiresHTTPSURL(t *testing.T) {
	restore := stubEdgeManifest(t)
	defer restore()
	_, err := edgeRoleVars(&EdgeProvisionConfig{
		Mode:             "container",
		Version:          "vtest",
		TelemetryURL:     "http://telemetry.media-eu.example.com/api/v1/write",
		TelemetryAddress: "192.168.10.17",
	}, "linux", "amd64")
	if err == nil {
		t.Fatal("expected private telemetry resolution with an HTTP URL to fail")
	}
}

// The Ansible render paths receive every Foghorn instance of the cell. The
// edge role writes this one variable into edge.env for the container and
// hands it to the Helmsman role for native installs.
func TestEdgeRoleVarsRenderEveryFoghornInstance(t *testing.T) {
	restore := stubEdgeManifest(t)
	defer restore()
	const addrs = "192.168.10.17:18029,192.168.10.18:18029,192.168.10.19:18029"
	vars, err := edgeRoleVars(&EdgeProvisionConfig{
		Mode:            "container",
		Version:         "vtest",
		NodeID:          "edge-eu-1",
		FoghornGRPCAddr: addrs,
	}, "linux", "amd64")
	if err != nil {
		t.Fatalf("edgeRoleVars returned error: %v", err)
	}
	if got := vars["edge_foghorn_grpc_addr"]; got != addrs {
		t.Fatalf("edge_foghorn_grpc_addr = %#v, want %q", got, addrs)
	}
}

func TestEdgeRoleVarsCarryOpenVINODeviceAvailability(t *testing.T) {
	for _, devices := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
		config := edgeRenderFixtureConfig("container")
		config.onnxDRIDevice, config.onnxAccelDevice = devices[0], devices[1]
		vars, err := edgeRoleVarsFrom(config, "linux", "amd64", edgeTelemetryTestSources())
		if err != nil {
			t.Fatal(err)
		}
		if vars["edge_mistserver_onnx_dri_device"] != devices[0] || vars["edge_mistserver_onnx_accel_device"] != devices[1] {
			t.Fatalf("device availability %v lost in role variables: %v", devices, vars)
		}
	}
}

func TestEdgeDNSProvision(t *testing.T) {
	defer stubEdgeManifest(t)()
	cfg := &EdgeProvisionConfig{Mode: "container", Version: "vtest", NodeID: "edge-eu-1"}
	vars, err := edgeRoleVars(cfg, "linux", "amd64")
	if err != nil || vars["node_tuning_dns"] != nil {
		t.Fatalf("unconfigured edge DNS: %v, %v", vars["node_tuning_dns"], err)
	}
	cfg.DNS = &inventory.HostDNS{Interface: "eth0", Servers: []string{"9.9.9.9", "1.1.1.1"}}
	vars, err = edgeRoleVars(cfg, "linux", "amd64")
	policy, ok := vars["node_tuning_dns"].(inventory.HostDNS)
	if err != nil || !ok || policy.Interface != cfg.DNS.Interface || !slices.Equal(policy.Servers, cfg.DNS.Servers) {
		t.Fatalf("configured edge DNS: %v, %v", policy, err)
	}
}
