package grpc

import (
	"context"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/jobs"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// retentionChoices is nil when this cell has no Commodore connection.
var retentionChoices = func() jobs.RetentionChoices {
	if control.CommodoreClient == nil {
		return nil
	}
	return control.CommodoreClient
}

// AuditMediaRetention compares the horizons of this cell's media with the
// customers' choices for a platform operator. The read spans tenants unless the
// request names one, and every row names its owner.
func (s *FoghornGRPCServer) AuditMediaRetention(ctx context.Context, req *foghornpb.AuditMediaRetentionRequest) (*foghornpb.AuditMediaRetentionResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant := req.GetTenantId()
	if tenant != "" {
		parsed, err := uuid.Parse(tenant)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
		}
		tenant = parsed.String()
	}
	if len(req.GetAfterArtifactHash()) > 32 {
		return nil, status.Error(codes.InvalidArgument, "invalid after_artifact_hash")
	}
	choices := retentionChoices()
	if s.db == nil || choices == nil {
		return nil, status.Error(codes.Unavailable, "database or Commodore not configured")
	}
	found, checked, next, err := jobs.AuditRetention(ctx, s.db, choices, s.logger, tenant, req.GetAfterArtifactHash())
	if err != nil {
		s.logger.WithError(err).Error("Retention audit failed")
		return nil, status.Error(codes.Internal, "could not read the media of this cell")
	}
	resp := &foghornpb.AuditMediaRetentionResponse{Checked: int32(checked), NextArtifactHash: next} //nolint:gosec // one page
	for _, m := range found {
		resp.Mismatches = append(resp.Mismatches, &foghornpb.MediaRetentionMismatch{
			TenantId: m.TenantID, ArtifactHash: m.ArtifactHash, ArtifactType: m.ArtifactType, RecordingHash: m.RecordingHash,
			Status: m.Status.String, RetentionUntil: timestamppb.New(m.RetentionUntil), ChosenUntil: optionalTimestamp(m.ChosenUntil), ChoiceKnown: m.Known,
		})
	}
	return resp, nil
}
