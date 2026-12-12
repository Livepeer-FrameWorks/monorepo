package cmd

import (
	"slices"
	"testing"

	"frameworks/cli/pkg/inventory"
)

func TestHostInventoryJoinsObservedPlatformAndContainersEvenWithPartialCoverage(t *testing.T) {
	output := `@@fw-host-inventory
@@platform
FW_PLATFORM_OS=Darwin
FW_PLATFORM_RELEASE=26.2
FW_PLATFORM_ARCH=arm64
@@containers
status observed
/frameworks-edge livepeerframeworks/frameworks-edge@sha256:pin sha256:local-id running
@@unsupported Darwin
`
	host := parseHostInventoryProbe(output)
	if host.Error == "" || host.Platform == nil || host.Platform.Architecture != "arm64" {
		t.Fatalf("expected partial Darwin coverage with platform facts: %+v", host)
	}
	if host.ContainerStatus != "observed" || len(host.Containers) != 1 || host.Containers[0].ImageID != "sha256:local-id" {
		t.Fatalf("missing observed container identity: %+v", host)
	}
}

func TestHostInventoryJoinsEdgePlacementsAcrossContainerAndNativeModes(t *testing.T) {
	report := hostInventoryReport{Hosts: []hostInventory{{Name: "native", Edge: true}}}
	targets := []diagnoseHost{
		{Name: "native", Edge: true, EdgeMode: "native", Host: inventory.Host{Cluster: "eu"}},
		{Name: "container", Edge: true, EdgeMode: "container", Host: inventory.Host{Cluster: "eu"}},
		{Name: "us", Edge: true, EdgeMode: "native", Host: inventory.Host{Cluster: "us"}},
	}
	addHostInventoryPlacements(t.Context(), &report, &inventory.Manifest{}, targets)
	if got := report.Hosts[0].Placements; len(got) != 1 || !slices.Equal(got[0].Peers, []string{"container"}) {
		t.Fatalf("edge placement should find peers in its cell regardless of mode: %+v", got)
	}
}
