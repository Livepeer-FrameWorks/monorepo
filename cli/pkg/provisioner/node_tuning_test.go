package provisioner

import (
	"context"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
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
