package grpc

import (
	"context"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FindClipChapterCoverage answers with the chapter CreateClip on this cell
// would cut the range from (chapterArtifactBestOverlap, the same selection the
// clip source dispatch uses), so Commodore can route a historical clip to the
// cell whose ledger holds it. The read is scoped to the request's tenant.
func (s *FoghornGRPCServer) FindClipChapterCoverage(ctx context.Context, req *foghornpb.FindClipChapterCoverageRequest) (*foghornpb.FindClipChapterCoverageResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "clip chapter coverage requires service authentication")
	}
	if _, err := uuid.Parse(req.GetTenantId()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	streamName := strings.TrimSpace(req.GetStreamInternalName())
	if streamName == "" {
		return nil, status.Error(codes.InvalidArgument, "stream_internal_name is required")
	}
	startMs, endMs := req.GetRangeStartMs(), req.GetRangeEndMs()
	if startMs <= 0 || endMs <= startMs {
		return nil, status.Error(codes.InvalidArgument, "range must be a positive wall-clock interval")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	best, err := s.chapterArtifactBestOverlap(ctx, req.GetTenantId(), streamName, startMs, endMs)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", req.GetTenantId()).Warn("Clip chapter coverage lookup failed")
		return nil, status.Error(codes.Unavailable, "chapter ledger unavailable")
	}
	if best.PlaybackArtifactHash == "" || best.OverlapEnd <= best.OverlapStart {
		return &foghornpb.FindClipChapterCoverageResponse{}, nil
	}
	return &foghornpb.FindClipChapterCoverageResponse{
		PlaybackArtifactHash: best.PlaybackArtifactHash,
		DvrArtifactHash:      best.DVRArtifactHash,
		CoveredStartMs:       best.OverlapStart,
		CoveredEndMs:         best.OverlapEnd,
	}, nil
}
