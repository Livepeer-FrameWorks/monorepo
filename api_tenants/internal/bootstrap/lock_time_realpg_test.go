//go:build schema_verify

package bootstrap

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/latencyproxy"
)

// platformDesiredState describes nodes hosts of one cluster that each run
// servicesPerNode declared services behind their own ingress site.
func platformDesiredState(nodes, servicesPerNode int) QuartermasterSection {
	qm := QuartermasterSection{
		SystemTenant: &Tenant{Alias: SystemTenantAlias, Name: "FrameWorks"},
		Clusters: []Cluster{{
			ID: "platform", Name: "Platform", Type: "central", BaseURL: "https://platform.example.com",
			OwnerTenant: TenantRef{Ref: "quartermaster.system_tenant"}, IsDefault: true, IsPlatformOfficial: true,
			Mesh: ClusterMesh{CIDR: "10.90.0.0/16", ListenPort: 51820}, Cell: "platform", Class: "platform_official",
			ControlCell: "platform", EligibleServingCells: []string{"platform"},
		}},
		RegistryScope:             &ServiceRegistryScope{Owner: "platform-registry", Clusters: []string{"platform"}, Complete: true},
		SystemTenantClusterAccess: &SystemTenantClusterAccess{DefaultClusters: true},
	}
	for n := range nodes {
		node := fmt.Sprintf("platform-%02d", n)
		qm.Nodes = append(qm.Nodes, Node{
			ID: node, ClusterID: "platform", Type: "core", ExternalIP: fmt.Sprintf("203.0.113.%d", n+1),
			WireGuard: NodeWireGuard{IP: fmt.Sprintf("10.90.0.%d", n+1), PublicKey: "key-" + node, Port: 51820},
		})
		qm.MachineServices = append(qm.MachineServices, MachineServices{NodeID: node, Services: []string{"commodore", "privateer"}})
		qm.Ingress.TLSBundles = append(qm.Ingress.TLSBundles, TLSBundle{
			ID: "bundle-" + node, ClusterID: "platform", Domains: []string{node + ".example.com"}, Email: "ops@example.com",
		})
		qm.Ingress.Sites = append(qm.Ingress.Sites, IngressSite{
			ID: "site-" + node, ClusterID: "platform", NodeID: node, Domains: []string{node + ".example.com"},
			TLSBundleID: "bundle-" + node, Kind: "physical", Upstream: IngressUpstream{Host: "10.90.0.1", Port: 8080},
		})
		for s := range servicesPerNode {
			service := fmt.Sprintf("service-%02d", s)
			qm.ServiceRegistry = append(qm.ServiceRegistry, ServiceRegistryEntry{
				ServiceName: service, Type: service, Protocol: "http", ClusterID: "platform", NodeID: node, Port: 9000 + s,
				HealthEndpoint: "/health", Metadata: map[string]string{"release": "one"},
			})
		}
	}
	return qm
}

// longestLockWait repeats statement, rolled back each time, until stop is
// closed and returns the longest time it waited for a lock.
func longestLockWait(ctx context.Context, db *sql.DB, stop <-chan struct{}, statement string) <-chan time.Duration {
	result := make(chan time.Duration, 1)
	go func() {
		var longest time.Duration
		defer func() { result <- longest }()
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return
			}
			started := time.Now()
			_, err = tx.ExecContext(ctx, statement)
			longest = max(longest, time.Since(started))
			_ = tx.Rollback()
			if err != nil {
				return
			}
		}
	}()
	return result
}

// Node enrollment, private-cluster creation and service registration all bump
// the mesh topology row, and edge health reports write node rows. None of them
// may wait for the length of a rollout.
func TestBootstrapDoesNotHoldUpEnrollmentOrHealthReports_RealPG(t *testing.T) {
	const roundTrip = 50 * time.Millisecond
	direct, dsn := startQuartermasterBootstrapRealPGWithDSN(t)
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := latencyproxy.Start(t.Context(), address.Host)
	if err != nil {
		t.Fatal(err)
	}
	address.Host = proxy.Address()
	distant, err := sql.Open("postgres", address.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = distant.Close()
		_ = proxy.Close()
	})
	reconcileQuartermasterInTransaction(t, t.Context(), direct, platformDesiredState(10, 10))
	proxy.SetRoundTrip(roundTrip)

	// The rollout adds five nodes and changes every existing registry row.
	rollout := platformDesiredState(15, 10)
	for i := range rollout.ServiceRegistry {
		rollout.ServiceRegistry[i].Metadata = map[string]string{"release": "two", "infra_role": "member"}
	}
	stop := make(chan struct{})
	topology := longestLockWait(t.Context(), direct, stop, `UPDATE quartermaster.mesh_topology_state SET updated_at = NOW() WHERE id = TRUE`)
	health := longestLockWait(t.Context(), direct, stop, `UPDATE quartermaster.infrastructure_nodes SET last_heartbeat = NOW() WHERE node_id = 'platform-00'`)
	started := time.Now()
	sections := reconcileQuartermasterInTransaction(t, t.Context(), distant, rollout)
	took := time.Since(started)
	close(stop)
	topologyWait, healthWait := <-topology, <-health
	t.Logf("rollout took %s; topology row waited at most %s, node row at most %s", took, topologyWait, healthWait)
	if len(sections.Nodes.Created) != 5 || len(sections.ServiceRegistry.Updated) != 100 || len(sections.ServiceRegistry.Created) != 50 {
		t.Fatalf("rollout sections: nodes %+v, registry created %d updated %d", sections.Nodes, len(sections.ServiceRegistry.Created), len(sections.ServiceRegistry.Updated))
	}
	if limit := 10 * roundTrip; topologyWait > limit {
		t.Errorf("the topology row was held for %s, want at most %s", topologyWait, limit)
	}
	if limit := 40 * roundTrip; healthWait > limit {
		t.Errorf("a node row was held for %s, want at most %s", healthWait, limit)
	}
}

