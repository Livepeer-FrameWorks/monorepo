package grpc

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Caller surface for chapter metadata. Chapters are produced by the
// finalization queue as canonical .mkv VOD artifacts
// (origin_type='dvr_chapter', library_visible=false). This RPC surface
// reads the chapter row + its playback artifact; it never builds
// manifests.
//
// All operate on UTC epoch ranges.

const minAutomaticChapterIntervalSeconds int32 = 3600

// RetrieveDVRChapter returns the chapter metadata for a single range.
// A range without a stored row is found only when ListDVRChapters lists
// it with the same boundaries; it is returned as open and unplayable
// without writing a chapter row.
func (s *FoghornGRPCServer) RetrieveDVRChapter(ctx context.Context, req *foghorncontrolpb.RetrieveDVRChapterRequest) (*foghorncontrolpb.RetrieveDVRChapterResponse, error) {
	if req.GetDvrArtifactId() == "" {
		return nil, status.Error(codes.InvalidArgument, "dvr_artifact_id is required")
	}
	if req.GetEndMs() <= req.GetStartMs() {
		return nil, status.Error(codes.InvalidArgument, "end_ms must be greater than start_ms")
	}
	mode := req.GetMode()
	switch mode {
	case "", control.ChapterModeWindowSized, control.ChapterModeFixedInterval:
	default:
		return nil, status.Errorf(codes.InvalidArgument, "invalid mode: %q", mode)
	}
	if mode == control.ChapterModeFixedInterval && req.GetIntervalSeconds() < minAutomaticChapterIntervalSeconds {
		return nil, status.Errorf(codes.InvalidArgument, "interval_seconds must be at least %d for fixed_interval mode", minAutomaticChapterIntervalSeconds)
	}
	if err := s.assertChapterTenant(ctx, req.GetDvrArtifactId(), req.GetTenantId()); err != nil {
		return nil, err
	}
	intervalSeconds := req.GetIntervalSeconds()
	if mode == "" || mode == control.ChapterModeWindowSized {
		policy, hasPolicy, policyErr := control.ReadDVRChapterPolicy(ctx, req.GetDvrArtifactId())
		if policyErr != nil {
			return nil, status.Error(codes.Internal, "failed to read chapter policy")
		}
		if !hasPolicy && mode == "" {
			return nil, status.Error(codes.FailedPrecondition, "DVR has no chapter policy")
		}
		if hasPolicy {
			if mode == "" {
				mode = policy.Mode
			}
			intervalSeconds = policy.EffectiveIntervalSeconds()
		}
	}
	// The request names an exact range: the chapter's scheduled one, or the one
	// a chapter list reported for it. A stored chapter that starts there with
	// another end is a different range.
	row, err := control.GetChapterForRange(ctx, req.GetDvrArtifactId(), mode, intervalSeconds, req.GetStartMs(), req.GetEndMs())
	if err != nil {
		if errors.Is(err, control.ErrChapterRangeMismatch) {
			return nil, status.Error(codes.NotFound, "chapter not found")
		}
		if errors.Is(err, sql.ErrNoRows) {
			rows, _, virtualErr := control.ListVirtualChaptersForArtifact(ctx, req.GetDvrArtifactId(), mode, intervalSeconds,
				req.GetStartMs(), req.GetEndMs(), 2, "")
			if virtualErr != nil {
				s.logger.WithError(virtualErr).WithField("dvr_artifact_id", req.GetDvrArtifactId()).Error("Failed to read virtual chapter")
				return nil, status.Error(codes.Internal, "failed to read chapter")
			}
			for i := range rows {
				if rows[i].StartMs == req.GetStartMs() && rows[i].EndMs == req.GetEndMs() {
					row = &rows[i]
					break
				}
			}
			if row == nil {
				return nil, status.Error(codes.NotFound, "chapter not found")
			}
		} else {
			s.logger.WithError(err).WithField("dvr_artifact_id", req.GetDvrArtifactId()).Error("Failed to read chapter row")
			return nil, status.Error(codes.Internal, "failed to read chapter")
		}
	}
	resp := &foghorncontrolpb.RetrieveDVRChapterResponse{
		ChapterId:    row.ChapterID,
		State:        row.State,
		IsCurrent:    row.IsCurrent,
		HasGaps:      row.HasGaps,
		SegmentCount: row.SegmentCount,
		StartMs:      row.StartMs,
		EndMs:        row.EndMs,
	}
	if row.PlaybackArtifactHash.Valid {
		resp.PlaybackArtifactHash = row.PlaybackArtifactHash.String
	}
	if row.PlaybackID.Valid {
		resp.PlaybackId = row.PlaybackID.String
	}
	if row.LastFailureReason.Valid {
		resp.LastFailureReason = row.LastFailureReason.String
	}
	if row.ActualMediaStartMs.Valid {
		resp.ActualMediaStartMs = row.ActualMediaStartMs.Int64
	}
	if row.ActualMediaEndMs.Valid {
		resp.ActualMediaEndMs = row.ActualMediaEndMs.Int64
	}
	return resp, nil
}

