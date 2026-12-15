package cmd

import (
	"context"
	"slices"
	"testing"

	"frameworks/cli/pkg/inventory"
	pkgdatabase "github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

func TestDoctorCapabilitiesSkipDisabledEngines(t *testing.T) {
	manifest := &inventory.Manifest{Infrastructure: inventory.InfrastructureConfig{
		Postgres:   &inventory.PostgresConfig{},
		ClickHouse: &inventory.ClickHouseConfig{},
	}}
	postgres := doctorPostgresCapabilities(context.Background(), nil, manifest, inventory.Host{}, "", "v0.3.10")
	if !postgres.OK || postgres.Status != "healthy" {
		t.Fatalf("disabled Postgres result = %+v", postgres)
	}
	clickhouse := doctorClickHouseCapabilities(context.Background(), nil, manifest, nil, "v0.3.10")
	if !clickhouse.OK || clickhouse.Status != "healthy" {
		t.Fatalf("disabled ClickHouse result = %+v", clickhouse)
	}
}

func TestDoctorCapabilitiesRespectTargetRelease(t *testing.T) {
	t.Parallel()

	before := doctorCapabilitiesForVersion("periscope-ingest", pkgdatabase.EngineClickHouse, "v0.3.10")
	if len(before) != 2 {
		t.Fatalf("v0.3.10 ClickHouse capabilities = %d, want 2", len(before))
	}
	for _, version := range []string{"v0.3.11", "v0.3.12"} {
		shipped := doctorCapabilitiesForVersion("periscope-ingest", pkgdatabase.EngineClickHouse, version)
		if len(shipped) != 3 {
			t.Fatalf("shipped %s ClickHouse capabilities = %d, want 3", version, len(shipped))
		}
		if observer := doctorCapabilitiesForVersion("network-observer", pkgdatabase.EnginePostgres, version); len(observer) != 0 {
			t.Fatalf("unshipped observer capabilities applied to %s: %#v", version, observer)
		}
	}
	current := doctorCapabilitiesForVersion("periscope-ingest", pkgdatabase.EngineClickHouse, "v0.3.13")
	if len(current) != 4 {
		t.Fatalf("v0.3.13 ClickHouse capabilities = %d, want 4", len(current))
	}
	// Staging v0.3.13-rc3: a release candidate carries its release's
	// migrations, so the doctor must check that release's capabilities too.
	if rc := doctorCapabilitiesForVersion("periscope-ingest", pkgdatabase.EngineClickHouse, "v0.3.13-rc3"); len(rc) != 4 {
		t.Fatalf("v0.3.13-rc3 ClickHouse capabilities = %d, want 4", len(rc))
	}
	for _, name := range []string{"domain event projections", "network observations and snapshot rollups"} {
		if !slices.ContainsFunc(current, func(capability pkgdatabase.Capability) bool { return capability.Name == name }) {
			t.Errorf("v0.3.13 ClickHouse capabilities lack %q", name)
		}
	}
}

// Production v0.3.18 has no lookout.platform_issues; a v0.3.19 CLI's doctor
// must not probe it there, and must once the platform runs v0.3.19.
func TestDoctorCapabilitiesSkipLookoutPlatformIssuesBeforeV0319(t *testing.T) {
	t.Parallel()

	has := func(version string) bool {
		return slices.ContainsFunc(doctorCapabilitiesForVersion("lookout", pkgdatabase.EnginePostgres, version), func(c pkgdatabase.Capability) bool {
			return c.Name == "public platform issue publications"
		})
	}
	if has("v0.3.18") {
		t.Fatal("doctor probes lookout.platform_issues on a v0.3.18 platform")
	}
	if !has("v0.3.19") || !has("v0.3.19-rc5") {
		t.Fatal("doctor skips lookout.platform_issues on a v0.3.19 platform")
	}
}
