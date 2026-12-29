//go:build schema_verify

package grpc

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
)

// The database keeps when a node left, whoever writes the status, and
// Quartermaster tells it to Foghorn.
func TestNodeDepartureTime_RealPG(t *testing.T) {
	db := openQuartermasterRealPG(t, "fw-node-departure")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	terminalAt := func(node string) sql.NullTime {
		t.Helper()
		var at sql.NullTime
		if err := db.QueryRow(`SELECT terminal_at FROM quartermaster.infrastructure_nodes WHERE node_id = $1`, node).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	exec(`INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url, previous_control_cell_id)
		VALUES ('departure', 'Departure', 'edge', 'https://departure.test', NULL), ('moved', 'Moved', 'edge', 'https://moved.test', 'old-cell')`)
	for node, cluster := range map[string]string{"leaves": "departure", "stays": "departure", "reported": "departure", "in-moved-cluster": "moved"} {
		exec(`INSERT INTO quartermaster.infrastructure_nodes (node_id, cluster_id, node_name, node_type, status) VALUES ($1, $2, $1, 'edge', 'active')`, node, cluster)
	}
	exec(`UPDATE quartermaster.infrastructure_nodes SET control_cell_id = 'some-cell' WHERE node_id = 'reported'`)

	t.Run("follows the status", func(t *testing.T) {
		if at := terminalAt("leaves"); at.Valid {
			t.Fatalf("active node left at %v", at.Time)
		}
		exec(`UPDATE quartermaster.infrastructure_nodes SET status = 'retired' WHERE node_id = 'leaves'`)
		first := terminalAt("leaves")
		if age := time.Since(first.Time); !first.Valid || age < -time.Minute || age > time.Minute {
			t.Fatalf("terminal_at = %v, want now", first)
		}
		exec(`UPDATE quartermaster.infrastructure_nodes SET status = 'evicted', updated_at = NOW() WHERE node_id = 'leaves'`)
		if again := terminalAt("leaves"); !again.Time.Equal(first.Time) {
			t.Errorf("the second terminal status moved the time from %v to %v", first.Time, again.Time)
		}
		exec(`UPDATE quartermaster.infrastructure_nodes SET status = 'active' WHERE node_id = 'leaves'`)
		if at := terminalAt("leaves"); at.Valid {
			t.Errorf("a node that returned kept %v", at.Time)
		}
	})

	t.Run("is backfilled no earlier than the change", func(t *testing.T) {
		exec(`UPDATE quartermaster.infrastructure_nodes SET status = 'evicted' WHERE node_id = 'leaves'`)
		exec(`UPDATE quartermaster.infrastructure_nodes SET terminal_at = NULL, updated_at = (NOW() - INTERVAL '3 days') AT TIME ZONE 'UTC' WHERE node_id = 'leaves'`)
		backfill, err := dbsql.Content.ReadFile("migrations/quartermaster/v0.3.26/postdeploy/001_backfill_node_terminal_at.sql")
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			exec(string(backfill))
			if at := terminalAt("leaves"); !at.Valid || time.Since(at.Time) > 72*time.Hour || time.Since(at.Time) < 59*time.Hour {
				t.Errorf("terminal_at = %v, want up to twelve hours after the change three days ago", at)
			}
		}
		if at := terminalAt("stays"); at.Valid {
			t.Errorf("active node was given %v", at.Time)
		}
	})

	t.Run("reaches Foghorn", func(t *testing.T) {
		server := NewQuartermasterServer(db, logrus.New(), nil, nil, nil, nil, nil)
		resp, err := server.ListTerminalNodes(serviceCtx(), &quartermasterpb.ListTerminalNodesRequest{NodeIds: []string{"leaves", "stays", "reported", "in-moved-cluster", "unknown"}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(resp.GetNodeIds(), []string{"leaves"}) || !resp.GetTerminalAt()["leaves"].AsTime().Equal(terminalAt("leaves").Time) || len(resp.GetTerminalAt()) != 1 {
			t.Errorf("answer = %v, want leaves with its time", resp)
		}
		if want := []string{"leaves", "stays"}; !slices.Equal(resp.GetUnreportedNodeIds(), want) {
			t.Errorf("unreported = %v, want %v", resp.GetUnreportedNodeIds(), want)
		}
		exec(`UPDATE quartermaster.infrastructure_nodes SET terminal_at = NULL WHERE node_id = 'leaves'`)
		resp, err = server.ListTerminalNodes(serviceCtx(), &quartermasterpb.ListTerminalNodesRequest{NodeIds: []string{"leaves"}})
		if err != nil || len(resp.GetNodeIds()) != 1 || len(resp.GetTerminalAt()) != 0 {
			t.Errorf("answer = %v, %v; want the node without a time", resp, err)
		}
	})
}
