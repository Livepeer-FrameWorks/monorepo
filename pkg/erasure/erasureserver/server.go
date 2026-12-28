// Package erasureserver serves TenantErasureService from the registry in
// pkg/erasure, so every service counts an account's data the same way.
package erasureserver

import (
	"context"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Reasons for which a service refuses to erase an account.
const (
	BlockerAccountOpen      = "account_open"
	BlockerPlatformOperator = "platform_operator"
	BlockerSystemTenant     = "system_tenant"
	BlockerOpenBilling      = "open_billing"
	BlockerPrepaidBalance   = "prepaid_balance"
	BlockerOwnedClusters    = "owned_clusters"
	BlockerOwnedNodes       = "owned_nodes"
)

// Store is one database of the service and its name in the registry.
type Store struct {
	Database string
	Conn     erasure.Querier
}

// Server implements TenantErasureService for one service.
type Server struct {
	erasurepb.UnimplementedTenantErasureServiceServer

	Stores []Store
	// Blockers names why the service would refuse to erase the account now. A
	// service that knows no such reason leaves it nil.
	Blockers func(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error)
	// ServiceTokenOnly is set in a service whose listener accepts no user
	// sessions. It admits the service token instead of an operator session.
	ServiceTokenOnly bool
}

func (s *Server) authorize(ctx context.Context) error {
	if !s.ServiceTokenOnly {
		return middleware.RequirePlatformOperatorJWT(ctx)
	}
	if !middleware.IsServiceCall(ctx) {
		return status.Error(codes.PermissionDenied, "service token required")
	}
	return nil
}

// CountTenantData counts the account's rows in every registered table of the
// service, without changing any.
func (s *Server) CountTenantData(ctx context.Context, req *erasurepb.CountTenantDataRequest) (*erasurepb.CountTenantDataResponse, error) {
	if err := s.authorize(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	out := &erasurepb.CountTenantDataResponse{TenantId: tenant.String()}
	for _, store := range s.Stores {
		registry, loadErr := erasure.Load(store.Database)
		if loadErr != nil {
			return nil, status.Errorf(codes.Internal, "read erasure rules: %v", loadErr)
		}
		counts, countErr := erasure.Count(ctx, store.Conn, registry, out.TenantId)
		if countErr != nil {
			return nil, status.Errorf(codes.Internal, "count tenant data in %s: %v", store.Database, countErr)
		}
		for _, count := range counts {
			if count.Rows == 0 {
				continue
			}
			table := &erasurepb.TenantDataCount{
				Database: store.Database, Table: count.Table, Rule: string(count.Rule), Rows: count.Rows,
				DeletedRows: count.Deleted(), HeldRows: count.Held, AnonymisedColumns: count.Anonymised, Basis: count.Basis,
			}
			if !count.Until.IsZero() {
				table.HeldUntil = timestamppb.New(count.Until)
			}
			out.Tables = append(out.Tables, table)
		}
	}
	if s.Blockers != nil {
		if out.Blockers, err = s.Blockers(ctx, out.TenantId); err != nil {
			return nil, status.Errorf(codes.Internal, "check what blocks erasing the tenant: %v", err)
		}
	}
	return out, nil
}
