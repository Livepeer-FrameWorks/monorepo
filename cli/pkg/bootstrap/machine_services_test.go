package bootstrap

import (
	"slices"
	"testing"

	"frameworks/cli/pkg/inventory"

	"gopkg.in/yaml.v3"
)

func machineServicesOf(t *testing.T, m *inventory.Manifest) map[string][]string {
	t.Helper()
	derived, err := Derive(m, DeriveOptions{SharedEnv: map[string]string{"ACME_EMAIL": "ops@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, machine := range derived.MachineServices {
		out[machine.NodeID] = machine.Services
	}
	return out
}

func meshManifest() *inventory.Manifest {
	m := minimalManifest()
	host := m.Hosts["core-eu-1"]
	host.Name, host.WireguardIP, host.ExternalIP = "core-eu-2", "10.99.0.2", "203.0.113.11"
	m.Hosts["core-eu-2"] = host
	host.Name, host.WireguardIP, host.ExternalIP = "db-eu-1", "10.99.0.3", "203.0.113.12"
	m.Hosts["db-eu-1"] = host
	native := func(hosts ...string) inventory.ServiceConfig {
		return inventory.ServiceConfig{Enabled: true, Mode: "native", Hosts: hosts}
	}
	foghorn := native("core-eu-2")
	foghorn.Deploy = "foghorn"
	off := native("core-eu-2")
	off.Enabled = false
	m.Services = map[string]inventory.ServiceConfig{
		"quartermaster": {Enabled: true, Mode: "native", Host: "core-eu-1"},
		"commodore":     native("core-eu-1", "core-eu-2"),
		"foghorn-eu":    foghorn,
		"purser":        off,
		"custom-tool":   native("core-eu-1"),
	}
	m.Interfaces = map[string]inventory.ServiceConfig{"chartroom": {Enabled: true, Mode: "docker", Host: "core-eu-1"}}
	m.Observability = map[string]inventory.ServiceConfig{"grafana": native("core-eu-1")}
	return m
}

func TestDeriveMachineServicesListsThePlatformServicesOfEveryMeshMachine(t *testing.T) {
	want := map[string][]string{
		"core-eu-1": {"chartroom", "commodore", "privateer", "quartermaster"},
		"core-eu-2": {"commodore", "foghorn", "privateer"},
		"db-eu-1":   {"privateer"},
	}
	got := machineServicesOf(t, meshManifest())
	if len(got) != len(want) {
		t.Fatalf("machine services = %v, want %v", got, want)
	}
	for node, services := range want {
		if !slices.Equal(got[node], services) {
			t.Errorf("%s runs %v, want %v", node, got[node], services)
		}
	}
}

// Quartermaster sees a container on its own host at the container's address, so
// it cannot tell that the call came from the machine.
func TestDeriveMachineServicesLeavesOutAMachineQuartermasterCannotRecognize(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*inventory.Manifest)
		listed bool
	}{
		"registering service in a container beside Quartermaster": {func(m *inventory.Manifest) {
			m.Services["commodore"] = inventory.ServiceConfig{Enabled: true, Mode: "docker", Host: "core-eu-1"}
		}, false},
		"container without a mode": {func(m *inventory.Manifest) {
			m.Services["commodore"] = inventory.ServiceConfig{Enabled: true, Host: "core-eu-1"}
		}, false},
		"Quartermaster in a container": {func(m *inventory.Manifest) {
			m.Services["quartermaster"] = inventory.ServiceConfig{Enabled: true, Mode: "docker", Host: "core-eu-1"}
		}, false},
		"container on another machine": {func(m *inventory.Manifest) {
			m.Services["purser"] = inventory.ServiceConfig{Enabled: true, Mode: "docker", Host: "core-eu-2"}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := meshManifest()
			tc.change(m)
			got := machineServicesOf(t, m)
			if _, listed := got["core-eu-1"]; listed != tc.listed {
				t.Fatalf("Quartermaster's machine listed = %v, want %v", listed, tc.listed)
			}
			if _, listed := got["core-eu-2"]; !listed {
				t.Fatal("the other machine lost its list")
			}
		})
	}
}

func TestDeriveMachineServicesNeedsTheMesh(t *testing.T) {
	m := meshManifest()
	m.WireGuard.Enabled = false
	if got := machineServicesOf(t, m); len(got) != 0 {
		t.Fatalf("machine services without a mesh = %v", got)
	}
	m = meshManifest()
	host := m.Hosts["core-eu-2"]
	host.WireguardIP = ""
	m.Hosts["core-eu-2"] = host
	if _, listed := machineServicesOf(t, m)["core-eu-2"]; listed {
		t.Fatal("a machine without a mesh address got a list")
	}
}

// Quartermaster releases that do not know the list decode quartermaster:
// strictly, so it is a top-level section.
func TestRenderedMachineServicesAreATopLevelSection(t *testing.T) {
	derived, err := Derive(meshManifest(), DeriveOptions{SharedEnv: map[string]string{"ACME_EMAIL": "ops@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := Render(derived, nil, &DefaultResolver{})
	if err != nil {
		t.Fatal(err)
	}
	body, err := yaml.Marshal(rendered)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]yaml.Node
	if err := yaml.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	section, ok := top["machine_services"]
	if !ok {
		t.Fatalf("no machine_services section:\n%s", body)
	}
	var machines []map[string]any
	if err := section.Decode(&machines); err != nil || len(machines) != 3 || machines[0]["node_id"] != "core-eu-1" || machines[0]["services"] == nil {
		t.Fatalf("machine_services = %v (%v)", machines, err)
	}
}
