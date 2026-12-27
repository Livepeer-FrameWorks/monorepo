package grpc

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/triggers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// IssueOperatorViewerGrant signs a viewer grant for one stored asset of the
// tenant, for the calling platform operator, and logs who received it.
func (s *FoghornGRPCServer) IssueOperatorViewerGrant(ctx context.Context, req *foghornpb.IssueOperatorViewerGrantRequest) (*foghornpb.IssueOperatorViewerGrantResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(req.GetTenantId())
	hash := req.GetArtifactHash()
	if err != nil || hash == "" || len(hash) > 32 || !assetKeyComponent(hash) {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant or asset hash")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "media catalog unavailable")
	}
	if _, err = foghorndb.New(s.db).GetInspectedAsset(ctx, foghorndb.GetInspectedAssetParams{TenantID: tenant.String(), ArtifactHash: hash}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "asset was not found on this cell")
		}
		return nil, status.Error(codes.Unavailable, "could not read the asset")
	}
	operator := ctxkeys.GetUserID(ctx)
	token, expiresAt, err := triggers.IssueOperatorViewerGrant(hash, tenant.String(), operator)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	s.logger.WithFields(logging.Fields{"actor_user_id": operator, "tenant_id": tenant.String(), "artifact_hash": hash,
		"expires_at": expiresAt.UTC()}).Info("Operator issued viewer grant")
	return &foghornpb.IssueOperatorViewerGrantResponse{Token: token, ExpiresAt: timestamppb.New(expiresAt)}, nil
}
