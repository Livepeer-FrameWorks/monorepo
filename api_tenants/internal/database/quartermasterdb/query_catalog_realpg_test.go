//go:build schema_verify

package quartermasterdb

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	_ "github.com/lib/pq"
)

func TestGeneratedQueryCatalogPrepares_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	prepareQuartermasterQueryCatalog(t, db)
	assertHealthCandidatesChooseOneActiveAssignment(t, db)
	assertGatewayDiscoverySeparatesAssignmentFromAuthOwner(t, db)
	assertTenantErasureFindsOwnedInfrastructure(t, db)
}

func TestGeneratedQueryCatalogPrepares_RealYugabyte(t *testing.T) {
	db := startQuartermasterQueryCatalogRealYugabyte(t)
	prepareQuartermasterQueryCatalog(t, db)
	assertHealthCandidatesChooseOneActiveAssignment(t, db)
	assertGatewayDiscoverySeparatesAssignmentFromAuthOwner(t, db)
	assertTenantErasureFindsOwnedInfrastructure(t, db)
}

// An account keeps a cluster that runs or that another account can use, and a
// node that was not retired or evicted.
func assertTenantErasureFindsOwnedInfrastructure(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	const owner, guest = "77777777-7777-4777-8777-777777777771", "77777777-7777-4777-8777-777777777772"
	for _, statement := range []string{
		`INSERT INTO quartermaster.tenants (id, name) VALUES ('` + owner + `', 'Owner'), ('` + guest + `', 'Guest')`,
		`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id, is_active) VALUES
			('erase-active', 'A', 'edge', 'https://ea.example.com', '` + owner + `', true),
			('erase-idle', 'I', 'edge', 'https://ei.example.com', '` + owner + `', false),
			('erase-shared', 'S', 'edge', 'https://es.example.com', '` + owner + `', false),
			('erase-foreign', 'F', 'edge', 'https://ef.example.com', '` + guest + `', true)`,
		`INSERT INTO quartermaster.tenant_cluster_access (tenant_id, cluster_id, access_source) VALUES ('` + owner + `', 'erase-idle', 'owner'), ('` + guest + `', 'erase-shared', 'private_invite')`,
		`INSERT INTO quartermaster.infrastructure_nodes (node_id, cluster_id, node_name, node_type, status) VALUES
			('erase-offline', 'erase-idle', 'erase-offline', 'edge', 'offline'), ('erase-retired', 'erase-idle', 'erase-retired', 'edge', 'retired'),
			('erase-evicted', 'erase-idle', 'erase-evicted', 'edge', 'evicted'), ('erase-guest', 'erase-foreign', 'erase-guest', 'edge', 'active')`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	clusters, err := New(db).ListTenantErasureClusters(ctx, owner)
	if err != nil || len(clusters) != 2 || clusters[0].ClusterID != "erase-active" || clusters[0].OtherTenants != 0 || clusters[1].ClusterID != "erase-shared" || clusters[1].OtherTenants != 1 {
		t.Fatalf("clusters = %+v, %v", clusters, err)
	}
	nodes, err := New(db).ListTenantErasureNodes(ctx, owner)
	if err != nil || len(nodes) != 1 || nodes[0].NodeID != "erase-offline" || nodes[0].ClusterID != "erase-idle" {
		t.Fatalf("nodes = %+v, %v", nodes, err)
	}
}

func assertHealthCandidatesChooseOneActiveAssignment(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	for _, statement := range []string{
		`INSERT INTO quartermaster.services (service_id, name, plane, type, protocol) VALUES ('audit-poller', 'Audit poller', 'control', 'api', 'http')`,
		`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url) VALUES ('audit-a', 'A', 'edge', 'https://a.example.com'), ('audit-b', 'B', 'edge', 'https://b.example.com'), ('audit-c', 'C', 'edge', 'https://c.example.com')`,
		`INSERT INTO quartermaster.service_instances (instance_id, cluster_id, service_id, status, port) VALUES ('audit-assigned', 'audit-c', 'audit-poller', 'running', 18000), ('audit-unassigned', 'audit-c', 'audit-poller', 'running', 18000)`,
		`INSERT INTO quartermaster.service_cluster_assignments (service_instance_id, cluster_id, is_active) SELECT i.id, c.cluster_id, c.cluster_id <> 'audit-a' FROM quartermaster.service_instances i CROSS JOIN quartermaster.infrastructure_clusters c WHERE i.instance_id = 'audit-assigned' AND c.cluster_id IN ('audit-a', 'audit-b', 'audit-c')`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	check := func(instance, cluster, baseURL string, seen map[string]bool) {
		t.Helper()
		if seen[instance] {
			t.Fatal("poll candidate duplicated by multiple assignments")
		}
		seen[instance] = true
		wantCluster, wantURL := "", ""
		if instance == "audit-assigned" {
			wantCluster, wantURL = "audit-b", "https://b.example.com"
		}
		if cluster != wantCluster || baseURL != wantURL {
			t.Fatalf("instance %s picked %s/%s", instance, cluster, baseURL)
		}
	}
	q := New(db)
	httpRows, err := q.ListHealthPollCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, row := range httpRows {
		if row.ServiceID == "audit-poller" {
			check(row.InstanceID, row.AssignedClusterID, row.AssignedBaseUrl, seen)
		}
	}
	if len(seen) != 2 {
		t.Fatal("HTTP health poll lost an unassigned instance")
	}
	grpcRows, err := q.ListGRPCHealthWatchCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen = map[string]bool{}
	for _, row := range grpcRows {
		if row.ServiceID == "audit-poller" {
			check(row.InstanceID, row.AssignedClusterID, row.AssignedBaseUrl, seen)
		}
	}
	if len(seen) != 2 {
		t.Fatal("gRPC health watch lost an unassigned instance")
	}
}

func TestCreateTenantRecordStartsWithObservedFailClosedDNSEntitlements_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	ctx := context.Background()
	createdAt := time.Now().UTC().Truncate(time.Microsecond)
	const tenantID = "11111111-1111-4111-8111-111111111121"
	if err := New(db).CreateTenantRecord(ctx, CreateTenantRecordParams{
		ID: tenantID, Name: "New tenant", Subdomain: sql.NullString{String: "new-tenant", Valid: true},
		DeploymentTier: sql.NullString{String: "free", Valid: true}, CreatedAt: createdAt,
	}); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	var subdomainEnabled, domainEnabled bool
	var observedAt time.Time
	if err := db.QueryRowContext(ctx, `SELECT custom_subdomain_enabled, custom_domain_enabled, billing_entitlements_observed_at FROM quartermaster.tenants WHERE id = $1::uuid`, tenantID).
		Scan(&subdomainEnabled, &domainEnabled, &observedAt); err != nil {
		t.Fatal(err)
	}
	if subdomainEnabled || domainEnabled || observedAt.Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("new tenant DNS state = subdomain:%v domain:%v observed:%s", subdomainEnabled, domainEnabled, observedAt)
	}
}