// ListDVRChapters returns a paginated chapter index for player UI.
// Virtual chapters (computed from the artifact's policy) overlay
// materialized rows so the player can address a chapter whose start
// has passed before the sweeper opens its row.
func (s *FoghornGRPCServer) ListDVRChapters(ctx context.Context, req *foghorncontrolpb.ListDVRChaptersRequest) (*foghorncontrolpb.ListDVRChaptersResponse, error) {
	if req.GetDvrArtifactId() == "" {
		return nil, status.Error(codes.InvalidArgument, "dvr_artifact_id is required")
	}
	if err := s.assertChapterTenant(ctx, req.GetDvrArtifactId(), req.GetTenantId()); err != nil {
		return nil, err
	}
	if req.GetPagination() != nil {
		return s.listSavedDVRChapters(ctx, req)
	}
	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = 200
	}
	if pageSize > 1000 {
		pageSize = 1000
	}
	mode := req.GetMode()
	if mode == control.ChapterModeFixedInterval {
		if req.GetIntervalSeconds() <= 0 {
			return nil, status.Error(codes.InvalidArgument, "interval_seconds is required for fixed_interval mode")
		}
		if req.GetIntervalSeconds() < minAutomaticChapterIntervalSeconds {
			return nil, status.Errorf(codes.InvalidArgument, "interval_seconds must be at least %d for fixed_interval mode", minAutomaticChapterIntervalSeconds)
		}
		maxRangeMs, err := control.DVRChapterMaxRangeMs(ctx, s.db, req.GetDvrArtifactId(), "")
		if err != nil {
			return nil, status.Error(codes.NotFound, "DVR artifact not found")
		}
		if int64(req.GetIntervalSeconds())*1000 > maxRangeMs {
			return nil, status.Errorf(codes.InvalidArgument, "interval_seconds exceeds maximum %d", maxRangeMs/1000)
		}
	}
	rows, nextToken, err := control.ListVirtualChaptersForArtifact(
		ctx,
		req.GetDvrArtifactId(),
		mode,
		req.GetIntervalSeconds(),
		req.GetRangeStartMs(),
		req.GetRangeEndMs(),
		pageSize,
		req.GetPageToken(),
	)
	if err != nil {
		s.logger.WithError(err).Error("Failed to list chapters")
		return nil, status.Error(codes.Internal, "failed to list chapters")
	}
	out := make([]*foghorncontrolpb.ChapterRef, 0, len(rows))
	for _, r := range rows {
		ref := &foghorncontrolpb.ChapterRef{
			ChapterId:       r.ChapterID,
			Mode:            r.Mode,
			IntervalSeconds: r.IntervalSeconds.Int32,
			StartMs:         r.StartMs,
			EndMs:           r.EndMs,
			IsCurrent:       r.IsCurrent,
			State:           r.State,
			HasGaps:         r.HasGaps,
			SegmentCount:    r.SegmentCount,
		}
		if r.PlaybackArtifactHash.Valid {
			ref.PlaybackArtifactHash = r.PlaybackArtifactHash.String
		}
		if r.PlaybackID.Valid {
			ref.PlaybackId = r.PlaybackID.String
		}
		if r.LastFailureReason.Valid {
			ref.LastFailureReason = r.LastFailureReason.String
		}
		if r.ActualMediaStartMs.Valid {
			ref.ActualMediaStartMs = r.ActualMediaStartMs.Int64
		}
		if r.ActualMediaEndMs.Valid {
			ref.ActualMediaEndMs = r.ActualMediaEndMs.Int64
		}
		out = append(out, ref)
	}
	return &foghorncontrolpb.ListDVRChaptersResponse{
		Chapters:      out,
		NextPageToken: nextToken,
	}, nil
}

// assertChapterTenant verifies the tenant_id on the request matches the
// artifact's owner. Empty tenant_id on the request is allowed for
// internal callers (federation / sweeper); external HTTP exposure
// should always pass a tenant_id (api_gateway enforces).
func (s *FoghornGRPCServer) assertChapterTenant(ctx context.Context, artifactHash, claimedTenantID string) error {
	if claimedTenantID == "" {
		return nil
	}
	tenantID, err := foghorndb.New(s.db).GetDVRArtifactTenantID(ctx, artifactHash)
	if err != nil {
		return status.Error(codes.NotFound, "DVR artifact not found")
	}
	if tenantID != claimedTenantID {
		return status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	return nil
}
