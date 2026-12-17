package provisioner

import (
	"context"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	"gopkg.in/yaml.v3"
)

func TestNodeTuningRoleVarsRenderReservedPorts(t *testing.T) {
	vars, err := nodeTuningRoleVars(context.Background(), inventory.Host{}, ServiceConfig{Metadata: map[string]any{
		"profile":        "core",
		"reserved_ports": []int{51821, 18006},
	}}, RoleBuildHelpers{})
	if err != nil {
		t.Fatal(err)
	}
	if got := vars["node_tuning_reserved_ports"]; got != "18006,51821" {
		t.Fatalf("node_tuning_reserved_ports = %#v, want \"18006,51821\"", got)
	}

	vars, err = nodeTuningRoleVars(context.Background(), inventory.Host{}, ServiceConfig{Metadata: map[string]any{"profile": "edge"}}, RoleBuildHelpers{})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := vars["node_tuning_reserved_ports"]; !ok || got != "" {
		t.Fatalf("a host with nothing to reserve renders node_tuning_reserved_ports = %#v (present %v), want an explicit empty list", got, ok)
	}
}

func TestManagedDNSRoleOwnership(t *testing.T) {
	core := readRepoFile(t, testRolesDir+"node_tuning/tasks/resolved.yml")
	edge := readRepoFile(t, testRolesDir+"edge/tasks/host_baseline.yml")
	for _, want := range []string{"frameworks.infra.host_dns:", "node_tuning_dns_enabled", "node_tuning_dns_servers", "node_tuning_dns_fallback_servers"} {
		if !strings.Contains(core, want) {
			t.Errorf("node_tuning lacks %q", want)
		}
	}
	if strings.Contains(edge, "frameworks.infra.edge_link_dns") || !strings.Contains(edge, "node_tuning_dns_enabled:") {
		t.Error("edges must use the shared node_tuning resolver policy")
	}
}

func TestNodeTuningHostDNSOverride(t *testing.T) {
	dns := &inventory.HostDNS{Servers: []string{"quad9", "192.0.2.2"}}
	vars, err := nodeTuningRoleVars(t.Context(), inventory.Host{DNS: dns}, ServiceConfig{}, RoleBuildHelpers{})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := vars["node_tuning_dns"].(inventory.HostDNS)
	if !ok || len(got.Servers) != 2 || got.Servers[0] != "9.9.9.9" || dns.Servers[0] != "quad9" || got.Servers[1] != "192.0.2.2" || got.FallbackServers != nil {
		t.Fatalf("unexpected DNS override: %#v", got)
	}
}

func TestNodeTuningContainerSysctlScope(t *testing.T) {
	var defaults struct {
		Core       map[string]any `yaml:"node_tuning_sysctl_core"`
		Exceptions []string       `yaml:"node_tuning_container_runtime_sysctl_exceptions"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+"node_tuning/defaults/main.yml")), &defaults); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"fs.file-max", "vm.swappiness", "kernel.pid_max"} {
		if _, ok := defaults.Core[key]; !ok {
			t.Errorf("missing host baseline for %s", key)
		}
		if !slices.Contains(defaults.Exceptions, key) {
			t.Errorf("privileged container can change the host's %s", key)
		}
	}
	for _, key := range []string{"net.core.somaxconn", "net.ipv4.ip_local_port_range", "net.ipv4.tcp_max_syn_backlog"} {
		if slices.Contains(defaults.Exceptions, key) {
			t.Errorf("missing container runtime check for %s", key)
		}
	}
}
