//go:build schema_verify

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

// A deletion reaches the catalog with the next pass, however long the retry
// delay is that earlier failed projections of the artifact left, and also when
// it commits while such a projection is failing.
func TestCatalogProjectionOfADeletionDoesNotWaitForEarlierFailures_RealPG(t *testing.T) {
	const tenant = "7a1e0000-0000-4000-8000-0000000000c2"
	const origin = "deletion-projection-eu"
	for name, tc := range map[string]struct {
		hash          string
		duringFailure bool
	}{
		"deleted between passes":            {"deleteprojection0000000000000001", false},
		"deleted while a projection failed": {"deleteprojection0000000000000002", true},
	} {
		t.Run(name, func(t *testing.T) {
			conn := startRealPGForCleanup(t)
			ctx := context.Background()
			if _, err := conn.ExecContext(ctx, `INSERT INTO foghorn.artifacts
				(artifact_hash, artifact_type, tenant_id, status, origin_cluster_id, catalog_projection_attempts)
				VALUES ($1, 'vod', $2::uuid, 'ready', $3, 9)`, tc.hash, tenant, origin); err != nil {
				t.Fatalf("seed artifact: %v", err)
			}
			softDelete := func() {
				if _, err := conn.ExecContext(ctx, `UPDATE foghorn.artifacts SET status = 'deleted', updated_at = NOW()
					WHERE artifact_hash = $1`, tc.hash); err != nil {
					t.Errorf("delete artifact: %v", err)
				}
			}
			var deletions int
			commodore := &mockCommodoreClient{
				snapshotRespFn: func(req *commodorepb.UpdateArtifactCatalogSnapshotRequest) (*commodorepb.UpdateArtifactCatalogSnapshotResponse, error) {
					if req.GetDeleted() {
						deletions++
						return &commodorepb.UpdateArtifactCatalogSnapshotResponse{Found: true, CurrentRevision: req.GetSourceRevision()}, nil
					}
					if tc.duringFailure {
						softDelete()
					}
					return nil, errors.New("rejected")
				},
			}
			r := newTestReconciler(t, conn, nil, commodore, nil)
			r.interval = 5 * time.Minute
			r.clusterID = origin

			if advanced, _ := r.projectCommodoreArtifactState(ctx); advanced != 0 {
				t.Fatalf("rejected projection advanced %d rows", advanced)
			}
			if !tc.duringFailure {
				if _, scanned := r.projectCommodoreArtifactState(ctx); scanned != 0 {
					t.Fatalf("a rejected row is projected again at once: scanned %d", scanned)
				}
				softDelete()
			}
			if advanced, _ := r.projectCommodoreArtifactState(ctx); advanced != 1 || deletions != 1 {
				t.Fatalf("the deletion waits for the delay of the earlier failure: advanced %d, deletions sent %d", advanced, deletions)
			}
		})
	}
}
