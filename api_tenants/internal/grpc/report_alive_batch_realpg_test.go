//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/latencyproxy"
)

// openDistantQuartermasterRealPG returns a direct handle, and one whose every
// round trip takes roundTrip once the returned function is called.
func openDistantQuartermasterRealPG(t *testing.T, prefix string, roundTrip time.Duration) (direct, distant *sql.DB, slow func()) {
	t.Helper()
	direct, dsn := openQuartermasterRealPGWithDSN(t, prefix)
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := latencyproxy.Start(t.Context(), address.Host)
	if err != nil {
		t.Fatal(err)
	}
	address.Host = proxy.Address()
	distant, err = sql.Open("postgres", address.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = distant.Close()
		_ = proxy.Close()
	})
	return direct, distant, func() { proxy.SetRoundTrip(roundTrip) }
}

func edgeFleetReport(edges int, healthy bool) *quartermasterpb.ReportAliveNodesRequest {
	req := &quartermasterpb.ReportAliveNodesRequest{}
	for i := range edges {
		req.Nodes = append(req.Nodes, &quartermasterpb.NodeAliveness{
			NodeId: fmt.Sprintf("fleet-edge-%03d", i), ClusterId: "fleet", IsHealthy: healthy,
			ExternalIp:   fmt.Sprintf("203.0.113.%d", i+1),
			Capabilities: &quartermasterpb.EdgeCapabilities{Ingest: true, Egress: true, Storage: true, Processing: true},
		})
	}
	return req
}

func seedEdgeFleet(t *testing.T, db *sql.DB, edges int) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url)
		VALUES ('fleet', 'Fleet', 'edge', 'https://fleet.example')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO quartermaster.infrastructure_nodes (node_id, cluster_id, node_name, node_type, status, external_ip)
		SELECT format('fleet-edge-%s', lpad(i::text, 3, '0')), 'fleet', format('Edge %s', i), 'edge', 'active', ('203.0.113.' || (i + 1))::inet
		FROM generate_series(0, $1::int - 1) i`, edges); err != nil {
		t.Fatal(err)
	}
}

// Foghorn gives a delta report 5 s. The report of a whole fleet must finish
// well inside that against a database 150 ms away, whatever the fleet's size:
// a report that times out writes nothing, and every edge then goes stale.
func TestFleetHealthReportFinishesAgainstDistantDatabase_RealPG(t *testing.T) {
	const edges = 60
	direct, distant, slow := openDistantQuartermasterRealPG(t, "fleet_report", 150*time.Millisecond)
	seedEdgeFleet(t, direct, edges)
	server := NewQuartermasterServer(distant, logging.NewLogger(), nil, nil, nil, nil, nil)

	// The first report of a process also ensures the service catalog.
	if _, err := server.ReportAliveNodes(serviceCtx(), &quartermasterpb.ReportAliveNodesRequest{
		Nodes: []*quartermasterpb.NodeAliveness{{NodeId: "unregistered-edge", IsHealthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	slow()
	count := func(health string) (n int) {
		t.Helper()
		if err := direct.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM quartermaster.service_instances
			WHERE instance_id LIKE 'edge-cap-fleet-edge-%' AND health_status = $1`, health).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, healthy := range []bool{true, false, true} {
		ctx, cancel := context.WithTimeout(serviceCtx(), 5*time.Second)
		started := time.Now()
		_, err := server.ReportAliveNodes(ctx, edgeFleetReport(edges, healthy))
		cancel()
		if err != nil {
			t.Fatalf("report of %d edges (healthy=%t) failed after %s: %v", edges, healthy, time.Since(started).Round(time.Millisecond), err)
		}
		t.Logf("report of %d edges (healthy=%t) took %s", edges, healthy, time.Since(started).Round(time.Millisecond))
		want := "unhealthy"
		if healthy {
			want = "healthy"
		}
		if got := count(want); got != edges*len(edgeServiceTypeDerivations) {
			t.Fatalf("%d capability rows are %s, want %d", got, want, edges*len(edgeServiceTypeDerivations))
		}
	}
}

// One request may name a node twice; the later entry is the newer observation.
func TestHealthReportNamingANodeTwiceKeepsTheLaterEntry_RealPG(t *testing.T) {
	db := openQuartermasterRealPG(t, "duplicate_report")
	seedEdgeFleet(t, db, 1)
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	report := edgeFleetReport(1, true)
	later := edgeFleetReport(1, true).GetNodes()[0]
	later.Capabilities.Ingest = false
	report.Nodes = append(report.Nodes, later)
	if _, err := server.ReportAliveNodes(serviceCtx(), report); err != nil {
		t.Fatal(err)
	}
	var ingest int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM quartermaster.service_instances
		WHERE instance_id = 'edge-cap-fleet-edge-000-edge-ingest' AND health_status = 'healthy'`).Scan(&ingest); err != nil {
		t.Fatal(err)
	}
	if ingest != 0 {
		t.Fatal("the earlier entry of a node named twice was applied")
	}
}
