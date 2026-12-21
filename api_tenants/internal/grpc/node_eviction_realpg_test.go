//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNodeEviction_RealPG(t *testing.T) {
	verifyNodeEviction(t, openQuartermasterRealPG(t, "fw-node-eviction"))
}

func TestNodeEviction_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "quartermaster_node_eviction", "quartermaster")
	if !ok {
		t.Skip("requires shared Yugabyte contract fixture")
	}
	verifyNodeEviction(t, db)
}

// verifyNodeEviction checks that nothing but an operator or service returns an
// evicted node or its instances to operation.
func verifyNodeEviction(t *testing.T, db *sql.DB) { //nolint:funlen // One engine fixture covers every path that writes node or instance state.
	t.Helper()
	server := NewQuartermasterServer(db, logrus.New(), nil, nil, nil, nil, nil)
	server.SetEventTokenHasher(testEventTokenHasher(t))
	f := &edgeEnrollmentFixture{db: db, server: server}
	const evict = `UPDATE quartermaster.infrastructure_nodes SET status = 'evicted' WHERE node_id = $1`

	setStatus := func(ctx context.Context, node, next string) error {
		_, err := server.UpdateNodeStatus(ctx, &quartermasterpb.UpdateNodeStatusRequest{NodeId: node, Status: next})
		return err
	}
	report := func(node, cluster string) error {
		_, err := server.ReportAliveNodes(serviceCtx(), &quartermasterpb.ReportAliveNodesRequest{Nodes: []*quartermasterpb.NodeAliveness{{
			NodeId: node, ClusterId: cluster, IsHealthy: true, ExternalIp: "203.0.113.10",
			Capabilities: &quartermasterpb.EdgeCapabilities{Ingest: true, Egress: true},
		}}})
		return err
	}
	requireEvicted := func(t *testing.T, node string) {
		t.Helper()
		var nodeStatus string
		var live int
		if err := db.QueryRow(`SELECT status, (SELECT COUNT(*) FROM quartermaster.service_instances si
			WHERE si.node_id = n.node_id AND (si.status IN ('running', 'starting') OR si.health_status = 'healthy'))
			FROM quartermaster.infrastructure_nodes n WHERE node_id = $1`, node).Scan(&nodeStatus, &live); err != nil {
			t.Fatal(err)
		}
		if nodeStatus != "evicted" || live != 0 {
			t.Fatalf("node status %q with %d live instances, want evicted with none", nodeStatus, live)
		}
	}
	// evictedNode enrolls a node that reports edge services and also runs a
	// registered service, then evicts it.
	evictedNode := func(t *testing.T) (edgeEnrollmentScope, string) {
		t.Helper()
		scope := f.scope(t)
		node := "node-" + scope.cluster
		f.enroll(t, scope, node)
		if err := report(node, scope.cluster); err != nil {
			t.Fatal(err)
		}
		cluster := scope.cluster
		if _, err := server.BootstrapService(serviceCtx(), &quartermasterpb.BootstrapServiceRequest{
			Type: "bridge", ClusterId: &cluster, NodeId: &node, Port: 18000, Host: "203.0.113.10", Protocol: "http",
		}); err != nil {
			t.Fatalf("register service: %v", err)
		}
		if err := setStatus(serviceCtx(), node, "evicted"); err != nil {
			t.Fatalf("evict: %v", err)
		}
		requireEvicted(t, node)
		return scope, node
	}

	t.Run("eviction is repeatable and works in a disabled cluster", func(t *testing.T) {
		scope := f.scope(t)
		node := "node-" + scope.cluster
		f.enroll(t, scope, node)
		if err := report(node, scope.cluster); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE quartermaster.infrastructure_clusters SET is_active = false WHERE cluster_id = $1`, scope.cluster)
		for range 2 {
			if err := setStatus(serviceCtx(), node, "evicted"); err != nil {
				t.Fatalf("evict: %v", err)
			}
			requireEvicted(t, node)
		}
		f.exec(t, `UPDATE quartermaster.infrastructure_clusters SET is_active = true WHERE cluster_id = $1`, scope.cluster)
		if err := report(node, scope.cluster); err != nil {
			t.Fatal(err)
		}
		requireEvicted(t, node)
	})

	t.Run("owner cannot replace or undo it", func(t *testing.T) {
		scope, node := evictedNode(t)
		owner := tenantCtx(scope.tenant, "owner")
		for _, next := range []string{"retired", "active", "offline", "maintenance"} {
			if err := setStatus(owner, node, next); status.Code(err) != codes.PermissionDenied {
				t.Errorf("owner set %s: %v, want PermissionDenied", next, err)
			}
		}
		if err := setStatus(owner, node, "evicted"); err != nil {
			t.Errorf("owner repeated the status: %v", err)
		}
		requireEvicted(t, node)
	})

	t.Run("reports and registrations leave it evicted", func(t *testing.T) {
		scope, node := evictedNode(t)
		cluster := scope.cluster
		if err := report(node, cluster); err != nil {
			t.Fatal(err)
		}
		for name, nodeID := range map[string]*string{"named node": &node, "matched by address": nil} {
			_, err := server.BootstrapService(serviceCtx(), &quartermasterpb.BootstrapServiceRequest{
				Type: "bridge", ClusterId: &cluster, NodeId: nodeID, Port: 18000, Host: "203.0.113.10", Protocol: "http",
			})
			if status.Code(err) != codes.FailedPrecondition {
				t.Errorf("%s: BootstrapService = %v, want FailedPrecondition", name, err)
			}
		}
		requireEvicted(t, node)
	})

	t.Run("a verdict from a poll already under way is dropped", func(t *testing.T) {
		_, node := evictedNode(t)
		rows, err := db.Query(`SELECT instance_id FROM quartermaster.service_instances WHERE node_id = $1`, node)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Close(); err != nil || len(ids) == 0 {
			t.Fatalf("instances %v: %v", ids, err)
		}
		for _, id := range ids {
			if _, err := quartermasterdb.New(db).PersistServiceHealthStatus(context.Background(), quartermasterdb.PersistServiceHealthStatusParams{InstanceID: id, Status: "healthy"}); err != nil {
				t.Fatal(err)
			}
		}
		requireEvicted(t, node)
	})

	t.Run("a write that overlaps the eviction does not start instances", func(t *testing.T) {
		for name, call := range map[string]func(scope edgeEnrollmentScope, node string) error{
			"report": func(scope edgeEnrollmentScope, node string) error { return report(node, scope.cluster) },
			"registration": func(scope edgeEnrollmentScope, node string) error {
				_, err := server.BootstrapService(serviceCtx(), &quartermasterpb.BootstrapServiceRequest{
					Type: "bridge", ClusterId: &scope.cluster, NodeId: &node, Port: 18000, Host: "203.0.113.10", Protocol: "http",
				})
				if status.Code(err) != codes.FailedPrecondition {
					return fmt.Errorf("BootstrapService = %w, want FailedPrecondition", err)
				}
				return nil
			},
		} {
			scope := f.scope(t)
			node := "node-" + scope.cluster
			f.enroll(t, scope, node)
			err, early := f.commitDuring(t, evict, []any{node}, func() error { return call(scope, node) })
			if err != nil || early {
				t.Fatalf("%s: err=%v returned before the eviction committed=%v", name, err, early)
			}
			requireEvicted(t, node)
		}
	})

	t.Run("unbinding the fingerprint does not reactivate the node", func(t *testing.T) {
		scope, node := evictedNode(t)
		var binding string
		if err := db.QueryRow(`SELECT id::text FROM quartermaster.node_fingerprints WHERE node_id = $1`, node).Scan(&binding); err != nil {
			t.Fatal(err)
		}
		if _, err := server.UnbindNodeFingerprint(fingerprintOperatorCtx(), &quartermasterpb.UnbindNodeFingerprintRequest{NodeId: node, FingerprintId: binding, Reason: "replaced"}); err != nil {
			t.Fatalf("unbind: %v", err)
		}
		if _, err := server.BootstrapEdgeNode(context.Background(), f.enrollRequest(scope, node)); status.Code(err) != codes.PermissionDenied {
			t.Errorf("enrollment after unbind: %v, want PermissionDenied", err)
		}
		requireEvicted(t, node)
	})
}
