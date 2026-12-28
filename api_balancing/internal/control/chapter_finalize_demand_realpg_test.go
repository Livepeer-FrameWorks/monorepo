//go:build schema_verify

package control

import (
	"slices"
	"testing"
)

// The nodes a chapter's finalize waits on are the recording origins of the
// 'closed' chapters, named as GetChapterParentDVR names them: the newest copy
// of the recording that is not orphaned. A chapter already finalizing, and a
// chapter of a deleted or federated recording, waits on no node.
func TestNodesAwaitingChapterFinalize_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := GetDB()
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })
	ctx := t.Context()

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	const tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, federated_pointer)
		VALUES ('demand-dvr', 'dvr', $1, 'completed', false),
		       ('demand-idle', 'dvr', $1, 'completed', false),
		       ('demand-deleted', 'dvr', $1, 'deleted', false),
		       ('demand-pointer', 'dvr', $1, 'completed', true)`, tenant)
	exec(`INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, is_orphaned, last_seen_at)
		VALUES ('demand-dvr', 'edge-earlier', false, NOW() - INTERVAL '1 hour'),
		       ('demand-dvr', 'edge-origin', false, NOW()),
		       ('demand-dvr', 'edge-orphaned', true, NOW() + INTERVAL '1 hour'),
		       ('demand-idle', 'edge-idle', false, NOW()),
		       ('demand-deleted', 'edge-deleted', false, NOW()),
		       ('demand-pointer', 'edge-pointer', false, NOW())`)
	exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state)
		VALUES ('demand-1', 'demand-dvr', 'fixed_interval', 60, 0, 60000, 'closed'),
		       ('demand-2', 'demand-dvr', 'fixed_interval', 60, 60000, 120000, 'closed'),
		       ('demand-3', 'demand-dvr', 'fixed_interval', 60, 120000, 180000, 'finalizing'),
		       ('demand-idle-1', 'demand-idle', 'fixed_interval', 60, 0, 60000, 'finalizing'),
		       ('demand-deleted-1', 'demand-deleted', 'fixed_interval', 60, 0, 60000, 'closed'),
		       ('demand-pointer-1', 'demand-pointer', 'fixed_interval', 60, 0, 60000, 'closed')`)

	nodes, err := ListNodesAwaitingChapterFinalize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(nodes, []string{"edge-origin"}) {
		t.Fatalf("nodes awaiting chapter finalize = %v, want [edge-origin]", nodes)
	}
}
