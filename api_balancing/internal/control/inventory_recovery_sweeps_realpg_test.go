//go:build schema_verify

package control

import (
	"context"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
)

// A node reporting an artifact says nothing about the artifact's own recovery flow, so inventory writes and presence
// refreshes leave artifacts.updated_at alone: a recording whose source handoff was never delivered is still found by
// the DVR start/stop sweep, and a finalization whose finalizer died is still reclaimable, while the recording node
// keeps reporting the recording.
func TestInventoryReportsDoNotHideStalledRecoveryFlows_RealPG(t *testing.T) {
	conn := startRealPG(t)
	previous := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(previous) })
	ctx := context.Background()
	const tenant = "55555555-5555-5555-5555-555555555555"
	const nodeID = "recording-node"

	if _, err := conn.ExecContext(ctx, `
INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, dvr_start_dispatch, updated_at)
VALUES ('dvr-handoff', 'dvr', $1::uuid, 'recording', '{"state":"source_handoff_pending"}', NOW() - INTERVAL '3 minutes'),
       ('dvr-finalizing', 'dvr', $1::uuid, 'finalizing', NULL, NOW() - INTERVAL '11 minutes')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, file_path, size_bytes, is_complete, is_orphaned, role, inventory_reported_at_ms)
VALUES ('dvr-handoff', $1, '/data/dvr/s/dvr-handoff', 10, false, false, 'origin', 1),
       ('dvr-finalizing', $1, '/data/dvr/s/dvr-finalizing', 10, false, false, 'origin', 1)`, nodeID); err != nil {
		t.Fatal(err)
	}

	registerPlatformNodes(t, nodeID)
	repo := NewArtifactRepository()
	records := []state.ArtifactRecord{
		{ArtifactHash: "dvr-handoff", ArtifactType: "dvr", FilePath: "/data/dvr/s/dvr-handoff", SizeBytes: 10, ReportConnectionFence: 9, ReportSeq: 1, ReportedAtMs: time.Now().UnixMilli()},
		{ArtifactHash: "dvr-finalizing", ArtifactType: "dvr", FilePath: "/data/dvr/s/dvr-finalizing", SizeBytes: 10, ReportConnectionFence: 9, ReportSeq: 1, ReportedAtMs: time.Now().UnixMilli()},
	}
	if _, err := repo.WriteNodeInventory(ctx, nodeID, records); err != nil {
		t.Fatal(err)
	}
	for i := range records {
		records[i].ReportSeq = 2
	}
	if res := repo.RefreshNodesPresence(ctx, []state.NodePresenceRefresh{{NodeID: nodeID, Artifacts: records}}); res[0].Err != nil {
		t.Fatal(res[0].Err)
	}

	stale, err := foghorndb.New(conn).ListStaleDVRStartObligations(ctx, foghorndb.ListStaleDVRStartObligationsParams{StaleSeconds: 120, BatchLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range stale {
		found = found || row.ArtifactHash == "dvr-handoff"
	}
	if !found {
		t.Error("the DVR start/stop sweep no longer finds a recording whose source handoff has been pending for 3 minutes once its node reported it")
	}
	if _, err := foghorndb.New(conn).ClaimDVRFinalization(ctx, foghorndb.ClaimDVRFinalizationParams{ArtifactHash: "dvr-finalizing", StaleSeconds: 600}); err != nil {
		t.Errorf("a finalization stalled for 11 minutes is not reclaimable once its node reported the recording: %v", err)
	}
}
