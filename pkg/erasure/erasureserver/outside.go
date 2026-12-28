package erasureserver

import (
	"context"
	"net/mail"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WaitingOutside: the outside system or its worker still carries the erasure out.
const WaitingOutside = "outside"

// OutsideRequest is one account to erase in an outside system.
type OutsideRequest struct {
	TenantID string
	// Emails belong to this account only.
	Emails []string
}

// OutsideResult is what an outside system answered. Without Waiting nothing is
// left there that can be deleted. No text in it names a person.
type OutsideResult struct {
	// NotApplicable: the system is not in use here.
	NotApplicable bool
	Deleted       int64
	Waiting       []string
	// Unconfirmed is what nobody can confirm to be deleted.
	Unconfirmed []string
	// Kept is what the system must keep or gives no way to delete.
	Kept []string
}

// OutsideEraser erases an account in one outside system. Repeating it is safe.
// An entry that is already gone counts as erased. A system that does not answer,
// or refuses for now, is an error.
type OutsideEraser func(ctx context.Context, request OutsideRequest) (OutsideResult, error)

// Response turns the result into the answer of an erase call.
func (r OutsideResult) Response(tenantID string) *erasurepb.EraseTenantDataResponse {
	remaining := int64(len(r.Waiting))
	out := &erasurepb.EraseTenantDataResponse{
		TenantId: tenantID, Done: remaining == 0, RowsRemaining: &remaining, RowsDeleted: r.Deleted,
		Unconfirmed: r.Unconfirmed, NotApplicable: r.NotApplicable && remaining == 0, KeptOutside: r.Kept,
	}
	for _, detail := range r.Waiting {
		out.WaitingFor = append(out.WaitingFor, &erasurepb.ErasureBlocker{Code: WaitingOutside, Detail: detail})
	}
	return out
}

// EraseOutsideSystem erases the account in one outside system of the service. A
// blocker stops it before it calls the system.
func (s *Server) EraseOutsideSystem(ctx context.Context, req *erasurepb.EraseOutsideSystemRequest) (*erasurepb.EraseTenantDataResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service token required")
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	if _, err = uuid.Parse(strings.TrimSpace(req.GetRequestId())); err != nil {
		return nil, status.Error(codes.InvalidArgument, "request_id must be a UUID")
	}
	for _, address := range req.GetEmailAddresses() {
		if parsed, parseErr := mail.ParseAddress(address); parseErr != nil || parsed.Address != address {
			return nil, status.Error(codes.InvalidArgument, "email_addresses must be plain addresses")
		}
	}
	erase := s.Outside[req.GetSystem()]
	if erase == nil {
		return nil, status.Errorf(codes.InvalidArgument, "this service does not erase %q", req.GetSystem())
	}
	blockers, err := s.blockers(ctx, tenant.String())
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		return &erasurepb.EraseTenantDataResponse{TenantId: tenant.String(), WaitingFor: blockers}, nil
	}
	result, err := erase(ctx, OutsideRequest{TenantID: tenant.String(), Emails: req.GetEmailAddresses()})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "erase the account in %s: %v", req.GetSystem(), err)
	}
	return result.Response(tenant.String()), nil
}

// ListTenantAddresses names the account's e-mail addresses to the service that
// carries the erasure out. A service that holds none answers with none.
func (s *Server) ListTenantAddresses(ctx context.Context, req *erasurepb.ListTenantAddressesRequest) (*erasurepb.ListTenantAddressesResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service token required")
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	if s.Addresses == nil {
		return &erasurepb.ListTenantAddressesResponse{}, nil
	}
	own, shared, err := s.Addresses(ctx, tenant.String())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the account's addresses: %v", err)
	}
	return &erasurepb.ListTenantAddressesResponse{EmailAddresses: own, Shared: shared}, nil
}
