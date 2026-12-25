package cmd

import (
	"slices"
	"testing"

	"frameworks/cli/pkg/bootstrap"
	"frameworks/cli/pkg/inventory"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

// The mesh agent asks for a certificate for every service it is told to expect,
// and Navigator refuses one that is not on the machine's list.
func TestMachineServicesCoverEveryExpectedCertificate(t *testing.T) {
	manifest := &inventory.Manifest{Type: "cluster", Profile: "test", RootDomain: "example.com",
		WireGuard: &inventory.WireGuardConfig{Enabled: true, MeshCIDR: "10.88.0.0/16"},
		Hosts:     map[string]inventory.Host{"core-1": {ExternalIP: "203.0.113.2", WireguardIP: "10.88.0.2", WireguardPublicKey: "key"}},
		Services:  map[string]inventory.ServiceConfig{},
	}
	for id := range servicedefs.Services {
		if servicedefs.IsPlatformService(id) {
			manifest.Services[id] = inventory.ServiceConfig{Enabled: true, Mode: "native", Host: "core-1"}
		}
	}
	expected := internalGRPCLeafServicesForHost(manifest, "core-1")
	if len(expected) < 10 {
		t.Fatalf("expected certificates = %v", expected)
	}
	derived, err := bootstrap.Derive(manifest, bootstrap.DeriveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(derived.MachineServices) != 1 {
		t.Fatalf("machine services = %+v", derived.MachineServices)
	}
	for _, service := range expected {
		if !slices.Contains(derived.MachineServices[0].Services, service) {
			t.Errorf("%s needs a certificate and is not on the machine's list", service)
		}
	}
}
