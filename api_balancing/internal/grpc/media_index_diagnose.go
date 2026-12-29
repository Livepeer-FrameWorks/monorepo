package grpc

import (
	"context"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/jobs"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	mediaIndexDiagnosisDefaultLimit = 100
	mediaIndexDiagnosisMaxLimit     = 1000
)

// DiagnoseMediaIndexes lists the stored assets whose index the cell's MistServers no longer accept, for a
// platform operator, and with rebuild set queues index jobs within the background job's own limits. The
// reads span tenants: the caller repairs the cell, and the response names each asset's owner.
func (s *FoghornGRPCServer) DiagnoseMediaIndexes(ctx context.Context, req *foghornpb.DiagnoseMediaIndexesRequest) (*foghornpb.DiagnoseMediaIndexesResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	limit := req.GetLimit()
	if limit <= 0 {
		limit = mediaIndexDiagnosisDefaultLimit
	}
	limit = min(limit, mediaIndexDiagnosisMaxLimit)

	resp := &foghornpb.DiagnoseMediaIndexesResponse{}
	if req.GetVerifyDurations() {
		pass, err := control.VerifyStoredIndexes(ctx, s.db, "", limit, false, false)
		if err != nil {
			return nil, s.mediaIndexDiagnosisError(err, "verify stored indexes")
		}
		resp.Verified = int32(pass.Verified) //nolint:gosec // bounded by limit
		for _, m := range pass.Mismatches {
			resp.Mismatched = append(resp.Mismatched, &foghornpb.MismatchedMediaIndex{
				ArtifactHash: m.ArtifactHash, TenantId: m.TenantID, ArtifactType: m.ArtifactType,
				IndexEndMs: m.IndexEndMs, CatalogDurationMs: m.CatalogDurationMs, Reason: m.Reason,
			})
		}
	}
	required := jobs.CurrentMediaIndexRequirements()
	newest := make(map[string]int)
	for i, format := range required.Formats {
		if at, seen := newest[format]; seen {
			resp.Requirements[at].Version = max(resp.Requirements[at].Version, required.Versions[i])
			continue
		}
		newest[format] = len(resp.Requirements)
		resp.Requirements = append(resp.Requirements, &foghornpb.MediaIndexRequirement{Format: format, Version: required.Versions[i]})
	}
	if len(required.Formats) == 0 {
		return resp, nil
	}
	if req.GetRebuild() {
		queued, err := jobs.QueueMediaIndexRebuilds(ctx, s.db, required, s.logger)
		if err != nil {
			return nil, s.mediaIndexDiagnosisError(err, "queue rebuilds")
		}
		resp.Queued = int32(queued)
	}
	q := foghorndb.New(s.db)
	counts, err := q.CountMediaIndexes(ctx, foghorndb.CountMediaIndexesParams{ClusterIds: required.ClusterIDs, Formats: required.Formats, Versions: required.Versions})
	if err != nil {
		return nil, s.mediaIndexDiagnosisError(err, "counts")
	}
	for _, c := range counts {
		resp.Counts = append(resp.Counts, &foghornpb.MediaIndexCount{
			Format: c.Format, Current: c.CurrentCount, Outdated: c.OutdatedCount, Unknown: c.UnknownCount, Rebuilding: c.RebuildingCount,
		})
	}
	rows, err := q.ListOutdatedMediaIndexes(ctx, foghorndb.ListOutdatedMediaIndexesParams{
		BatchLimit: limit, ClusterIds: required.ClusterIDs, Formats: required.Formats, Versions: required.Versions,
	})
	if err != nil {
		return nil, s.mediaIndexDiagnosisError(err, "outdated indexes")
	}
	for _, row := range rows {
		item := &foghornpb.OutdatedMediaIndex{
			ArtifactHash: row.ArtifactHash, TenantId: row.TenantID, ArtifactType: row.ArtifactType, Format: row.Format,
			RequiredVersion: row.RequiredVersion, SizeBytes: row.SizeBytes, JobStatus: row.JobStatus, LastError: row.JobError,
		}
		if row.DtshVersion.Valid {
			item.Version = &row.DtshVersion.Int64
		}
		resp.Outdated = append(resp.Outdated, item)
	}
	return resp, nil
}

func (s *FoghornGRPCServer) mediaIndexDiagnosisError(err error, step string) error {
	s.logger.WithError(err).WithField("step", step).Error("Media index diagnosis failed")
	return status.Error(codes.Internal, "media index diagnosis failed: "+step)
}
