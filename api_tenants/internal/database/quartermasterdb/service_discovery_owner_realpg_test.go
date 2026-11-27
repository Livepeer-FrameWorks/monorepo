//go:build schema_verify

package quartermasterdb

import (
	"database/sql"
	"encoding/json"
	"testing"
)

// A gateway runs on a host of a regional or services cluster but sends its
// auth webhook to the Foghorn of the media cluster it serves, so its auth
// control cell comes from its media-cluster assignments, never from the host.
func assertGatewayDiscoverySeparatesAssignmentFromAuthOwner(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, statement := range []string{
		`INSERT INTO quartermaster.services (service_id, name, plane, type, protocol) VALUES ('rc-gateway', 'RC gateway', 'control', 'livepeer-gateway', 'https')`,
		`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, cell_id, control_cell_id) VALUES
			('rc-regional', 'Regional services', 'central', 'https://regional.example.test', NULL, NULL),
			('rc-media-x', 'Media X', 'edge', 'https://x.example.test', 'rc-cell-x', 'rc-cell-x'),
			('rc-virtual-x', 'Private cluster served by X', 'edge', 'https://vx.example.test', NULL, 'rc-cell-x'),
			('rc-media-y', 'Media Y', 'edge', 'https://y.example.test', 'rc-cell-y', 'rc-cell-y')`,
		`INSERT INTO quartermaster.service_instances (instance_id, cluster_id, service_id, status, health_status, last_health_check, protocol, port, metadata) VALUES
			('rc-gateway-x', 'rc-regional', 'rc-gateway', 'running', 'healthy', NOW(), 'https', 443, '{"physical_cluster_id":"forged","auth_control_cell_id":"forged","wallet_address":"fixture-wallet"}'),
			('rc-gateway-xy', 'rc-regional', 'rc-gateway', 'running', 'healthy', NOW(), 'https', 443, '{}')`,
		`INSERT INTO quartermaster.service_cluster_assignments (service_instance_id, cluster_id, is_active)
			SELECT i.id, a.cluster_id, a.active FROM quartermaster.service_instances i
			JOIN (VALUES ('rc-gateway-x', 'rc-media-x', TRUE), ('rc-gateway-x', 'rc-virtual-x', TRUE), ('rc-gateway-x', 'rc-media-y', FALSE),
				('rc-gateway-xy', 'rc-media-x', TRUE), ('rc-gateway-xy', 'rc-media-y', TRUE)) AS a(instance_id, cluster_id, active)
			ON a.instance_id = i.instance_id`,
	} {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	discover := func(clusterID string) map[string]map[string]string {
		t.Helper()
		rows, err := New(db).DiscoverServicesPage(t.Context(), ServiceDiscoveryFilter{
			ServiceType: "livepeer-gateway", ClusterID: clusterID, Scope: DiscoveryScopeService,
			Pool: true, Physical: true, StaleThreshold: 300, Limit: 10,
		})
		if err != nil {
			t.Fatalf("discover gateways of %s: %v", clusterID, err)
		}
		out := map[string]map[string]string{}
		for _, row := range rows {
			if row.ClusterID != clusterID {
				t.Fatalf("discovery of %s reported %s under assignment %s", clusterID, row.InstanceID, row.ClusterID)
			}
			var metadata map[string]string
			if err := json.Unmarshal(row.Metadata, &metadata); err != nil {
				t.Fatal(err)
			}
			out[row.InstanceID] = metadata
		}
		return out
	}

	for _, clusterID := range []string{"rc-media-x", "rc-virtual-x"} {
		served := discover(clusterID)["rc-gateway-x"]
		if served == nil {
			t.Fatalf("gateway assigned to %s was not discovered", clusterID)
		}
		if served["auth_control_cell_id"] != "rc-cell-x" {
			t.Fatalf("discovery of %s: auth_control_cell_id = %q, want rc-cell-x (the cell of the media clusters the gateway serves, not its host cluster)", clusterID, served["auth_control_cell_id"])
		}
		if served["physical_cluster_id"] != "rc-regional" {
			t.Fatalf("discovery of %s: physical_cluster_id = %q, want the host cluster rc-regional", clusterID, served["physical_cluster_id"])
		}
		if served["wallet_address"] != "fixture-wallet" {
			t.Fatal("canonical ownership enrichment discarded unrelated metadata")
		}
	}

	// A gateway serving media clusters of two cells sends its webhook to one
	// Foghorn only, so no cell can prove it authorizes this cell's jobs.
	for _, clusterID := range []string{"rc-media-x", "rc-media-y"} {
		split := discover(clusterID)["rc-gateway-xy"]
		if split == nil {
			t.Fatalf("gateway assigned to %s was not discovered", clusterID)
		}
		if got := split["auth_control_cell_id"]; got != "" {
			t.Fatalf("discovery of %s: a gateway assigned across cells rc-cell-x and rc-cell-y reported auth_control_cell_id %q", clusterID, got)
		}
	}
}
