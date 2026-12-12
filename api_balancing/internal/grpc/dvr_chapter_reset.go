package grpc

import (
	"context"
	"strings"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ResetFailedDVRChapters returns a recording's terminally failed chapters to
// the finalization queue for a platform operator. The write is scoped to the
// tenant the caller names, which must own the recording; Commodore's DVR
// registry is where the CLI learns it. Every reset is logged with the
// operator's user ID.
func (s *FoghornGRPCServer) ResetFailedDVRChapters(ctx context.Context, req *foghornpb.ResetFailedDVRChaptersRequest) (*foghornpb.ResetFailedDVRChaptersResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenantID := strings.TrimSpace(req.GetTenantId())
	dvrHash := strings.TrimSpace(req.GetDvrHash())
	chapterID := strings.TrimSpace(req.GetChapterId())
	if _, err := uuid.Parse(tenantID); err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	if dvrHash == "" {
		return nil, status.Error(codes.InvalidArgument, "dvr_hash is required")
	}
	if req.GetRefinalizeStoredSource() && !assetKeyComponent(chapterID) {
		return nil, status.Error(codes.InvalidArgument, "refinalization requires an explicit chapter ID")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	fields := logging.Fields{
		"operator_user_id": middleware.GetUserID(ctx),
		"tenant_id":        tenantID,
		"dvr_hash":         dvrHash,
		"chapter_id":       chapterID,
	}
	resetChapters := control.ResetFailedDVRChapters
	if req.GetRefinalizeStoredSource() {
		resetChapters = control.RequeueDVRChapterFromStoredSource
		fields["refinalize_stored_source"] = true
	}
	reset, err := resetChapters(ctx, tenantID, dvrHash, chapterID)
	if err != nil {
		s.logger.WithError(err).WithFields(fields).Error("Operator DVR chapter reset failed")
		return nil, status.Error(codes.Internal, "reset failed DVR chapters")
	}
	resp := &foghornpb.ResetFailedDVRChaptersResponse{}
	ids := make([]string, 0, len(reset))
	for _, c := range reset {
		resp.Chapters = append(resp.Chapters, &foghornpb.ResetDVRChapter{ChapterId: c.ChapterID, FinalizeAttempts: c.FinalizeAttempts})
		ids = append(ids, c.ChapterID)
	}
	fields["reset_chapters"] = ids
	s.logger.WithFields(fields).Info("Operator reset failed DVR chapters")
	return resp, nil
}
