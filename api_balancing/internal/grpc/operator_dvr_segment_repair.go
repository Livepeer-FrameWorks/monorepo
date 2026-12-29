package grpc

import (
	"context"

	"frameworks/api_balancing/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// PlanDVRSegmentRepair, CommitDVRSegmentRepair and SettleDVRSegmentRepairChapter
// are the operator segment-ledger repair; control implements them.
func (s *FoghornGRPCServer) PlanDVRSegmentRepair(ctx context.Context, req *foghornpb.PlanDVRSegmentRepairRequest) (*foghornpb.PlanDVRSegmentRepairResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	return control.PlanDVRSegmentRepair(ctx, req)
}

func (s *FoghornGRPCServer) CommitDVRSegmentRepair(ctx context.Context, req *foghornpb.CommitDVRSegmentRepairRequest) (*foghornpb.CommitDVRSegmentRepairResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	return control.CommitDVRSegmentRepair(ctx, req, ctxkeys.GetUserID(ctx))
}

func (s *FoghornGRPCServer) SettleDVRSegmentRepairChapter(ctx context.Context, req *foghornpb.SettleDVRSegmentRepairChapterRequest) (*foghornpb.SettleDVRSegmentRepairChapterResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	return control.SettleDVRSegmentRepairChapter(ctx, req)
}

func (s *FoghornGRPCServer) ListUnrecordedRestoreChapters(ctx context.Context, req *foghornpb.ListUnrecordedRestoreChaptersRequest) (*foghornpb.ListUnrecordedRestoreChaptersResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	return control.ListUnrecordedRestoreChapters(ctx, req)
}
