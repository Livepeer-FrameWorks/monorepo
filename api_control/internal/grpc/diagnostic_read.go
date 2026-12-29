package grpc

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (s *CommodoreServer) AdminRecordDiagnosticRead(ctx context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) (*emptypb.Empty, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	switch req.GetKind() {
	case "billing", "webhooks", "webhook-fleet", "stream", "node", "dvr", "dvr-refinalize", "dvr-chapter-reset", "media-index", "media-retention", "inventory", "playback", "runtime-totals", "support", "tenant-inspect", "tenant-related", "tenant-erasure-preview", "platform-signals", "asset-inspect", "asset-probe", "asset-share", "tenant-export", "storage-audit", "storage-reclaim", "wallets", "x402":
	default:
		return nil, status.Error(codes.InvalidArgument, "unknown diagnostic kind")
	}
	target, service, detail := strings.TrimSpace(req.GetTargetId()), strings.TrimSpace(req.GetService()), strings.TrimSpace(req.GetDetail())
	if target == "" || len(target) > 256 || len(service) > 128 || len(detail) > 256 || strings.ContainsFunc(target+service+detail, unicode.IsControl) {
		return nil, status.Error(codes.InvalidArgument, "invalid diagnostic target, service, or detail")
	}
	tenant, err := uuid.Parse(ctxkeys.GetTenantID(ctx))
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, "operator account tenant is required")
	}
	switch req.GetKind() {
	case "billing", "webhooks", "runtime-totals", "support", "tenant-inspect", "tenant-related", "tenant-erasure-preview", "tenant-export":
		if !globalid.IsUUID(target) {
			return nil, status.Error(codes.InvalidArgument, "target must be a tenant UUID")
		}
	}
	reason := fmt.Sprintf("CLI diagnostic access requested; service=%q", service)
	if detail != "" {
		reason += fmt.Sprintf("; detail=%q", detail)
	}
	err = commodoredb.New(s.db).RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{
		TenantID: tenant.String(), ActorUserID: ctxkeys.GetUserID(ctx), TargetID: target,
		Action: "diagnose." + req.GetKind(), Reason: reason,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "record diagnostic access: %v", err)
	}
	return &emptypb.Empty{}, nil
}