func TestDNSEntitlementExpandPreservesPaidAliasesUntilObservation_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	ctx := context.Background()
	const tenantID = "11111111-1111-4111-8111-111111111119"
	if _, err := db.ExecContext(ctx, `
		INSERT INTO quartermaster.tenants
			(id, name, deployment_tier, custom_subdomain_enabled, custom_domain_enabled,
			 billing_entitlements_observed_at, subdomain, custom_domain)
		VALUES ($1::uuid, 'Upgrade paid tenant', 'production', false, false, 'epoch',
		        'upgrade-paid', 'video.example.com')
	`, tenantID); err != nil {
		t.Fatalf("seed pre-upgrade tenant: %v", err)
	}
	migration, err := dbsql.Content.ReadFile("migrations/quartermaster/v0.3.0/expand/008_tenant_dns_entitlements.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := db.ExecContext(ctx, string(migration)); err != nil {
		t.Fatalf("apply migration: %v", err)
	}
	var subdomainEnabled, domainEnabled bool
	var observedAt time.Time
	if err := db.QueryRowContext(ctx, `
		SELECT custom_subdomain_enabled, custom_domain_enabled, billing_entitlements_observed_at
		FROM quartermaster.tenants WHERE id = $1::uuid
	`, tenantID).Scan(&subdomainEnabled, &domainEnabled, &observedAt); err != nil {
		t.Fatalf("read upgraded tenant: %v", err)
	}
	if subdomainEnabled || domainEnabled || !observedAt.Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("upgrade compatibility state subdomain=%v domain=%v observed=%s", subdomainEnabled, domainEnabled, observedAt)
	}
	const freeTenantID = "11111111-1111-4111-8111-111111111120"
	if _, err := db.ExecContext(ctx, `
		INSERT INTO quartermaster.tenants
			(id, name, deployment_tier, billing_entitlements_observed_at, subdomain)
		VALUES ($1::uuid, 'Upgrade free tenant', 'free', 'epoch', 'upgrade-free')
	`, freeTenantID); err != nil {
		t.Fatalf("seed free DNS compatibility tenant: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO quartermaster.infrastructure_clusters
			(cluster_id, cluster_name, cluster_type, base_url, cluster_class)
		VALUES ('dns-upgrade-cluster', 'DNS upgrade cluster', 'edge', 'https://dns-upgrade.example.com', 'platform_official')
	`); err != nil {
		t.Fatalf("seed DNS compatibility cluster: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO quartermaster.tenant_cluster_access
			(tenant_id, cluster_id, access_source, subscription_status, is_active)
		VALUES ($2::uuid, 'dns-upgrade-cluster', 'platform_tier', 'active', true),
		       ($1::uuid, 'dns-upgrade-cluster', 'platform_tier', 'active', true)
	`, freeTenantID, tenantID); err != nil {
		t.Fatalf("seed DNS compatibility access: %v", err)
	}
	aliased, err := New(db).ListAliasedTenantsForCluster(ctx, "dns-upgrade-cluster")
	if err != nil {
		t.Fatalf("list aliased tenants during epoch window: %v", err)
	}
	if len(aliased) != 1 || aliased[0].TenantID != tenantID {
		t.Fatalf("epoch TLS candidates = %+v, want paid tenant only", aliased)
	}
	rows, err := New(db).ListDesiredTenantAliases(ctx)
	if err != nil {
		t.Fatalf("list desired aliases: %v", err)
	}
	for _, row := range rows {
		if row.TenantID == tenantID {
			t.Fatal("never-observed upgrade row must not enter destructive alias backstop")
		}
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE quartermaster.tenants
		SET custom_subdomain_enabled = true, billing_entitlements_observed_at = NOW()
		WHERE id = $1::uuid
	`, tenantID); err != nil {
		t.Fatalf("observe paid DNS entitlement: %v", err)
	}
	rows, err = New(db).ListDesiredTenantAliases(ctx)
	if err != nil {
		t.Fatalf("list desired aliases after observation: %v", err)
	}
	foundDesired := false
	for _, row := range rows {
		if row.TenantID == tenantID && row.Want && len(row.ClusterIds) == 1 && row.ClusterIds[0] == "dns-upgrade-cluster" {
			foundDesired = true
		}
	}
	if !foundDesired {
		t.Fatal("real PostgreSQL backstop query did not expose observed paid alias intent")
	}
}

func TestListTenantEffectiveAccessUsesCanonicalActiveGrantPredicate_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	ctx := context.Background()
	const tenantID = "11111111-1111-4111-8111-111111111122"
	if _, err := db.ExecContext(ctx, `
		INSERT INTO quartermaster.tenants (id, name, subdomain)
		VALUES ($1::uuid, 'Effective access tenant', 'effective-access')
	`, tenantID); err != nil {
		t.Fatalf("seed effective access tenant: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO quartermaster.infrastructure_clusters
			(cluster_id, cluster_name, cluster_type, base_url, owner_tenant_id, cluster_class, is_active, allow_private_pull_sources)
		VALUES
			('access-eligible', 'Eligible', 'edge', 'https://eligible.example.com', NULL, 'third_party_marketplace', true, true),
			('access-owner', 'Owner', 'edge', 'https://owner.example.com', $1::uuid, 'tenant_private', true, true),
			('access-pending', 'Pending', 'edge', 'https://pending.example.com', NULL, 'third_party_marketplace', true, true),
			('access-expired', 'Expired', 'edge', 'https://expired.example.com', NULL, 'third_party_marketplace', true, true),
			('access-unknown', 'Unknown', 'edge', 'https://unknown.example.com', NULL, 'third_party_marketplace', true, true),
			('access-inactive-grant', 'Inactive grant', 'edge', 'https://inactive-grant.example.com', NULL, 'third_party_marketplace', true, true),
			('access-inactive-cluster', 'Inactive cluster', 'edge', 'https://inactive-cluster.example.com', NULL, 'third_party_marketplace', false, true)
	`, tenantID); err != nil {
		t.Fatalf("seed effective access clusters: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO quartermaster.tenant_cluster_access
			(tenant_id, cluster_id, access_source, subscription_status, is_active, expires_at)
		VALUES
			($1::uuid, 'access-eligible', 'marketplace_subscription', 'active', true, NULL),
			($1::uuid, 'access-owner', 'owner', 'active', true, NULL),
			($1::uuid, 'access-pending', 'marketplace_subscription', 'pending_approval', true, NULL),
			($1::uuid, 'access-expired', 'operator_override', 'active', true, NOW() - INTERVAL '1 minute'),
			($1::uuid, 'access-unknown', 'unknown', 'active', true, NULL),
			($1::uuid, 'access-inactive-grant', 'private_invite', 'active', false, NULL),
			($1::uuid, 'access-inactive-cluster', 'private_invite', 'active', true, NULL)
	`, tenantID); err != nil {
		t.Fatalf("seed effective access grants: %v", err)
	}

	rows, err := New(db).ListTenantEffectiveAccess(ctx, tenantID)
	if err != nil {
		t.Fatalf("list effective access: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("effective access rows = %+v, want eligible and owner only", rows)
	}
	want := map[string]bool{"access-eligible": true, "access-owner": true}
	for _, row := range rows {
		if !want[row.ClusterID] {
			t.Fatalf("ineligible cluster %q passed the effective-access predicate", row.ClusterID)
		}
		if !row.AllowPrivatePullSources {
			t.Fatalf("cluster %q lost pull-source capability metadata", row.ClusterID)
		}
		delete(want, row.ClusterID)
	}
	if len(want) != 0 {
		t.Fatalf("eligible clusters omitted: %v", want)
	}

	// A platform-official cluster with a customer class reports no private
	// sources, the same in both queries that feed grant comparison.
	if _, err := db.ExecContext(ctx, `UPDATE quartermaster.infrastructure_clusters SET is_platform_official = true WHERE cluster_id = 'access-owner'`); err != nil {
		t.Fatalf("make cluster contradict itself: %v", err)
	}
	effective, err := New(db).ListTenantEffectiveAccess(ctx, tenantID)
	if err != nil {
		t.Fatalf("list effective access: %v", err)
	}
	routing, err := New(db).ListTenantClusterRoutingPeers(ctx, tenantID)
	if err != nil {
		t.Fatalf("list routing peers: %v", err)
	}
	flags := map[string][]bool{}
	for _, row := range effective {
		flags[row.ClusterID] = append(flags[row.ClusterID], row.AllowPrivatePullSources)
	}
	for _, row := range routing {
		flags[row.ClusterID] = append(flags[row.ClusterID], row.AllowPrivatePullSources)
	}
	for id, wantFlag := range map[string]bool{"access-owner": false, "access-eligible": true} {
		if got := flags[id]; len(got) != 2 || got[0] != wantFlag || got[1] != wantFlag {
			t.Fatalf("%s flags = %v, want both %v", id, got, wantFlag)
		}
	}
	page, _, err := New(db).ListTenantClusterAccessPage(ctx, SimplePageFilter{ScopeID: tenantID, Limit: 20})
	if err != nil {
		t.Fatalf("list tenant cluster access: %v", err)
	}
	current := map[string]bool{}
	for _, row := range page {
		current[row.ClusterID] = row.AccessCurrent
		if row.ClusterID == "access-owner" && (row.OwnerTenantID != tenantID || row.ClusterClass != "tenant_private" || !row.IsPlatformOfficial) {
			t.Fatalf("access row lost its cluster facts: %+v", row)
		}
	}
	for id, wantCurrent := range map[string]bool{"access-owner": true, "access-eligible": true, "access-pending": false, "access-expired": false, "access-unknown": false} {
		if got, found := current[id]; !found || got != wantCurrent {
			t.Fatalf("%s current = %v (found=%v), want %v", id, got, found, wantCurrent)
		}
	}
}

func prepareQuartermasterQueryCatalog(t *testing.T, db *sql.DB) {
	t.Helper()
	queries := quartermasterGeneratedQueries(t)
	if len(queries) != 236 {
		t.Fatalf("found %d generated Quartermaster queries, want 236", len(queries))
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for index, query := range queries {
		name := fmt.Sprintf("quartermaster_contract_%d", index)
		if _, err := conn.ExecContext(ctx, "PREPARE "+name+" AS "+query.sql); err != nil {
			t.Fatalf("prepare %s from %s: %v\n%s", query.name, query.file, err, query.sql)
		}
		if _, err := conn.ExecContext(ctx, "DEALLOCATE "+name); err != nil {
			t.Fatalf("deallocate %s: %v", query.name, err)
		}
	}
}

func TestManualQueryAdapters_RealPG(t *testing.T) {
	db := startQuartermasterQueryCatalogRealPG(t)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := New(tx).DeferBootstrapNodeClusterConstraints(ctx); err != nil {
		t.Fatalf("defer node cluster constraints: %v", err)
	}
	const tenantID = "11111111-1111-1111-1111-111111111111"
	if _, err := tx.ExecContext(ctx, `INSERT INTO quartermaster.tenants (id, name) VALUES ($1::uuid, 'Contract tenant')`, tenantID); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	queries := New(tx)
	id, err := queries.EnqueueNavigatorTenantAlias(ctx, EnqueueNavigatorTenantAliasParams{
		TenantID: tenantID, Subdomain: "contract", Action: "ensure",
	})
	if err != nil {
		t.Fatalf("enqueue tenant alias: %v", err)
	}
	if err := queries.FailNavigatorTenantAliasOutbox(ctx, FailNavigatorTenantAliasOutboxParams{
		ID: id, LastError: "contract failure", RetryInterval: "250 milliseconds",
	}); err != nil {
		t.Fatalf("fail tenant alias: %v", err)
	}
	var attempts int
	var retryScheduled bool
	if err := tx.QueryRowContext(ctx, `
		SELECT attempts, next_retry_at IS NOT NULL
		FROM quartermaster.navigator_tenant_alias_outbox
		WHERE id = $1::uuid
	`, id).Scan(&attempts, &retryScheduled); err != nil {
		t.Fatalf("read failed tenant alias: %v", err)
	}
	if attempts != 1 || !retryScheduled {
		t.Fatalf("unexpected failed tenant alias: attempts=%d retry_scheduled=%v", attempts, retryScheduled)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO quartermaster.infrastructure_clusters
			(cluster_id, cluster_name, cluster_type, base_url, cluster_class)
		VALUES ('contract-cluster', 'Contract cluster', 'edge', 'https://contract.example.com', 'platform_official');
		INSERT INTO quartermaster.infrastructure_nodes
			(node_id, cluster_id, node_name, node_type, wireguard_ip)
		VALUES ('contract-node', 'contract-cluster', 'Contract node', 'edge', '10.44.0.2');
		INSERT INTO quartermaster.services
			(service_id, name, plane, type, protocol)
		VALUES ('contract-service', 'Contract service', 'control', 'contract-service', 'http');
	`); err != nil {
		t.Fatalf("seed service bootstrap adapter state: %v", err)
	}
	location, err := queries.GetNodeBootstrapLocation(ctx, "contract-node")
	if err != nil || location.ClusterID != "contract-cluster" || !location.NodeIP.Valid || location.NodeIP.String != "10.44.0.2" {
		t.Fatalf("unexpected node bootstrap location: %+v err=%v", location, err)
	}
	if written, err := queries.CreateBootstrappedServiceInstance(ctx, CreateBootstrappedServiceInstanceParams{
		InstanceID: "contract-instance", ClusterID: "contract-cluster", ServiceID: "contract-service",
		Protocol: "http", AdvertiseHost: "10.44.0.2", Version: "v1", Port: 8080,
	}); err != nil || !written {
		t.Fatalf("create bootstrapped service instance: written=%v err=%v", written, err)
	}
	metadata := `{"listener":"contract"}`
	if written, err := queries.UpdateBootstrappedServiceInstance(ctx, UpdateBootstrappedServiceInstanceParams{
		AdvertiseHost: "10.44.0.2", Version: "v2", Metadata: &metadata,
		Protocol: "http", Port: 8080,
		ID: mustServiceInstanceID(t, tx, "contract-instance"),
	}); err != nil || !written {
		t.Fatalf("update bootstrapped service instance: written=%v err=%v", written, err)
	}
	cleanup := StopDuplicateServiceInstancesParams{
		ServiceID: "contract-service", ClusterID: "contract-cluster", InstanceID: "contract-instance",
		AdvertiseHost: "10.44.0.2", Protocol: "http", Port: 8080,
	}
	if err := queries.StopDuplicateServiceInstances(ctx, cleanup); err != nil {
		t.Fatalf("stop duplicate service instances: %v", err)
	}
	if err := queries.StopStaleFoghornControlListeners(ctx, StopStaleFoghornControlListenersParams(cleanup)); err != nil {
		t.Fatalf("stop stale control listeners: %v", err)
	}
	runNodeFingerprintOperatorAdapters(t, ctx, tx, tenantID)
}

// runNodeFingerprintOperatorAdapters seeds the duplicates a pre-v0.3.0
// database can hold. The unique indexes are dropped inside the rolled-back
// transaction because the current baseline would reject those rows.
func runNodeFingerprintOperatorAdapters(t *testing.T, ctx context.Context, tx *sql.Tx, tenantID string) {
	t.Helper()
	if _, err := tx.ExecContext(ctx, `
		DROP INDEX quartermaster.uq_qm_fingerprints_machine;
		DROP INDEX quartermaster.uq_qm_fingerprints_macs;
		INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url)
		VALUES ('fp-a', 'FP A', 'edge', 'https://fp-a.example'), ('fp-b', 'FP B', 'edge', 'https://fp-b.example');
		INSERT INTO quartermaster.infrastructure_nodes (node_id, cluster_id, node_name, node_type) VALUES
			('fp-n1', 'fp-a', 'n1', 'edge'), ('fp-n2', 'fp-b', 'n2', 'edge'), ('fp-n3', 'fp-a', 'n3', 'edge'),
			('fp-n4', 'fp-a', 'n4', 'edge'), ('fp-n6', 'fp-a', 'n6', 'edge');
	`); err != nil {
		t.Fatalf("seed fingerprint clusters: %v", err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, row := range []struct {
		id, node          string
		tenant            any
		machine, macs     any
		key               any
		firstSeenHoursAdd int
	}{
		{"f0000000-0000-4000-8000-000000000001", "fp-n1", tenantID, "m-dup", "macs-1", make([]byte, 32), 1},
		{"f0000000-0000-4000-8000-000000000002", "fp-n2", nil, "m-dup", "macs-2", nil, 2},
		// Two blank machine hashes share a raw value but sit outside the index predicate.
		{"f0000000-0000-4000-8000-000000000003", "fp-n3", tenantID, "", "", nil, 3},
		{"f0000000-0000-4000-8000-000000000004", "fp-n4", tenantID, "  ", "mac-dup", nil, 4},
		// fp-n5 has no node row left: a stale binding.
		{"f0000000-0000-4000-8000-000000000005", "fp-n5", nil, "m-5", "mac-dup", nil, 5},
		{"f0000000-0000-4000-8000-000000000006", "fp-n6", nil, "", nil, nil, 6},
	} {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO quartermaster.node_fingerprints
				(id, node_id, tenant_id, fingerprint_machine_sha256, fingerprint_macs_sha256, node_identity_public_key_ed25519, first_seen)
			VALUES ($1::uuid, $2, $3::uuid, $4, $5, $6, $7)`,
			row.id, row.node, row.tenant, row.machine, row.macs, row.key, base.Add(time.Duration(row.firstSeenHoursAdd)*time.Hour)); err != nil {
			t.Fatalf("seed fingerprint %d: %v", i, err)
		}
	}
	queries := New(tx)
	list := func(filter NodeFingerprintBindingFilter) ([]string, int32, []NodeFingerprintBindingRow) {
		t.Helper()
		if filter.Limit == 0 {
			filter.Limit = 50
		}
		rows, total, err := queries.ListNodeFingerprintBindingsPage(ctx, filter)
		if err != nil {
			t.Fatalf("list fingerprints %+v: %v", filter, err)
		}
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.NodeID)
		}
		return ids, total, rows
	}
	if ids, total, _ := list(NodeFingerprintBindingFilter{}); total != 6 || strings.Join(ids, ",") != "fp-n6,fp-n5,fp-n4,fp-n3,fp-n2,fp-n1" {
		t.Fatalf("all bindings = %v total %d", ids, total)
	}
	ids, total, rows := list(NodeFingerprintBindingFilter{DuplicatesOnly: true})
	if total != 4 || strings.Join(ids, ",") != "fp-n5,fp-n4,fp-n2,fp-n1" {
		t.Fatalf("duplicates = %v total %d", ids, total)
	}
	for _, row := range rows {
		switch row.NodeID {
		case "fp-n1":
			if row.MachineDuplicates != 2 || row.MACsDupes != 0 || !row.HasIdentityKey || row.ClusterID != "fp-a" || row.TenantID != tenantID {
				t.Fatalf("fp-n1 row = %+v", row)
			}
		case "fp-n5":
			if row.MachineDuplicates != 0 || row.MACsDupes != 2 || row.ClusterID != "" || row.TenantID != "" {
				t.Fatalf("stale fp-n5 row = %+v", row)
			}
		}
	}
	// The cluster filter narrows after duplicate counting: fp-n1's twin lives in fp-b.
	if ids, total, _ := list(NodeFingerprintBindingFilter{DuplicatesOnly: true, ClusterID: "fp-a"}); total != 2 || strings.Join(ids, ",") != "fp-n4,fp-n1" {
		t.Fatalf("duplicates in fp-a = %v total %d", ids, total)
	}
	firstPage, _, pageRows := list(NodeFingerprintBindingFilter{DuplicatesOnly: true, Limit: 2})
	if strings.Join(firstPage, ",") != "fp-n5,fp-n4" {
		t.Fatalf("first page = %v", firstPage)
	}
	cursor := pageRows[1]
	if next, _, _ := list(NodeFingerprintBindingFilter{DuplicatesOnly: true, Limit: 2, CursorTime: &cursor.SortTime, CursorID: cursor.ID}); strings.Join(next, ",") != "fp-n2,fp-n1" {
		t.Fatalf("second page = %v", next)
	}
	if back, _, _ := list(NodeFingerprintBindingFilter{DuplicatesOnly: true, Backward: true, CursorTime: &cursor.SortTime, CursorID: cursor.ID}); strings.Join(back, ",") != "fp-n5" {
		t.Fatalf("backward page = %v", back)
	}

	if _, err := queries.DeleteNodeFingerprintBinding(ctx, "f0000000-0000-4000-8000-000000000002", "fp-n1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("mismatched node delete err = %v, want sql.ErrNoRows", err)
	}
	unbound, err := queries.DeleteNodeFingerprintBinding(ctx, "f0000000-0000-4000-8000-000000000002", "fp-n2")
	if err != nil || unbound.ClusterID != "fp-b" || unbound.TenantID != "" {
		t.Fatalf("unbind fp-n2 = %+v, %v", unbound, err)
	}
	unbound, err = queries.DeleteNodeFingerprintBinding(ctx, "f0000000-0000-4000-8000-000000000001", "fp-n1")
	if err != nil || unbound.ClusterID != "fp-a" || unbound.TenantID != tenantID {
		t.Fatalf("unbind fp-n1 = %+v, %v", unbound, err)
	}
	if ids, total, _ := list(NodeFingerprintBindingFilter{DuplicatesOnly: true}); total != 2 || strings.Join(ids, ",") != "fp-n5,fp-n4" {
		t.Fatalf("duplicates after unbinding the machine pair = %v total %d", ids, total)
	}
}

func TestConvertedRuntimeAdapters_RealPG(t *testing.T) {
	runConvertedRuntimeAdapters(t, startQuartermasterQueryCatalogRealPG(t))
}

func TestConvertedRuntimeAdapters_RealYugabyte(t *testing.T) {
	runConvertedRuntimeAdapters(t, startQuartermasterQueryCatalogRealYugabyte(t))
}

func runConvertedRuntimeAdapters(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	seed, err := dbsql.Content.ReadFile("seeds/demo/postgres/quartermaster.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, string(seed)); err != nil {
		t.Fatalf("apply Quartermaster fixture: %v", err)
	}

	queries := New(db)
	tenantID := "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	cursorID := "00000000-0000-0000-0000-000000000000"
	cursorTime := time.Now().Add(time.Hour)
	truth := true
	kind := "edge_node"

	checks := []struct {
		name string
		run  func() error
	}{
		{"clusters/default", func() error {
			_, _, err := queries.ListClustersPage(ctx, ClusterListFilter{Scope: ClusterScopeDefault, Limit: 20})
			return err
		}},
		{"clusters/owner-filtered", func() error {
			_, _, err := queries.ListClustersPage(ctx, ClusterListFilter{Scope: ClusterScopeOwner, ScopeID: tenantID, ClusterID: "demo-media", ClusterName: "Demo", ClusterType: "edge", DeploymentModel: "shared", IsPlatformOfficial: &truth, PublicTopology: &truth, CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"clusters/platform", func() error {
			_, _, err := queries.ListClustersPage(ctx, ClusterListFilter{Scope: ClusterScopePlatform, Limit: 20})
			return err
		}},
		{"clusters/topology", func() error {
			_, _, err := queries.ListClustersPage(ctx, ClusterListFilter{Scope: ClusterScopePublicTopology, Limit: 20})
			return err
		}},
		{"clusters/tenant", func() error {
			_, _, err := queries.ListClustersPage(ctx, ClusterListFilter{Scope: ClusterScopeTenant, ScopeID: tenantID, Limit: 20})
			return err
		}},
		{"clusters/service", func() error {
			_, _, err := queries.ListClustersPage(ctx, ClusterListFilter{Scope: ClusterScopeService, Limit: 20})
			return err
		}},
		{"tenant-access", func() error {
			_, _, err := queries.ListTenantClusterAccessPage(ctx, SimplePageFilter{ScopeID: tenantID, Limit: 20})
			return err
		}},
		{"available-clusters/cursor", func() error {
			_, _, err := queries.ListAvailableClustersPage(ctx, SimplePageFilter{CursorTime: &cursorTime, CursorID: "demo-media", Backward: true, Limit: 20})
			return err
		}},
		{"subscriptions", func() error {
			_, _, err := queries.ListSubscribedClustersPage(ctx, SimplePageFilter{ScopeID: tenantID, Limit: 20})
			return err
		}},
		{"tenants", func() error { _, err := queries.ListTenantsPage(ctx, TenantListFilter{Limit: 20}); return err }},
		{"tenants/cursor", func() error {
			_, err := queries.ListTenantsPage(ctx, TenantListFilter{CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"marketplace/public", func() error {
			_, _, err := queries.ListMarketplaceClustersPage(ctx, MarketplacePageFilter{Limit: 20})
			return err
		}},
		{"marketplace/tenant-cursor", func() error {
			_, _, err := queries.ListMarketplaceClustersPage(ctx, MarketplacePageFilter{TenantID: tenantID, CursorTime: &cursorTime, CursorID: "demo-media", Backward: true, Limit: 20})
			return err
		}},
		{"marketplace/get-public", func() error { _, err := queries.GetMarketplaceCluster(ctx, "demo-media", ""); return err }},
		{"marketplace/get-tenant", func() error { _, err := queries.GetMarketplaceCluster(ctx, "demo-selfhosted", tenantID); return err }},
		{"marketplace/owner", func() error { _, err := queries.GetMarketplaceOwner(ctx, "demo-media", tenantID); return err }},
		{"marketplace/metadata", func() error { _, err := queries.ListClusterMetadata(ctx, tenantID, []string{"demo-media"}); return err }},
		{"invites/sent", func() error {
			_, _, err := queries.ListClusterInvitesPage(ctx, MembershipPageFilter{ScopeID: "demo-media", Limit: 20})
			return err
		}},
		{"invites/received-cursor", func() error {
			_, _, err := queries.ListReceivedClusterInvitesPage(ctx, MembershipPageFilter{ScopeID: tenantID, CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"subscriptions/pending", func() error {
			_, _, err := queries.ListPendingSubscriptionsPage(ctx, MembershipPageFilter{ScopeID: "demo-media", Limit: 20})
			return err
		}},
		{"nodes/public", func() error {
			_, _, err := queries.ListInfrastructureNodesPage(ctx, NodeListFilter{Scope: NodeScopePublic, Limit: 20})
			return err
		}},
		{"nodes/tenant-filtered", func() error {
			_, _, err := queries.ListInfrastructureNodesPage(ctx, NodeListFilter{Scope: NodeScopeTenant, TenantID: tenantID, ClusterID: "demo-media", NodeType: "edge", Region: "Leiden", CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"healthy-nodes/direct", func() error {
			_, _, err := queries.ListHealthyServiceNodes(ctx, HealthyNodeFilter{Scope: NodeScopeService, ClusterID: "central-primary", ServiceType: "foghorn", StaleThreshold: 300})
			return err
		}},
		{"healthy-nodes/assigned", func() error {
			_, _, err := queries.ListHealthyServiceNodes(ctx, HealthyNodeFilter{Scope: NodeScopeTenant, TenantID: tenantID, ClusterID: "demo-media", ServiceType: "foghorn", StaleThreshold: 300, Assigned: true})
			return err
		}},
		{"service-catalog", func() error { _, err := queries.ListServiceCatalog(ctx); return err }},
		{"cluster-services", func() error { _, err := queries.ListClusterServiceAssignments(ctx, "central-primary"); return err }},
		{"service-health/all", func() error { _, err := queries.ListServiceHealth(ctx, ""); return err }},
		{"service-health/filter", func() error { _, err := queries.ListServiceHealth(ctx, "foghorn"); return err }},
		{"tls-page", func() error {
			_, _, err := queries.ListTLSBundlesPage(ctx, ResourcePageFilter{ClusterID: "demo-media", CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"ingress-page", func() error {
			_, _, err := queries.ListIngressSitesPage(ctx, ResourcePageFilter{ClusterID: "demo-media", NodeID: "edge-node-1", CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"instances-page", func() error {
			_, _, err := queries.ListServiceInstancesPage(ctx, ServiceInstancePageFilter{ClusterID: "central-primary", ServiceID: "foghorn", NodeID: "central-node-1", CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"physical-instances", func() error {
			_, err := queries.ListPhysicalServiceInstances(ctx, PhysicalServiceInstanceFilter{ServiceType: "foghorn", ClusterID: "central-primary"})
			return err
		}},
		{"physical-domains", func() error { _, err := queries.ListProvisionedPhysicalIngressDomains(ctx); return err }},
		{"discovery/direct", func() error {
			_, err := queries.DiscoverServicesPage(ctx, ServiceDiscoveryFilter{ServiceType: "foghorn", Scope: DiscoveryScopeService, ClusterID: "central-primary", Limit: 20})
			return err
		}},
		{"discovery/pool-physical", func() error {
			_, err := queries.DiscoverServicesPage(ctx, ServiceDiscoveryFilter{ServiceType: "foghorn", TenantID: tenantID, ClusterID: "demo-media", Scope: DiscoveryScopeTenant, Pool: true, Physical: true, StaleThreshold: 300, CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"pool-status", func() error { _, err := queries.ListServicePoolStatus(ctx, "foghorn"); return err }},
		{"pool-cluster-active", func() error { _, err := queries.ServicePoolClusterActive(ctx, "demo-media"); return err }},
		{"bootstrap-tokens", func() error {
			_, err := queries.ListBootstrapTokens(ctx, BootstrapTokenFilter{Kind: &kind, TenantID: &tenantID, CursorTime: &cursorTime, CursorID: cursorID, Backward: true, Limit: 20})
			return err
		}},
		{"release-list", func() error { _, err := queries.ListEdgeReleases(ctx, EdgeReleaseFilter{}); return err }},
		{"release-target-list", func() error {
			_, err := queries.ListClusterReleaseTargets(ctx, ClusterReleaseTargetFilter{})
			return err
		}},
		{"release-target-exists", func() error { _, err := queries.EdgeReleaseTargetExists(ctx, "stable", ""); return err }},
		{"served-clusters", func() error {
			_, err := queries.ListServedClustersForNode(ctx, ServedClustersForNodeParams{Identity: "foghorn-1", ServiceType: "foghorn"})
			return err
		}},
		{"foghorn-control-cells", func() error { _, err := queries.ListFoghornControlCells(ctx, "central-primary", "", false); return err }},
		{"mesh-active-nodes", func() error { _, err := queries.ListActiveMeshNodes(ctx); return err }},
		{"mesh-service-types", func() error { _, err := queries.ListLocalMeshServiceTypes(ctx, "central-node-1"); return err }},
		{"mesh-endpoints", func() error {
			_, err := queries.ListMeshServiceEndpoints(ctx, MeshServiceEndpointParams{ClusterID: "central-primary", NodeID: "central-node-1", PeerTypes: []string{"foghorn"}, GlobalPeerTypes: []string{"bridge"}})
			return err
		}},
		{"mesh-infra-peers", func() error {
			_, err := queries.ListInfraMeshPeerNodeIDs(ctx, InfraMeshPeerParams{ClusterID: "demo-media", NodeID: "edge-node-1", Kinds: []string{"database"}, Providers: []string{"postgres"}, Names: []string{"primary"}})
			return err
		}},
		{"mesh-reciprocal-peers", func() error {
			_, err := queries.ListReciprocalMeshPeerNodeIDs(ctx, ReciprocalMeshPeerParams{NodeID: "central-node-1", ClusterID: "central-primary", ProvidedTypes: []string{"foghorn"}, DependentTypes: []string{"bridge"}, GlobalFlags: []bool{false}})
			return err
		}},
		{"mesh-peer-candidates", func() error {
			_, err := queries.ListMeshPeerCandidates(ctx, ListMeshPeerCandidatesParams{NodeID: "central-node-1", ClusterID: "central-primary", RequiredNodeIDs: []string{"edge-node-1"}})
			return err
		}},
		{"infrastructure-cluster-exists", func() error {
			_, err := queries.InfrastructureClusterExists(ctx, "central-primary")
			return err
		}},
	}

	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			if err := check.run(); err != nil {
				t.Fatal(err)
			}
		})
	}
	runConvertedRuntimeWriteAdapters(t, ctx, db, tenantID)
}

func runConvertedRuntimeWriteAdapters(t *testing.T, ctx context.Context, db *sql.DB, tenantID string) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	queries := New(tx)

	if _, err := tx.ExecContext(ctx, `INSERT INTO quartermaster.services (service_id, name, plane, type, protocol) VALUES ('edge', 'Contract edge', 'media', 'edge', 'http') ON CONFLICT (service_id) DO NOTHING`); err != nil {
		t.Fatalf("seed write contract service: %v", err)
	}
	name, subdomain, customDomain := "Contract tenant", "contract-demo", "contract.example.com"
	logoURL, primaryColor, secondaryColor := "https://contract.example.com/logo.png", "#112233", "#445566"
	tier, deploymentModel, primaryCluster := "pro", "shared", "demo-media"
	active, monitored := true, true
	if _, err := queries.UpdateTenantFields(ctx, tenantID, TenantUpdate{Name: &name, SubdomainSet: true, Subdomain: &subdomain,
		CustomDomain: &customDomain, LogoURL: &logoURL, PrimaryColor: &primaryColor, SecondaryColor: &secondaryColor,
		DeploymentTier: &tier, DeploymentModel: &deploymentModel, PrimaryClusterID: &primaryCluster,
		IsActive: &active, MonitoringEnabled: &monitored}); err != nil {
		t.Fatalf("update tenant fields: %v", err)
	}
	clusterName, baseURL, health := "Contract media", "contract-media.example.com", "healthy"
	if _, err := queries.UpdateClusterFields(ctx, "demo-media", ClusterUpdate{ClusterName: &clusterName, BaseURL: &baseURL,
		HealthStatus: &health, IsActive: &active, OwnerTenantIDSet: true, OwnerTenantID: &tenantID,
		DeploymentModel: &deploymentModel, IsPlatformOfficial: &active, IsDefaultCluster: &active,
		AllowPrivatePullSources: &active, PublicTopology: &active}); err != nil {
		t.Fatalf("update cluster fields: %v", err)
	}
	visibility, class, description := "public", "tenant_private", "Contract marketplace description"
	if _, err := queries.UpdateMarketplace(ctx, UpdateMarketplaceParams{ClusterID: "demo-media", OwnerTenantID: tenantID, Visibility: &visibility,
		ClusterClass: &class, RequiresApproval: &active, ShortDescription: &description}); err != nil {
		t.Fatalf("update marketplace: %v", err)
	}
	if _, err := queries.LockClusterOwnedBy(ctx, "demo-media", tenantID); err != nil {
		t.Fatalf("lock cluster owner: %v", err)
	}
	if err := queries.LockOwnedNodeCluster(ctx, "contract-runtime-node", tenantID); err != nil {
		t.Fatalf("lock node cluster owner: %v", err)
	}
	if _, err := queries.ListActivePlatformClusterIDs(ctx); err != nil {
		t.Fatalf("list active platform clusters: %v", err)
	}

	now := time.Now().UTC()
	internalIP, externalIP, wireguardIP, publicKey := "10.90.0.2", "192.0.2.20", "10.91.0.2", "contract-public-key"
	region, zone := "eu-contract", "eu-contract-1"
	cpu, memory, disk := int32(8), int32(32), int32(512)
	if _, err := queries.UpsertInfrastructureNode(ctx, UpsertInfrastructureNodeParams{NodeID: "contract-runtime-node", ClusterID: "demo-media",
		NodeName: "Contract runtime node", NodeType: "edge", InternalIP: &internalIP, ExternalIP: &externalIP,
		WireguardIP: &wireguardIP, WireguardPublicKey: &publicKey, WireguardListenPort: int32(51820), Region: &region,
		AvailabilityZone: &zone, Latitude: 52.1, Longitude: 4.3, CPUCores: &cpu, MemoryGB: &memory, DiskGB: &disk, Now: now}); err != nil {
		t.Fatalf("upsert infrastructure node: %v", err)
	}
	machine, err := queries.LockNodeMachineIdentity(ctx, "contract-runtime-node")
	if err != nil || machine.ClusterID != "demo-media" || machine.Status != "active" || machine.WireguardIP.String != wireguardIP ||
		machine.ExternalIP.String != externalIP || machine.InternalIP.String != internalIP ||
		machine.WireguardPublicKey.String != publicKey || machine.WireguardListenPort.Int32 != 51820 {
		t.Fatalf("lock node machine identity: %+v, %v", machine, err)
	}
	if _, err := queries.GetExistingInfrastructureNode(ctx, "contract-runtime-node"); err != nil {
		t.Fatalf("get existing infrastructure node: %v", err)
	}
	if terminal, err := queries.TerminalNodeHasMeshKey(ctx, publicKey); err != nil || terminal {
		t.Fatalf("active node's mesh key: terminal=%v err=%v", terminal, err)
	}
	nodeIdentityKey := make([]byte, 32)
	if err := queries.UpsertEdgeNodeFingerprint(ctx, UpsertEdgeNodeFingerprintParams{TenantID: tenantID, NodeID: "contract-runtime-node",
		MachineIDSHA: "contract-machine", MACsSHA: "contract-macs", AttrsJSON: `{"contract":true}`, IPs: []string{"192.0.2.20"},
		PublicKeyEd25519: nodeIdentityKey}); err != nil {
		t.Fatalf("upsert edge fingerprint: %v", err)
	}
	if _, err := queries.GetEdgeNodeFingerprintBindingForUpdate(ctx, "contract-runtime-node"); err != nil {
		t.Fatalf("get edge fingerprint binding: %v", err)
	}
	rotatedNodeIdentityKey := make([]byte, 32)
	rotatedNodeIdentityKey[0] = 1
	if err := queries.RotateEdgeNodeIdentityKey(ctx, tenantID, "contract-runtime-node", "contract-machine", "contract-macs", rotatedNodeIdentityKey); err != nil {
		t.Fatalf("rotate edge fingerprint public key: %v", err)
	}
	rotatedBinding, err := queries.GetEdgeNodeFingerprintBindingForUpdate(ctx, "contract-runtime-node")
	if err != nil || !bytes.Equal(rotatedBinding.PublicKeyEd25519, rotatedNodeIdentityKey) {
		t.Fatalf("rotated edge fingerprint binding mismatch: %+v err=%v", rotatedBinding, err)
	}
	for _, address := range []string{"192.0.2.22", "192.0.2.21", "192.0.2.22", "192.0.2.21"} {
		if err := queries.UpsertFingerprintSeenIP(ctx, "contract-runtime-node", address); err != nil {
			t.Fatalf("upsert fingerprint seen IP: %v", err)
		}
	}
	var lastAddress string
	var repeats int
	if err := tx.QueryRowContext(ctx, `SELECT host(seen_ips[array_upper(seen_ips, 1)]), cardinality(array_positions(seen_ips, '192.0.2.21'::inet))
		FROM quartermaster.node_fingerprints WHERE node_id = 'contract-runtime-node'`).Scan(&lastAddress, &repeats); err != nil {
		t.Fatalf("read seen IPs: %v", err)
	}
	if lastAddress != "192.0.2.21" || repeats != 1 {
		t.Fatalf("last seen address = %s (%d entries), want 192.0.2.21 once", lastAddress, repeats)
	}
	for _, lookup := range []struct {
		kind  NodeFingerprintLookup
		value string
	}{{NodeFingerprintByMachineID, "contract-machine"}, {NodeFingerprintByMACs, "contract-macs"}, {NodeFingerprintBySeenIP, "192.0.2.21"}} {
		if _, err := queries.ResolveNodeFingerprint(ctx, lookup.kind, lookup.value); err != nil {
			t.Fatalf("resolve node fingerprint kind %d: %v", lookup.kind, err)
		}
	}
	if _, err := queries.GetClusterMeshConfig(ctx, "demo-media"); err != nil {
		t.Fatalf("get cluster mesh config: %v", err)
	}
	if _, err := queries.GetMeshNodeIdentity(ctx, "contract-runtime-node"); err != nil {
		t.Fatalf("get mesh node identity: %v", err)
	}
	if err := queries.UpdateMeshHeartbeatWithSnapshot(ctx, UpdateMeshHeartbeatParams{NodeID: "contract-runtime-node",
		AppliedRevision: sql.NullString{String: "7", Valid: true}, SnapshotCPU: sql.NullFloat64{Float64: 12.5, Valid: true},
		SnapshotRamUsed: sql.NullInt64{Int64: 1024, Valid: true}, SnapshotRamTotal: sql.NullInt64{Int64: 2048, Valid: true},
		SnapshotDiskUsed: sql.NullInt64{Int64: 4096, Valid: true}, SnapshotDiskTotal: sql.NullInt64{Int64: 8192, Valid: true},
		SnapshotUptime: sql.NullInt64{Int64: 60, Valid: true}, SnapshotAt: sql.NullTime{Time: now, Valid: true}}); err != nil {
		t.Fatalf("update mesh heartbeat snapshot: %v", err)
	}
	if err := queries.StoreMeshNodeConfig(ctx, StoreMeshNodeConfigParams{NodeID: "contract-runtime-node", ClusterID: "demo-media",
		MeshRevision: "7", TopologySourceHash: "contract-hash", WireguardIP: wireguardIP, WireguardPort: 51820,
		PeersJSON: `[]`, ServiceEndpointsJSON: `{}`}); err != nil {
		t.Fatalf("store mesh node config: %v", err)
	}
	if err := queries.UpdateMeshHeartbeat(ctx, "contract-runtime-node", sql.NullString{String: "8", Valid: true}, 30); err != nil {
		t.Fatalf("update mesh heartbeat: %v", err)
	}
	if _, err := queries.CurrentMeshTopologyRevision(ctx); err != nil {
		t.Fatalf("current mesh topology revision: %v", err)
	}
	if _, err := queries.GetMeshNodeConfig(ctx, "contract-runtime-node"); err != nil {
		t.Fatalf("get mesh node config: %v", err)
	}
	revision, err := queries.ClaimMeshTopologyWarm(ctx, "contract-planner")
	if err != nil {
		t.Fatalf("claim mesh topology warm: %v", err)
	}
	if err := queries.CompleteMeshTopologyWarm(ctx, revision, "contract-planner"); err != nil {
		t.Fatalf("complete mesh topology warm: %v", err)
	}
	if err := queries.ReleaseMeshTopologyWarm(ctx); err != nil {
		t.Fatalf("release mesh topology warm: %v", err)
	}
	if _, err := queries.UpdateNodeHardwareRecord(ctx, UpdateNodeHardwareRecordParams{NodeID: "contract-runtime-node", CpuCores: &cpu, MemoryGB: &memory, DiskGB: &disk}); err != nil {
		t.Fatalf("update node hardware: %v", err)
	}
	if _, err := queries.UpdateNodeStatus(ctx, UpdateNodeStatusParams{NodeID: "contract-runtime-node", Status: "active", ExpectedClusterID: "demo-media", Scope: NodeStatusScopeTenantOwner, TenantID: tenantID}); err != nil {
		t.Fatalf("update node status: %v", err)
	}
	unknownHealth := "unknown"
	if _, err := queries.UpdateClusterFields(ctx, "demo-media", ClusterUpdate{HealthStatus: &unknownHealth}); err != nil {
		t.Fatalf("prepare private cluster readiness: %v", err)
	}
	platformReadiness, err := queries.ActivateReportedPrivateClusters(ctx, []string{"contract-runtime-node"})
	if err != nil || len(platformReadiness) != 0 {
		t.Fatalf("platform cluster must not be activated by a private readiness report: %+v, %v", platformReadiness, err)
	}
	if _, err := queries.UpdateClusterFields(ctx, "demo-media", ClusterUpdate{HealthStatus: &health}); err != nil {
		t.Fatalf("restore platform cluster health: %v", err)
	}
	if _, err := queries.UpsertInfrastructureNode(ctx, UpsertInfrastructureNodeParams{
		NodeID: "contract-private-ready-node", ClusterID: "demo-selfhosted", NodeName: "Contract private edge", NodeType: "edge", Now: now,
	}); err != nil {
		t.Fatalf("seed private readiness node: %v", err)
	}
	if _, err := queries.UpdateClusterFields(ctx, "demo-selfhosted", ClusterUpdate{HealthStatus: &unknownHealth}); err != nil {
		t.Fatalf("prepare owned cluster readiness: %v", err)
	}
	readyClusters, err := queries.ActivateReportedPrivateClusters(ctx, []string{"contract-private-ready-node"})
	if err != nil || len(readyClusters) != 1 || readyClusters[0].ClusterID != "demo-selfhosted" || readyClusters[0].TenantID != tenantID {
		t.Fatalf("activate private cluster: %+v, %v", readyClusters, err)
	}
	repeatedReadiness, err := queries.ActivateReportedPrivateClusters(ctx, []string{"contract-private-ready-node"})
	if err != nil || len(repeatedReadiness) != 0 {
		t.Fatalf("repeat private cluster readiness: %+v, %v", repeatedReadiness, err)
	}
	if _, err := queries.TenantIsProvider(ctx, tenantID); err != nil {
		t.Fatalf("tenant provider authorization: %v", err)
	}
	if _, err := queries.ActiveClusterExists(ctx, "demo-media"); err != nil {
		t.Fatalf("active cluster authorization: %v", err)
	}
	if _, err := queries.TenantOwnsActiveCluster(ctx, "demo-media", tenantID); err != nil {
		t.Fatalf("tenant cluster ownership: %v", err)
	}

	domainsJSON, metadataJSON := `["contract-media.example.com"]`, `{"contract":true}`
	if _, err := queries.UpsertTLSBundle(ctx, UpsertTLSBundleParams{BundleID: "contract-bundle", ClusterID: "demo-media",
		Issuer: "letsencrypt", Email: "ops@example.com", DomainsJSON: &domainsJSON, MetadataJSON: &metadataJSON}); err != nil {
		t.Fatalf("upsert TLS bundle: %v", err)
	}
	if _, err := queries.UpsertIngressSite(ctx, UpsertIngressSiteParams{SiteID: "contract-site", ClusterID: "demo-media",
		NodeID: "contract-runtime-node", TLSBundleID: "contract-bundle", Kind: "physical", Upstream: "http://192.0.2.20:8080",
		DomainsJSON: &domainsJSON, MetadataJSON: &metadataJSON}); err != nil {
		t.Fatalf("upsert ingress site: %v", err)
	}

	tokenID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	usageLimit := int32(2)
	if err := queries.CreateBootstrapToken(ctx, CreateBootstrapTokenParams{ID: tokenID, Name: "Contract token", TokenHash: "contract-token-hash",
		TokenPrefix: "contract", Kind: "edge_node", TenantID: &tenantID, ClusterID: &primaryCluster, Metadata: `{"contract":true}`,
		UsageLimit: &usageLimit, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatalf("create bootstrap token: %v", err)
	}
	if _, err := queries.ConsumeBootstrapToken(ctx, "contract-token-hash"); err != nil {
		t.Fatalf("consume bootstrap token: %v", err)
	}
	if _, err := queries.GetBootstrapTokenForValidation(ctx, "contract-token-hash"); err != nil {
		t.Fatalf("validate bootstrap token: %v", err)
	}
	if _, err := queries.LockEdgeEnrollmentToken(ctx, "contract-token-hash"); err != nil {
		t.Fatalf("lock edge enrollment token: %v", err)
	}
	infraTokenID, infraTokenHash, infraKind := "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "contract-infra-token", "infrastructure_node"
	if err := queries.CreateBootstrapToken(ctx, CreateBootstrapTokenParams{ID: infraTokenID, Name: "Contract infrastructure token",
		TokenHash: infraTokenHash, TokenPrefix: "contract-i", Kind: infraKind, TenantID: &tenantID, ClusterID: &primaryCluster,
		Metadata: `{"node_type":"core"}`, UsageLimit: &usageLimit, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatalf("create infrastructure bootstrap token: %v", err)
	}
	if _, err := queries.LockInfrastructureEnrollmentToken(ctx, infraTokenHash); err != nil {
		t.Fatalf("lock infrastructure enrollment token: %v", err)
	}
	if _, err := queries.TenantEdgeTokenLostOwner(ctx, "contract-token-hash"); err != nil {
		t.Fatalf("edge token owner check: %v", err)
	}
	if active, err := queries.LockClusterActive(ctx, "demo-media"); err != nil || !active {
		t.Fatalf("lock active cluster: %v, %v", active, err)
	}
	if suspended, err := queries.LockAnyTenantSuspended(ctx, []string{"demo-media"}, []string{tenantID, ""}); err != nil || suspended {
		t.Fatalf("lock tenant suspension: suspended=%v err=%v", suspended, err)
	}
	if active, err := queries.LockTenantActive(ctx, tenantID); err != nil || !active {
		t.Fatalf("lock active tenant: %v, %v", active, err)
	}
	if active, err := queries.LockClusterActive(ctx, "contract-missing-cluster"); err != nil || active {
		t.Fatalf("lock missing cluster: %v, %v", active, err)
	}
	if scope, err := queries.GetEdgeEnrollmentScope(ctx, "demo-media", tenantID); err != nil || !scope.ClusterActive || !scope.TenantActive {
		t.Fatalf("edge enrollment scope: %+v, %v", scope, err)
	}
	if node, err := queries.LockEdgeEnrollmentNode(ctx, "contract-runtime-node"); err != nil || node.ClusterID != "demo-media" {
		t.Fatalf("lock edge enrollment node: %+v, %v", node, err)
	}
	if terminal, err := queries.TerminalNodeHasIdentity(ctx, "contract-machine", "", nil); err != nil || terminal {
		t.Fatalf("terminal identity of a non-terminal node: %v, %v", terminal, err)
	}
	if terminal, err := queries.NodeStatusIsTerminal(ctx, UpdateNodeStatusParams{NodeID: "contract-runtime-node", ExpectedClusterID: "demo-media"}); err != nil || terminal {
		t.Fatalf("terminal status of a non-terminal node: %v, %v", terminal, err)
	}
	if err := queries.IncrementBootstrapTokenUsage(ctx, infraTokenID); err != nil {
		t.Fatalf("increment bootstrap token usage: %v", err)
	}
	if err := queries.MergeInfrastructureNodeMetadata(ctx, "contract-runtime-node", `{"merged":true}`); err != nil {
		t.Fatalf("merge infrastructure node metadata: %v", err)
	}
	if err := queries.UpdateNodeEnrollmentOrigin(ctx, "contract-runtime-node", "runtime_enrolled"); err != nil {
		t.Fatalf("update node enrollment origin: %v", err)
	}
	if _, err := queries.GetNodeEnrollmentOrigin(ctx, "contract-runtime-node"); err != nil {
		t.Fatalf("get node enrollment origin: %v", err)
	}
	if _, err := queries.GetBootstrapReplayToken(ctx, infraTokenHash); err != nil {
		t.Fatalf("get bootstrap replay token: %v", err)
	}
	if _, err := queries.GetBootstrapReplayNode(ctx, "contract-runtime-node"); err != nil {
		t.Fatalf("get bootstrap replay node: %v", err)
	}
	if err := queries.CreateEdgeNode(ctx, CreateEdgeNodeParams{ID: "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", NodeID: "contract-edge-node",
		ClusterID: "demo-media", Hostname: "contract-edge-node", ExternalIP: "192.0.2.30", Latitude: 52.2, Longitude: 4.4}); err != nil {
		t.Fatalf("create edge node: %v", err)
	}
	// A token-enrolled edge never receives a mesh heartbeat, so enrollment itself
	// must leave it admitted; the column defaults ('offline', 'gitops_seed') would
	// keep it out of edge DNS and placement inventory forever.
	var edgeStatus, edgeOrigin string
	if err := tx.QueryRowContext(ctx, `SELECT status, enrollment_origin FROM quartermaster.infrastructure_nodes WHERE node_id = 'contract-edge-node'`).Scan(&edgeStatus, &edgeOrigin); err != nil {
		t.Fatalf("read enrolled edge node: %v", err)
	}
	if edgeStatus != "active" || edgeOrigin != "runtime_enrolled" {
		t.Fatalf("enrolled edge node status/origin = %q/%q, want active/runtime_enrolled", edgeStatus, edgeOrigin)
	}
	if err := queries.CreateInfrastructureNode(ctx, CreateInfrastructureNodeParams{ID: "ffffffff-ffff-4fff-8fff-ffffffffffff",
		NodeID: "contract-infra-node", ClusterID: "central-primary", Hostname: "contract-infra-node", NodeType: "core",
		ExternalIP: "192.0.2.31", InternalIP: "10.90.0.31", WireguardIP: "10.91.0.31", WireguardPublicKey: "contract-infra-key",
		WireguardPort: 51820, Latitude: 52.3, Longitude: 4.5, Metadata: `{"contract":true}`}); err != nil {
		t.Fatalf("create infrastructure node: %v", err)
	}

	if _, err := queries.UpsertEdgeRelease(ctx, UpsertEdgeReleaseParams{Channel: "rc", Version: "v1.2.3", ComponentsJSON: `{"edge":"v1.2.3"}`, PublishedAt: now}); err != nil {
		t.Fatalf("upsert edge release: %v", err)
	}
	if _, err := queries.UpsertClusterReleaseTarget(ctx, UpsertClusterReleaseTargetParams{ClusterID: "demo-media", Channel: "rc",
		TargetVersion: "v1.2.3", RolloutPlanJSON: `{"batch":1}`, Paused: false}); err != nil {
		t.Fatalf("upsert cluster release target: %v", err)
	}
	releaseTarget, err := queries.GetClusterReleaseTarget(ctx, "demo-media")
	if err != nil {
		t.Fatalf("get cluster release target: %v", err)
	}
	pausedTarget := UpsertClusterReleaseTargetParams{ClusterID: "demo-media", Channel: "rc", RolloutPlanJSON: `{"batch":1}`, Paused: true}
	if _, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, pausedTarget, nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("create over an existing cluster release target: %v, want sql.ErrNoRows", err)
	}
	saved, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, pausedTarget, &releaseTarget)
	if err != nil || !saved.Paused {
		t.Fatalf("save unchanged cluster release target: %+v, %v", saved, err)
	}
	if err := queries.LockClusterReleaseTargetIfUnchanged(ctx, releaseTarget); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("lock a changed cluster release target: %v, want sql.ErrNoRows", err)
	}
	if err := queries.LockClusterReleaseTargetIfUnchanged(ctx, saved); err != nil {
		t.Fatalf("lock unchanged cluster release target: %v", err)
	}
	if unpaused, err := queries.UnpauseLockedClusterReleaseTarget(ctx, "demo-media"); err != nil || unpaused.Paused || !unpaused.UpdatedAt.After(saved.UpdatedAt) {
		t.Fatalf("unpause locked cluster release target: %+v, %v", unpaused, err)
	}

	privateClusterID := "contract-private"
	if err := queries.CreatePrivateInfrastructureCluster(ctx, CreatePrivateInfrastructureClusterParams{ID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		ClusterID: privateClusterID, ClusterName: "Contract private", OwnerTenantID: tenantID, ShortDescription: &description,
		CreatedAt: now, ControlCellID: "central-primary", RegionID: "eu-contract", BaseURL: "private.contract.example.com"}); err != nil {
		t.Fatalf("create private cluster: %v", err)
	}
	if err := queries.GrantPrivateClusterOwnerAccess(ctx, GrantPrivateClusterOwnerAccessParams{TenantID: tenantID, ClusterID: privateClusterID}); err != nil {
		t.Fatalf("grant private cluster access: %v", err)
	}
	foghornID := "5eedf0e1-0001-da7a-f0e1-0001da7a0001"
	if assigned, err := queries.AssignControlCellFoghornsToPrivateCluster(ctx, privateClusterID); err != nil || assigned == 0 {
		t.Fatalf("assign control-cell foghorns: %d, %v", assigned, err)
	}
	if _, err := queries.ReconcilePrivateClusterControlCellFoghorns(ctx, privateClusterID); err != nil {
		t.Fatalf("reconcile private cluster control-cell foghorns: %v", err)
	}
	if _, err := queries.ControlCellHasRunningFoghorn(ctx, "demo-media"); err != nil {
		t.Fatalf("control cell has running foghorn: %v", err)
	}
	for _, hold := range []bool{true, false} {
		if _, err := queries.HoldClusterEdgeUpdates(ctx, privateClusterID, hold); err != nil {
			t.Fatalf("hold cluster edge updates (%t): %v", hold, err)
		}
	}
	if err := queries.RecordNodeControlCellObservations(ctx, "central-primary", []string{"central-node-1"}, []time.Time{now}, 60); err != nil {
		t.Fatalf("record node control cell observations: %v", err)
	}
	for _, target := range []string{"demo-media", "central-primary"} {
		reassignment, err := queries.StartClusterControlCellReassignment(ctx, StartClusterControlCellReassignmentParams{
			ClusterID: privateClusterID, TargetCellID: target, DeadlineAt: now.Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("start control-cell reassignment to %s: %v", target, err)
		}
		if _, err := queries.ListSwitchingClusterControlCellReassignments(ctx); err != nil {
			t.Fatalf("list switching control-cell reassignments: %v", err)
		}
		if _, err := queries.ListControlCellPendingNodes(ctx, privateClusterID, target, 3*time.Minute); err != nil {
			t.Fatalf("list control-cell pending nodes: %v", err)
		}
		if _, err := queries.ListReleasedControlCellClusters(ctx, "foghorn-1"); err != nil {
			t.Fatalf("list released control-cell clusters: %v", err)
		}
		if _, err := queries.FailClusterControlCellReassignment(ctx, privateClusterID, reassignment.StartedAt.Time.Add(-time.Second), "stale fence"); err != nil {
			t.Fatalf("fail control-cell reassignment: %v", err)
		}
		if _, err := queries.CompleteClusterControlCellReassignment(ctx, privateClusterID, reassignment.StartedAt.Time); err != nil {
			t.Fatalf("complete control-cell reassignment: %v", err)
		}
	}
	if _, err := queries.GetClusterControlCellReassignment(ctx, privateClusterID); err != nil {
		t.Fatalf("get control-cell reassignment: %v", err)
	}
	if _, err := queries.CountClusterControlCellReassignmentsByState(ctx); err != nil {
		t.Fatalf("count control-cell reassignments: %v", err)
	}
	if err := queries.CreateEdgeBootstrapTokenRecord(ctx, CreateEdgeBootstrapTokenRecordParams{ID: "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
		TokenHash: "contract-private-edge-token", TokenPrefix: "contract-p", Name: "Contract private edge", TenantID: tenantID,
		ClusterID: sql.NullString{String: privateClusterID, Valid: true}, CreatedBy: sql.NullString{String: tenantID, Valid: true},
		ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatalf("create private edge bootstrap token: %v", err)
	}
	if _, _, err := queries.GetBootstrapControlCell(ctx, privateClusterID, tenantID); err != nil {
		t.Fatalf("get bootstrap control cell: %v", err)
	}
	if _, err := queries.ListTenantControlRecipients(ctx, tenantID, []string{privateClusterID}); err != nil {
		t.Fatalf("list tenant control recipients: %v", err)
	}
	if _, err := queries.GetClusterPublicRootDomain(ctx, privateClusterID); err != nil {
		t.Fatalf("get cluster public root domain: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE quartermaster.service_instances SET health_status = 'healthy', last_health_check = NOW() WHERE id = $1::uuid`, foghornID); err != nil {
		t.Fatalf("mark fixture foghorn healthy: %v", err)
	}
	if _, err := queries.GetClusterInternalFoghornGRPC(ctx, privateClusterID); err != nil {
		t.Fatalf("get cluster internal foghorn: %v", err)
	}
	if _, err := queries.GetClusterFoghornExternalGRPCPort(ctx, privateClusterID); err != nil {
		t.Fatalf("get cluster foghorn external port: %v", err)
	}

	if err := queries.UpdateReportedNodes(ctx, UpdateReportedNodesParams{NodeIDs: []string{"contract-runtime-node"}, ExternalIPs: []string{"192.0.2.22"}, RefreshHeartbeat: []bool{true}, HeartbeatRefreshAfterSeconds: 180}); err != nil {
		t.Fatalf("update reported nodes: %v", err)
	}
	if err := queries.UpsertHealthyEdgeInstances(ctx, UpsertHealthyEdgeInstancesParams{NodeIDs: []string{"contract-runtime-node"}, ServiceTypes: []string{"edge"}}); err != nil {
		t.Fatalf("upsert healthy edge instance: %v", err)
	}
	if err := queries.MarkEdgeInstancesUnhealthy(ctx, MarkEdgeInstancesUnhealthyParams{NodeIDs: []string{"contract-runtime-node"}, ServiceTypes: []string{"edge"}}); err != nil {
		t.Fatalf("mark edge instance unhealthy: %v", err)
	}
	if _, err := queries.ListPriorNodeStates(ctx, []string{"contract-runtime-node"}); err != nil {
		t.Fatalf("list prior node states: %v", err)
	}
	if _, err := queries.ListPriorEdgeInstanceStates(ctx, []string{"contract-runtime-node"}); err != nil {
		t.Fatalf("list prior edge instance states: %v", err)
	}
	if _, err := queries.AssignServicePoolCount(ctx, AssignServicePoolCountParams{ClusterID: privateClusterID, Count: 1, ServiceType: "foghorn"}); err != nil {
		t.Fatalf("assign service pool count: %v", err)
	}
	if _, err := queries.AssignServicePoolInstance(ctx, AssignServicePoolInstanceParams{ClusterID: privateClusterID, InstanceID: foghornID, ServiceType: "foghorn"}); err != nil {
		t.Fatalf("assign service pool instance: %v", err)
	}
	if _, err := queries.ReleaseOldestServicePoolInstances(ctx, ReleaseOldestServicePoolParams{ClusterID: privateClusterID, Count: 1, ServiceType: "foghorn"}); err != nil {
		t.Fatalf("release oldest service pool instance: %v", err)
	}
	if _, err := queries.AssignServicePoolInstance(ctx, AssignServicePoolInstanceParams{ClusterID: privateClusterID, InstanceID: foghornID, ServiceType: "foghorn"}); err != nil {
		t.Fatalf("reassign service pool instance: %v", err)
	}
	if _, _, err := queries.DrainServicePoolInstance(ctx, ServicePoolInstanceParams{InstanceID: foghornID, ServiceType: "foghorn"}); err != nil {
		t.Fatalf("drain service pool instance: %v", err)
	}
	if _, err := queries.AssignServicePoolInstance(ctx, AssignServicePoolInstanceParams{ClusterID: privateClusterID, InstanceID: foghornID, ServiceType: "foghorn"}); err != nil {
		t.Fatalf("reassign drained service pool instance: %v", err)
	}
	if _, _, err := queries.ReleaseServicePoolInstances(ctx, ServicePoolInstancesParams{InstanceIDs: []string{foghornID}, ServiceType: "foghorn"}); err != nil {
		t.Fatalf("release service pool instances: %v", err)
	}
	if err := queries.UnassignServicePoolInstances(ctx, UnassignServicePoolParams{ClusterID: privateClusterID, InstanceIDs: []string{foghornID}, ServiceType: "foghorn"}); err != nil {
		t.Fatalf("unassign service pool instances: %v", err)
	}
	if _, err := queries.RevokeBootstrapToken(ctx, tokenID); err != nil {
		t.Fatalf("revoke bootstrap token: %v", err)
	}
}

func mustServiceInstanceID(t *testing.T, tx *sql.Tx, instanceID string) string {
	t.Helper()
	var id string
	if err := tx.QueryRow(`SELECT id::text FROM quartermaster.service_instances WHERE instance_id = $1`, instanceID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

type quartermasterGeneratedQuery struct {
	file string
	name string
	sql  string
}

func quartermasterGeneratedQueries(t *testing.T) []quartermasterGeneratedQuery {
	t.Helper()
	paths, err := filepath.Glob("*.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	var queries []quartermasterGeneratedQuery
	for _, path := range paths {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, declaration := range file.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || general.Tok != token.CONST {
				continue
			}
			for _, specification := range general.Specs {
				value, ok := specification.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for index, expression := range value.Values {
					literal, ok := expression.(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						continue
					}
					querySQL, err := strconv.Unquote(literal.Value)
					if err != nil {
						t.Fatal(err)
					}
					if !strings.HasPrefix(querySQL, "-- name:") {
						continue
					}
					queryName := "unknown"
					if index < len(value.Names) {
						queryName = value.Names[index].Name
					}
					queries = append(queries, quartermasterGeneratedQuery{file: path, name: queryName, sql: querySQL})
				}
			}
		}
	}
	return queries
}

func startQuartermasterQueryCatalogRealPG(t *testing.T) *sql.DB {
	t.Helper()
	schema, err := dbsql.Content.ReadFile("schema/quartermaster.sql")
	if err != nil {
		t.Fatal(err)
	}
	if db, _, ok := dockerpg.OpenNativePostgresBaseline(t, "qm_catalog", schema); ok {
		return db
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-quartermaster-query-catalog-realpg-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, err := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); err != nil {
		t.Fatalf("docker run: %v\n%s", err, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("postgres", fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/postgres?sslmode=disable", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := dockerpg.WaitReady(db, name); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	return db
}

func startQuartermasterQueryCatalogRealYugabyte(t *testing.T) *sql.DB {
	t.Helper()
	if db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "quartermaster", "quartermaster"); ok {
		return db
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-quartermaster-query-catalog-yb-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	image, err := dockerpg.YugabyteImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, err := dockerpg.Run("run", "-d", "--name", name, "--hostname", name, "-P", image,
		"bash", "-c", `exec bin/yugabyted start --background=false --ui=false --advertise_address="$(hostname -i)" --tserver_flags=yb_enable_read_committed_isolation=true`); err != nil {
		t.Fatalf("docker run: %v\n%s", err, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5433/tcp")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("postgres", fmt.Sprintf("postgres://yugabyte@127.0.0.1:%s/yugabyte?sslmode=disable", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := dockerpg.WaitReadyFor(db, name, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	schema, err := dbsql.Content.ReadFile("schema/quartermaster.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	return db
}
