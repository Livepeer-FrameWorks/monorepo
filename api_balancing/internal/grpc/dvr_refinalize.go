package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// dvrRefinalizeTimeout bounds one operator repair: the upload retry window
// plus the classification, chapter and completion writes.
func dvrRefinalizeTimeout() time.Duration {
	return time.Duration(control.FinalizeRetrySeconds)*time.Second + 2*time.Minute
}

// RefinalizeDVR finalizes again, for a platform operator, a recording that
// failed with no playable segments and now has stored segments, or completes
// a partial recording whose lost segments are all stored now. The hash
// resolves its own owner tenant: the operator repairs another tenant's
// recording on purpose, and the platform-operator session check is the
// authorization boundary. The repair runs detached from the caller's deadline
// so a disconnecting CLI cannot leave it half done.
func (s *FoghornGRPCServer) RefinalizeDVR(ctx context.Context, req *foghornpb.RefinalizeDVRRequest) (*foghornpb.RefinalizeDVRResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	dvrHash := strings.TrimSpace(req.GetDvrHash())
	if dvrHash == "" {
		return nil, status.Error(codes.InvalidArgument, "dvr_hash is required")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	q := foghorndb.New(s.db)
	tenantID, err := q.GetDVROwnerTenant(ctx, dvrHash)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && tenantID == "") {
		return nil, status.Error(codes.NotFound, "DVR recording not found on this cell")
	}
	if err != nil {
		return nil, s.dvrDiagnosisError(err, dvrHash, "owner")
	}
	owner, err := q.GetDVRReportAuthorization(ctx, foghorndb.GetDVRReportAuthorizationParams{ArtifactHash: dvrHash, TenantID: tenantID})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, s.dvrDiagnosisError(err, dvrHash, "recording node")
	}

	fields := logging.Fields{
		"dvr_hash": dvrHash, "tenant_id": tenantID, "operator_user_id": ctxkeys.GetUserID(ctx),
		"operator_tenant_id": ctxkeys.GetTenantID(ctx),
	}
	s.logger.WithFields(fields).Info("Operator requested DVR refinalization")
	repairCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dvrRefinalizeTimeout())
	defer cancel()
	result, err := control.RepairFailedDVR(repairCtx, dvrHash, tenantID, owner.DispatchNode)
	if err == nil && result.NoOp && result.ArtifactStatus == "completed_partial" {
		result, err = control.RepairPartialDVR(repairCtx, dvrHash, tenantID, owner.DispatchNode)
	}
	fields["status"] = result.ArtifactStatus
	if err != nil {
		s.logger.WithError(err).WithFields(fields).Error("Operator DVR refinalization failed")
		return nil, status.Errorf(codes.Internal, "refinalize DVR: %v", err)
	}
	if result.NoOp {
		s.logger.WithFields(fields).Info("Operator DVR refinalization refused: recording is not repairable")
		return nil, status.Errorf(codes.FailedPrecondition,
			"recording is %s; only a recording that failed with no playable segments and has stored segments, or a partial recording whose lost segments are all stored, can be finalized again", result.ArtifactStatus)
	}
	s.logger.WithFields(fields).Info("Operator refinalized a failed DVR")
	return &foghornpb.RefinalizeDVRResponse{
		Status: result.ArtifactStatus, UploadedSegments: int32(result.UploadedCount), LostSegments: int32(result.LostCount),
	}, nil
}