func meshTopologyRevision(t *testing.T, db *sql.DB) (revision int64) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), `SELECT revision FROM quartermaster.mesh_topology_state`).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	return revision
}

// The topology revision still moves with every committed topology change, and
// a bootstrap that fails late leaves nothing behind, that revision included.
func TestBootstrapMovesTopologyRevisionOnlyWithCommittedChanges_RealPG(t *testing.T) {
	db := startQuartermasterBootstrapRealPG(t)
	fresh := meshTopologyRevision(t, db)
	reconcileQuartermasterInTransaction(t, t.Context(), db, platformDesiredState(2, 2))
	applied := meshTopologyRevision(t, db)
	if applied <= fresh {
		t.Fatalf("revision stayed %d after new nodes and services", applied)
	}
	reconcileQuartermasterInTransaction(t, t.Context(), db, platformDesiredState(2, 2))
	if got := meshTopologyRevision(t, db); got != applied {
		t.Fatalf("an unchanged replay moved the revision from %d to %d", applied, got)
	}

	broken := platformDesiredState(3, 2)
	broken.ServiceRegistry[len(broken.ServiceRegistry)-1].NodeID = "missing-node"
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, reconcileErr := Reconcile(t.Context(), tx, broken); reconcileErr == nil {
		t.Fatal("a service on an unknown node was accepted")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var nodes, instances, sites int
	if err := db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM quartermaster.infrastructure_nodes),
		(SELECT COUNT(*) FROM quartermaster.service_instances), (SELECT COUNT(*) FROM quartermaster.ingress_sites)`).Scan(&nodes, &instances, &sites); err != nil {
		t.Fatal(err)
	}
	if nodes != 2 || instances != 4 || sites != 2 || meshTopologyRevision(t, db) != applied {
		t.Fatalf("failed bootstrap left nodes=%d instances=%d sites=%d revision=%d", nodes, instances, sites, meshTopologyRevision(t, db))
	}

	// Outside a bootstrap every topology write still bumps the revision itself.
	if _, err := db.ExecContext(t.Context(), `UPDATE quartermaster.infrastructure_nodes SET status = 'active' WHERE node_id = 'platform-00'`); err != nil {
		t.Fatal(err)
	}
	if got := meshTopologyRevision(t, db); got != applied+1 {
		t.Fatalf("revision after a single topology write = %d, want %d", got, applied+1)
	}
}

// Nodes that move to another cluster take their instances, sites and physical
// certificates along, and a service listed twice keeps its last entry.
func TestBootstrapMovesNodesWithTheirDependents_RealPG(t *testing.T) {
	db := startQuartermasterBootstrapRealPG(t)
	reconcileQuartermasterInTransaction(t, t.Context(), db, platformDesiredState(3, 2))

	moved := platformDesiredState(3, 2)
	second := moved.Clusters[0]
	second.ID, second.Name, second.IsDefault, second.Cell, second.ControlCell = "regional", "Regional", false, "regional", "regional"
	second.Mesh.CIDR, second.EligibleServingCells = "10.91.0.0/16", []string{"regional"}
	moved.Clusters = append(moved.Clusters, second)
	moved.RegistryScope.Clusters = append(moved.RegistryScope.Clusters, "regional")
	for i := range moved.Nodes[:2] {
		moved.Nodes[i].ClusterID, moved.Ingress.TLSBundles[i].ClusterID, moved.Ingress.Sites[i].ClusterID = "regional", "regional", "regional"
	}
	for i := range moved.ServiceRegistry[:4] {
		moved.ServiceRegistry[i].ClusterID = "regional"
	}
	repeated := moved.ServiceRegistry[0]
	repeated.HealthEndpoint = "/last"
	moved.ServiceRegistry = append(moved.ServiceRegistry, repeated)
	sections := reconcileQuartermasterInTransaction(t, t.Context(), db, moved)
	if len(sections.Nodes.Updated) != 2 || len(sections.Nodes.Noop) != 1 || len(sections.ServiceRegistry.Created) != 0 || len(sections.ServiceRegistry.Stopped) != 0 {
		t.Fatalf("move: nodes %+v registry %+v", sections.Nodes, sections.ServiceRegistry)
	}
	var nodes, instances, sites, bundles int
	var health string
	if err := db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM quartermaster.infrastructure_nodes WHERE cluster_id = 'regional'),
		(SELECT COUNT(*) FROM quartermaster.service_instances WHERE cluster_id = 'regional' AND status = 'running'),
		(SELECT COUNT(*) FROM quartermaster.ingress_sites WHERE cluster_id = 'regional'),
		(SELECT COUNT(*) FROM quartermaster.tls_bundles WHERE cluster_id = 'regional'),
		(SELECT health_endpoint_override FROM quartermaster.service_instances WHERE node_id = 'platform-00' AND service_id = 'service-00')`).
		Scan(&nodes, &instances, &sites, &bundles, &health); err != nil {
		t.Fatal(err)
	}
	if nodes != 2 || instances != 4 || sites != 2 || bundles != 2 || health != "/last" {
		t.Fatalf("after the move: nodes=%d instances=%d sites=%d bundles=%d health=%q", nodes, instances, sites, bundles, health)
	}
}
