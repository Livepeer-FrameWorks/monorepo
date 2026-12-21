//go:build schema_verify

package control

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/state"
)

// TestNodeInventoryBatchKeepsTransitionsAndAtomicity_RealPG writes a snapshot that holds every kind of copy in one
// batch: new, restored, promoted to complete, unchanged but resized, deleted by the node after the report's capture
// time, and unknown to Foghorn. A failure while its events are written must leave nothing behind, including the
// report watermark, so the same report sequence still applies and records each transition exactly once.
func TestNodeInventoryBatchKeepsTransitionsAndAtomicity_RealPG(t *testing.T) {
	conn := startRealPG(t)
	previous := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(previous) })
	ctx := context.Background()
	const (
		nodeID   = "batch-node"
		tenantA  = "66666666-6666-4666-8666-66666666666a"
		tenantB  = "66666666-6666-4666-8666-66666666666b"
		captured = int64(2000)
	)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status) VALUES
('batch-new', 'vod', $1::uuid, 'ready'), ('batch-restored', 'vod', $2::uuid, 'ready'), ('batch-completed', 'vod', $1::uuid, 'ready'),
('batch-resized', 'vod', $2::uuid, 'ready'), ('batch-deleted', 'vod', $1::uuid, 'ready'), ('batch-left', 'vod', $2::uuid, 'ready')`, tenantA, tenantB)
	exec(`INSERT INTO foghorn.artifact_nodes
(artifact_hash, node_id, file_path, size_bytes, is_complete, is_orphaned, role, inventory_reported_at_ms, last_seen_at, last_emitted_version, segment_count, cached_at) VALUES
('batch-restored', $1, '/old', 1, true, true, 'origin', 1, NOW() - INTERVAL '1 hour', 0, 7, '2026-01-01'),
('batch-completed', $1, '/old', 1, false, false, 'cache', 1, NOW(), 4, 0, NOW()),
('batch-resized', $1, '/old', 1, false, false, 'cache', 1, NOW(), 5, 0, NOW()),
('batch-left', $1, '/old', 1, true, false, 'cache', 1, NOW() - INTERVAL '1 hour', 6, 0, NOW())`, nodeID)
	exec(`INSERT INTO foghorn.artifact_node_deletion_watermark (artifact_hash, node_id, deleted_at_ms) VALUES ('batch-deleted', $1, $2)`, nodeID, captured)

	var records []state.ArtifactRecord
	for _, hash := range []string{"batch-new", "batch-restored", "batch-completed", "batch-resized", "batch-deleted", "batch-unknown"} {
		records = append(records, state.ArtifactRecord{
			ArtifactHash: hash, FilePath: "/data/" + hash, SizeBytes: 10, Role: "cache", IsComplete: hash == "batch-completed",
			ReportedAtMs: captured, ReportConnectionFence: 9, ReportSeq: 3,
		})
	}
	// One artifact reported under two files is one copy, the later file.
	duplicate := records[0]
	duplicate.FilePath = "/data/batch-new-2"
	records = append(records, duplicate)

	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := conn.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec(`CREATE FUNCTION foghorn.reject_batch_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.artifact_id = 'batch-left' THEN RAISE EXCEPTION 'injected outbox failure'; END IF; RETURN NEW; END $$`)
	exec(`CREATE TRIGGER reject_batch_event BEFORE INSERT ON foghorn.artifact_event_outbox FOR EACH ROW EXECUTE FUNCTION foghorn.reject_batch_event()`)

	registerPlatformNodes(t, nodeID)
	repo := NewArtifactRepository()
	if _, err := repo.WriteNodeInventory(ctx, nodeID, records); err == nil {
		t.Fatal("the write succeeded although the sweep's LOST event could not be recorded")
	}
	if n := count(`SELECT (SELECT count(*) FROM foghorn.node_artifact_report_watermark WHERE node_id = $1)
+ (SELECT count(*) FROM foghorn.domain_event_outbox) + (SELECT count(*) FROM foghorn.artifact_event_outbox)
+ (SELECT count(*) FROM foghorn.artifact_node_copy_version_counter WHERE node_id = $1)
+ (SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND (artifact_hash = 'batch-new' OR file_path <> '/old'))`, nodeID); n != 0 {
		t.Fatalf("the failed write left %d rows behind, want none", n)
	}

	exec(`DROP TRIGGER reject_batch_event ON foghorn.artifact_event_outbox`)
	result, err := repo.WriteNodeInventory(ctx, nodeID, records)
	if err != nil {
		t.Fatal(err)
	}
	if result.Stale || result.Present != 4 || len(result.Missing) != 2 {
		t.Fatalf("write result = %+v, want 4 present copies, with batch-deleted and batch-unknown missing", result)
	}
	again, err := repo.WriteNodeInventory(ctx, nodeID, records)
	if err != nil || !again.Stale {
		t.Fatalf("replaying the applied sequence = %+v, %v, want stale", again, err)
	}

	for hash, want := range map[string]struct{ transition, tenant, role string }{
		"batch-new":       {"GAINED", tenantA, "cache"},
		"batch-restored":  {"GAINED", tenantB, "origin"},
		"batch-completed": {"UPDATED", tenantA, "cache"},
		"batch-left":      {"LOST", tenantB, "cache"},
	} {
		// The stored version is the emitted one, or 0 for LOST; both outboxes hold the event once, under one ID.
		if n := count(`SELECT count(*) FROM foghorn.artifact_event_outbox o
JOIN foghorn.domain_event_outbox d ON d.event_id = o.id AND d.aggregate_id = o.artifact_id AND d.tenant_id = o.tenant_id
JOIN foghorn.artifact_node_copy_version_counter v ON v.artifact_hash = o.artifact_id AND v.node_id = $2
JOIN foghorn.artifact_nodes an ON an.artifact_hash = o.artifact_id AND an.node_id = v.node_id
WHERE o.artifact_id = $1 AND o.tenant_id = $3::uuid AND o.payload->>'transition' = $4 AND o.payload->>'role' = $5
  AND (o.payload->>'version')::bigint = v.value
  AND an.last_emitted_version = CASE WHEN $4 = 'LOST' THEN 0 ELSE v.value END`,
			hash, nodeID, want.tenant, want.transition, want.role); n != 1 {
			t.Errorf("%s: %d matching %s events with their version recorded, want 1", hash, n, want.transition)
		}
	}
	if legacy, domain := count(`SELECT count(*) FROM foghorn.artifact_event_outbox`), count(`SELECT count(*) FROM foghorn.domain_event_outbox`); legacy != 4 || domain != 4 {
		t.Errorf("outbox rows = %d legacy, %d domain, want 4 of each", legacy, domain)
	}
	if n := count(`SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND artifact_hash = 'batch-restored'
AND role = 'origin' AND is_complete AND NOT is_orphaned AND segment_count = 7 AND cached_at = '2026-01-01' AND file_path = '/data/batch-restored'`, nodeID); n != 1 {
		t.Error("the restored origin copy lost its role, completeness, segment progress or arrival time")
	}
	if n := count(`SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND
((artifact_hash = 'batch-new' AND file_path = '/data/batch-new-2') OR (artifact_hash = 'batch-resized' AND size_bytes = 10 AND last_emitted_version = 5))`, nodeID); n != 2 {
		t.Error("the duplicated artifact's later file or the resized copy was not stored as reported")
	}
	if n := count(`SELECT count(*) FROM foghorn.artifact_nodes WHERE node_id = $1 AND artifact_hash = 'batch-deleted'`, nodeID); n != 0 {
		t.Error("a copy the node deleted after the report's capture time was written")
	}
}
