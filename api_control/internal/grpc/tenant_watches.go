package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	tenantWatchMaxLifetime  = 90 * 24 * time.Hour
	tenantWatchDefaultLimit = 50
	tenantWatchMaxLimit     = 200
)

func watchedTenantProto(row commodoredb.ListWatchedTenantsRow) *commodorepb.WatchedTenant {
	return &commodorepb.WatchedTenant{
		TenantId: row.TenantID, Reason: row.Reason, AddedBy: row.AddedBy,
		AddedAt: timestamppb.New(row.AddedAt), ExpiresAt: timestamppb.New(row.ExpiresAt),
	}
}

// afterTenant parses a page cursor; an empty one starts at the first tenant.
func afterTenant(raw string) (string, error) {
	if raw = strings.TrimSpace(raw); raw == "" {
		return uuid.Nil.String(), nil
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, "after_tenant_id must be a UUID")
	}
	return parsed.String(), nil
}

func pageLimit(requested, byDefault, most int32) int32 {
	if requested <= 0 {
		return byDefault
	}
	return min(requested, most)
}

// AdminWatchTenant puts a tenant under observation, or replaces the reason and
// expiry of its watch. The tenant is unaffected and never told. Only
// platform-operator JWTs may call it.
func (s *CommodoreServer) AdminWatchTenant(ctx context.Context, req *commodorepb.AdminWatchTenantRequest) (*commodorepb.AdminWatchTenantResponse, error) {
	tenantID, reason, err := tenantSuspensionInput(ctx, req.GetTenantId(), req.GetReason())
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if req.GetExpiresAt() == nil || !req.GetExpiresAt().AsTime().After(now) || req.GetExpiresAt().AsTime().After(now.Add(tenantWatchMaxLifetime)) {
		return nil, status.Error(codes.InvalidArgument, "expires_at must be in the future and at most 90 days ahead")
	}
	actor := middleware.GetUserID(ctx)
	var row commodoredb.WatchTenantRow
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		known, txErr := q.TenantHasLocalAccount(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		if !known {
			return status.Error(codes.NotFound, "tenant has no users or streams")
		}
		if row, txErr = q.WatchTenant(ctx, commodoredb.WatchTenantParams{
			TenantID: tenantID, Reason: reason, AddedBy: actor, ExpiresAt: req.GetExpiresAt().AsTime(),
		}); txErr != nil {
			return txErr
		}
		action := "tenant_watch_updated"
		if row.Created {
			action = "tenant_watch_added"
		}
		return q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{TenantID: tenantID, ActorUserID: actor, TargetID: tenantID, Action: action, Reason: reason})
	})
	if err != nil {
		return nil, tenantSuspensionError("watch tenant", err)
	}
	return &commodorepb.AdminWatchTenantResponse{Created: row.Created, Watch: watchedTenantProto(commodoredb.ListWatchedTenantsRow{
		TenantID: row.TenantID, Reason: row.Reason, AddedBy: row.AddedBy, AddedAt: row.AddedAt, ExpiresAt: row.ExpiresAt,
	})}, nil
}

// AdminListWatchedTenants lists watches by tenant ID.
func (s *CommodoreServer) AdminListWatchedTenants(ctx context.Context, req *commodorepb.AdminListWatchedTenantsRequest) (*commodorepb.AdminListWatchedTenantsResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	after, err := afterTenant(req.GetAfterTenantId())
	if err != nil {
		return nil, err
	}
	limit := pageLimit(req.GetLimit(), tenantWatchDefaultLimit, tenantWatchMaxLimit)
	rows, err := commodoredb.New(s.db).ListWatchedTenants(ctx, commodoredb.ListWatchedTenantsParams{
		AfterTenantID: after, IncludeExpired: req.GetIncludeExpired(), RowLimit: limit + 1,
	})
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("operation", "admin_list_watched_tenants"), err,
			"Failed to list watched tenants", status.Error(codes.Internal, "failed to list watched tenants"))
	}
	out := &commodorepb.AdminListWatchedTenantsResponse{HasMore: len(rows) > int(limit)}
	for _, row := range rows[:min(len(rows), int(limit))] {
		out.Tenants = append(out.Tenants, watchedTenantProto(row))
	}
	return out, nil
}

// AdminUnwatchTenant ends a watch, expired or not.
func (s *CommodoreServer) AdminUnwatchTenant(ctx context.Context, req *commodorepb.AdminUnwatchTenantRequest) (*commodorepb.AdminUnwatchTenantResponse, error) {
	tenantID, reason, err := tenantSuspensionInput(ctx, req.GetTenantId(), req.GetReason())
	if err != nil {
		return nil, err
	}
	var watch *commodorepb.WatchedTenant
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		row, txErr := q.UnwatchTenant(ctx, tenantID)
		if errors.Is(txErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "tenant is not watched")
		}
		if txErr != nil {
			return txErr
		}
		watch = watchedTenantProto(commodoredb.ListWatchedTenantsRow(row))
		return q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{
			TenantID: tenantID, ActorUserID: middleware.GetUserID(ctx), TargetID: tenantID, Action: "tenant_watch_removed", Reason: reason,
		})
	})
	if err != nil {
		return nil, tenantSuspensionError("unwatch tenant", err)
	}
	return &commodorepb.AdminUnwatchTenantResponse{Watch: watch}, nil
}
