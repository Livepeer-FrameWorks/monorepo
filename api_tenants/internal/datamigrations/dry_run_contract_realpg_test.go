//go:build schema_verify

package datamigrations

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/datamigratetest"
	_ "github.com/lib/pq"
)

// Every migration the Quartermaster binary registers previews inside the
// read-only transaction of `data-migrations run <id> --dry-run`, reports the
// seeded work, and leaves every Quartermaster row as it was.
func TestEveryQuartermasterDataMigrationDryRunIsReadOnly_RealPG(t *testing.T) {
	db := datamigratetest.StartPostgres(t, "quartermaster")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const (
		officialTenant = "11111111-1111-4111-8111-1111111111e1"
		ownerTenant    = "11111111-1111-4111-8111-1111111111e2"
	)
	for _, seed := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, is_platform_official, is_active)
VALUES ('dry-run-official', 'Dry run official', 'edge', 'https://official.example.test', true, true)`, nil},
		// quartermaster_cluster_access_provenance_v0_3_0: a tenant on its official
		// cluster without a grant, and a private-cluster owner whose grant has
		// unknown provenance.
		{`INSERT INTO quartermaster.tenants (id, name, deployment_tier, official_cluster_id, is_active, billing_entitlements_observed_at)
VALUES ($1, 'Dry run official', 'free', 'dry-run-official', true, NOW())`, []any{officialTenant}},
		// quartermaster_tenant_dns_entitlements_v0_3_0: a tenant whose DNS grants
		// were never observed, after Purser's handoff receipt.
		{`INSERT INTO quartermaster.tenants (id, name, deployment_tier, is_active, billing_entitlements_observed_at)
VALUES ($1, 'Dry run owner', 'production', true, 'epoch')`, []any{ownerTenant}},
		{`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id, is_platform_official, is_active)
VALUES ('dry-run-private', 'Dry run private', 'edge', 'https://private.example.test', $1, false, true)`, []any{ownerTenant}},
		{`INSERT INTO quartermaster.tenant_cluster_access (tenant_id, cluster_id, access_source) VALUES ($1, 'dry-run-private', 'unknown')`, []any{ownerTenant}},
		{`INSERT INTO quartermaster.billing_entitlement_handoffs (handoff_key, subscription_count) VALUES ($1, 1)`, []any{tenantDNSEntitlementHandoffKey}},
	} {
		if _, err := db.ExecContext(ctx, seed.query, seed.args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, seed.query)
		}
	}

	t.Cleanup(datamigrate.ReplaceRegistryForTest())
	Register()

	datamigratetest.AssertEveryDryRunReadOnly(ctx, t, db, "quartermaster", []string{"quartermaster"}, map[string]datamigratetest.Expectation{
		ClusterAccessProvenanceID: datamigratetest.ExpectChanged,
		NodeIdentityKeysID:        datamigratetest.ExpectReadOnly,
		TenantDNSEntitlementsID:   datamigratetest.ExpectChanged,
	})
}
