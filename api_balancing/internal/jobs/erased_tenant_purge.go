package jobs

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_balancing/internal/artifacts"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// PurgeErasedTenantArtifacts frees the bytes and rows of the given deleted
// artifacts of a tenant that is being erased, without the retention every other
// deletion has. Artifacts whose deletion the catalog has not acknowledged, or
// that a node still has a copy of, are passed over. It returns how many it
// purged and the errors of the ones it could not.
func PurgeErasedTenantArtifacts(ctx context.Context, db *sql.DB, cleaner *artifacts.Cleaner, logger logging.Logger, tenantID string, hashes []string) (int, error) {
	if cleaner == nil {
		return 0, errors.New("this cell has no storage client to free artifacts with")
	}
	queries := foghorndb.New(db)
	if _, err := queries.AdoptCellStoreForErasedTenantArtifacts(ctx, foghorndb.AdoptCellStoreForErasedTenantArtifactsParams{
		TenantID: tenantID, LocalClusterID: cleaner.LocalCluster, ServedClusterIds: control.ServedClustersSnapshot(),
	}); err != nil {
		return 0, err
	}
	rows, err := queries.ListErasedTenantPurgeableArtifacts(ctx, foghorndb.ListErasedTenantPurgeableArtifactsParams{TenantID: tenantID, ArtifactHashes: hashes})
	if err != nil {
		return 0, err
	}
	job := &PurgeDeletedJob{db: db, logger: logger, cleaner: cleaner}
	purged := 0
	var failures []error
	for _, r := range rows {
		if ctx.Err() != nil {
			return purged, errors.Join(append(failures, ctx.Err())...)
		}
		if err := job.purgeArtifactRow(ctx, purgeRow{r.ArtifactHash, r.ArtifactType, r.ATenantID, r.StreamInternalName, r.Format, r.StorageClusterID, r.OriginClusterID, r.VodS3Key, r.S3Url, r.SyncObjectKey, r.ActiveObjectKey, r.ActiveDtshKey, r.OriginalS3Key, r.DurableBackendLocal, r.BackendID, r.Status.String, r.FederatedPointer, true}); err != nil {
			failures = append(failures, err)
			continue
		}
		purged++
	}
	return purged, errors.Join(failures...)
}
