//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const (
	erasedJobsTenant = "11111111-1111-4111-8111-111111111111"
	otherJobsTenant  = "22222222-2222-4222-8222-222222222222"
)

func execAll(t *testing.T, conn *sql.DB, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := conn.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// The periodic cleanup forgets the copies of a node that stays away and purges
// old deleted artifacts. For a tenant that is being erased both would hide an
// offline node that still has the media.
func TestPeriodicCleanupKeepsWhatAnErasureWaitsFor_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	for hash, tenant := range map[string]string{"erased": erasedJobsTenant, "other": otherJobsTenant} {
		execAll(t, conn,
			`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, backend_id) VALUES ('`+hash+`', 'vod', '`+tenant+`', 'ready', 'backend-eu')`,
			`UPDATE foghorn.artifacts SET status = 'deleted', deletion_cause = 'other' WHERE artifact_hash = '`+hash+`'`,
			`UPDATE foghorn.artifacts SET catalog_synced_rev = catalog_revision, updated_at = NOW() - INTERVAL '60 days' WHERE artifact_hash = '`+hash+`'`,
			`INSERT INTO foghorn.artifact_nodes (artifact_hash, node_id, is_orphaned, last_seen_at) VALUES ('`+hash+`', 'edge-away', true, NOW() - INTERVAL '30 days')`)
	}
	execAll(t, conn, `INSERT INTO foghorn.tenant_erasures (tenant_id) VALUES ('`+erasedJobsTenant+`')`)

	job := NewPurgeDeletedJob(PurgeDeletedConfig{DB: conn, Logger: logging.NewLogger(), Cleaner: &artifacts.Cleaner{LocalCluster: "platform-eu", S3: &fakeS3{}, LocalBackendID: "backend-eu"}})
	job.purgeArtifactBytesAndRows(t.Context())
	job.purgeStaleNodeRows(t.Context())
	orphans := NewOrphanCleanupJob(OrphanCleanupConfig{DB: conn, Logger: logging.NewLogger()})
	orphans.cleanupStaleRegistryEntries(t.Context())

	var left []string
	rows, err := conn.QueryContext(t.Context(), `SELECT a.artifact_hash || ':' || COALESCE(n.node_id, '') FROM foghorn.artifacts a LEFT JOIN foghorn.artifact_nodes n USING (artifact_hash)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		left = append(left, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, []string{"erased:edge-away"}) {
		t.Fatalf("left %v, want only the erased tenant's artifact with its node", left)
	}
}

// A node that comes back with a file of an erased account deletes it, and the
// file does not become an artifact again.
func TestReturningNodeDeletesErasedCopies_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	execAll(t, conn,
		`INSERT INTO foghorn.tenant_erasures (tenant_id, closed_at) VALUES ('`+erasedJobsTenant+`', NOW())`,
		`INSERT INTO foghorn.tenant_erasure_assets (asset_key, tenant_id, artifact_type) VALUES ('erased-clip', '`+erasedJobsTenant+`', 'clip'), ('erased-dvr', '`+erasedJobsTenant+`', 'dvr')`)
	for _, node := range []string{"edge-1", "edge-2"} {
		sm.SetNodeArtifacts(node, []*ipcpb.StoredArtifact{
			{ClipHash: "erased-clip", FilePath: "/data/clips/erased-clip.mp4", ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP},
			{ClipHash: "erased-dvr", FilePath: "/data/dvr/s/erased-dvr", ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_DVR},
			{ClipHash: "other-clip", FilePath: "/data/clips/other-clip.mp4", ArtifactType: ipcpb.ArtifactEvent_ARTIFACT_TYPE_CLIP},
		}, state.ArtifactReportOrder{Fence: 1, Seq: 1})
	}
	commodore := &mockCommodoreClient{resolveClipHashFn: func(context.Context, string) (*commodorepb.ResolveClipHashResponse, error) {
		return &commodorepb.ResolveClipHashResponse{Found: true, TenantId: otherJobsTenant, StreamInternalName: "show"}, nil
	}}
	r := newTestReconciler(t, conn, &mockReconcilerS3Client{}, commodore, func(string, *ipcpb.FreezeRequest) error { return nil })
	var sent []string
	r.sendDelete = func(node, kind, hash string) error { sent = append(sent, node+" "+kind+" "+hash); return nil }
	if indexed := r.reconcileOrphaned(t.Context()); indexed != 1 {
		t.Errorf("indexed %d artifacts, want the other account's", indexed)
	}
	slices.Sort(sent)
	if want := []string{"edge-1 clip erased-clip", "edge-1 dvr erased-dvr", "edge-2 clip erased-clip", "edge-2 dvr erased-dvr"}; !slices.Equal(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
	if len(commodore.clipCalls) != 1 {
		t.Errorf("asked the catalog for %v", commodore.clipCalls)
	}
}
