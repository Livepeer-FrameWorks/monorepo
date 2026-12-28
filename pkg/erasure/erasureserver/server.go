// Package erasureserver serves TenantErasureService from the registry in
// pkg/erasure, so every service counts and erases an account's data the same way.
package erasureserver

import (
	"context"
	"database/sql"
	"strings"
	"time"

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
	BlockerSuspended        = "suspended"
	BlockerContained        = "contained"
	BlockerWatched          = "watched"
	BlockerBlocklisted      = "blocklisted"
)

// Reasons for which a service cannot finish an erasure yet, besides blockers.
const (
	// WaitingMedia: recordings, clips, uploads or stream files are not erased.
	WaitingMedia = "media"
	// WaitingAnalytics: the analytics database still carries the deletion out.
	WaitingAnalytics = "analytics"
	// WaitingNotAvailable: nothing erases the account there.
	WaitingNotAvailable = "not_available"
)

// Store is one database of the service and its name in the registry.
type Store struct {
	Database string
	Conn     *sql.DB
}

// Server implements TenantErasureService for one service.
type Server struct {
	erasurepb.UnimplementedTenantErasureServiceServer

	Stores []Store
	// Blockers names why the service refuses to erase the account now. A
	// service that knows no such reason leaves it nil.
	Blockers func(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error)
	// NotErased is set in a service that has no complete eraser, and says what
	// it leaves behind. The service then erases nothing.
	NotErased *erasurepb.ErasureBlocker
	// ServiceTokenOnly is set in a service whose listener accepts no user
	// sessions. It admits the service token instead of an operator session.
	ServiceTokenOnly bool
	// Outside erases the account in the outside systems the service has access
	// to, by their name in the registry.
	Outside map[string]OutsideEraser
	// Addresses names the e-mail addresses held for the account and no other, and
	// counts those that another account also has.
	Addresses func(ctx context.Context, tenantID string) (own []string, shared int64, err error)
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
		if req.GetBlockersOnly() {
			break
		}
		registry, loadErr := erasure.Load(store.Database)
		if loadErr != nil {
			return nil, status.Errorf(codes.Internal, "read erasure rules: %v", loadErr)
		}
		counts, countErr := erasure.Count(ctx, store.Conn, registry, out.TenantId)
		if countErr != nil {
			return nil, status.Errorf(codes.Internal, "count tenant data in %s: %v", store.Database, countErr)
		}
		for _, count := range counts {
			if count.Rows > 0 {
				out.Tables = append(out.Tables, tableCount(store.Database, count))
			}
		}
	}
	if out.Blockers, err = s.blockers(ctx, out.TenantId); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) blockers(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	if s.Blockers == nil {
		return nil, nil
	}
	blockers, err := s.Blockers(ctx, tenantID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check what blocks erasing the tenant: %v", err)
	}
	return blockers, nil
}

func tableCount(database string, count erasure.TableCount) *erasurepb.TenantDataCount {
	table := &erasurepb.TenantDataCount{
		Database: database, Table: count.Table, Rule: string(count.Rule), Rows: count.Rows,
		DeletedRows: count.Deleted(), HeldRows: count.Held, UndatedRows: count.Undated, AnonymisedRows: count.Pending,
		AnonymisedColumns: count.Anonymised, Basis: count.Basis,
	}
	if !count.Until.IsZero() {
		table.HeldUntil = timestamppb.New(count.Until)
	}
	return table
}

// EraseTenantData erases a bounded part of the account's rows in every database
// of the service. A blocker stops it before it changes anything.
func (s *Server) EraseTenantData(ctx context.Context, req *erasurepb.EraseTenantDataRequest) (*erasurepb.EraseTenantDataResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service token required")
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	request, err := uuid.Parse(strings.TrimSpace(req.GetRequestId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "request_id must be a UUID")
	}
	return s.Erase(ctx, erasure.Request{ID: request.String(), TenantID: tenant.String()})
}

// Erase is EraseTenantData for a caller inside the service.
func (s *Server) Erase(ctx context.Context, request erasure.Request) (*erasurepb.EraseTenantDataResponse, error) {
	out := &erasurepb.EraseTenantDataResponse{TenantId: request.TenantID}
	if s.NotErased != nil {
		out.WaitingFor = []*erasurepb.ErasureBlocker{s.NotErased}
		return out, nil
	}
	var err error
	if out.WaitingFor, err = s.blockers(ctx, request.TenantID); err != nil || len(out.WaitingFor) > 0 {
		return out, err
	}
	counted, remaining, until := true, int64(0), time.Time{}
	for _, store := range s.Stores {
		registry, loadErr := erasure.Load(store.Database)
		if loadErr != nil {
			return nil, status.Errorf(codes.Internal, "read erasure rules: %v", loadErr)
		}
		result, eraseErr := erasure.Erase(ctx, store.Conn, registry, request)
		if eraseErr != nil {
			return nil, status.Errorf(codes.Internal, "erase tenant data in %s: %v", store.Database, eraseErr)
		}
		out.RowsDeleted += result.Deleted
		out.RowsAnonymised += result.Anonymised
		if result.Waiting != "" {
			out.WaitingFor = append(out.WaitingFor, &erasurepb.ErasureBlocker{Code: WaitingAnalytics, Detail: result.Waiting})
		}
		counted = counted && result.Counted
		remaining += result.Remaining()
		for _, count := range result.Counts {
			out.RowsKept += count.Held
			if count.Until.After(until) {
				until = count.Until
			}
			if count.Remaining() > 0 {
				out.Remaining = append(out.Remaining, tableCount(store.Database, count))
			}
		}
	}
	if !until.IsZero() {
		out.KeptUntil = timestamppb.New(until)
	}
	if counted {
		out.RowsRemaining = &remaining
	}
	out.Done = counted && remaining == 0 && len(out.WaitingFor) == 0
	return out, nil
}
