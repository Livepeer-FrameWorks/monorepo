//go:build schema_verify

package control

import (
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

func TestNodeModeVersionedWrites_RealPG(t *testing.T) {
	testNodeModeVersionedWrites(t, startRealPG(t))
}

func TestNodeModeVersionedWrites_RealYugabyte(t *testing.T) {
	conn, _, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "node_mode_version", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	testNodeModeVersionedWrites(t, conn)
}

// Every mode write raises the version. The update flow writes only over the
// version it read and over its own mode or the normal one, so an operator's
// mode stays; a node without a mode, or with one an older replica saved, is
// read at version 0.
func testNodeModeVersionedWrites(t *testing.T, conn *sql.DB) {
	ctx := useUpdateDB(t, conn)
	repo := &nodeRepositoryDB{}
	const flow = UpdateOrchestratorModeSetter
	ownedWrite := func(node string, mode state.NodeOperationalMode, read int64) (int64, bool) {
		t.Helper()
		version, saved, err := repo.SetNodeMaintenanceIfOwned(ctx, node, mode, flow, read)
		if err != nil {
			t.Fatal(err)
		}
		return version, saved
	}

	if version, saved := ownedWrite("mode-new", state.NodeModeDraining, 0); !saved || version != 1 {
		t.Fatalf("first update-flow mode of a node: version %d, saved %t", version, saved)
	}
	if version, saved := ownedWrite("mode-new", state.NodeModeNormal, 1); !saved || version != 2 {
		t.Fatalf("update flow over its own mode: version %d, saved %t", version, saved)
	}
	if _, saved := ownedWrite("mode-new", state.NodeModeDraining, 1); saved {
		t.Fatal("update flow wrote over a version it had not read")
	}
	operator, err := repo.UpsertNodeMaintenance(ctx, "mode-new", state.NodeModeMaintenance, "operator:alice")
	if err != nil || operator != 3 {
		t.Fatalf("operator write: version %d, %v; want 3", operator, err)
	}
	if _, saved := ownedWrite("mode-new", state.NodeModeNormal, 3); saved {
		t.Fatal("update flow wrote over the operator's maintenance")
	}
	if operator, err = repo.UpsertNodeMaintenance(ctx, "mode-new", state.NodeModeNormal, "operator:alice"); err != nil || operator != 4 {
		t.Fatalf("operator write: version %d, %v; want 4", operator, err)
	}
	if version, saved := ownedWrite("mode-new", state.NodeModeDraining, 4); !saved || version != 5 {
		t.Fatalf("update flow over the operator's normal mode: version %d, saved %t", version, saved)
	}

	// An older replica's write keeps version 0.
	if _, err := conn.ExecContext(ctx, `INSERT INTO foghorn.node_maintenance (node_id, mode, set_at, set_by) VALUES ('mode-old', 'normal', NOW(), 'operator:bob')`); err != nil {
		t.Fatal(err)
	}
	if version, saved := ownedWrite("mode-old", state.NodeModeDraining, 0); !saved || version != 1 {
		t.Fatalf("update flow over an older replica's normal mode: version %d, saved %t", version, saved)
	}
	records, err := repo.ListNodeMaintenance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.NodeID == "mode-new" && (record.Version != 5 || record.Mode != state.NodeModeDraining) {
			t.Fatalf("listed %+v, want draining at version 5", record)
		}
	}
}
