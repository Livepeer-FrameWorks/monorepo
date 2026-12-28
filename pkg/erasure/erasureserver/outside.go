package erasureserver

import (
	"context"
	"net/mail"
	"slices"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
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
	// Unconfirmed is what the platform cannot confirm to be deleted.
	Unconfirmed []string
	// NeedsConfirmation: an operator has to look, and confirm it.
	NeedsConfirmation bool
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
		Unconfirmed: r.Unconfirmed, NotApplicable: r.NotApplicable && remaining == 0, KeptOutside: r.Kept, NeedsConfirmation: r.NeedsConfirmation,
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
	request, err := parseRequest(req.GetRequestId(), req.GetTenantId())
	if err != nil {
		return nil, err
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
	blockers, err := s.Refused(ctx, request)
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		return &erasurepb.EraseTenantDataResponse{TenantId: request.TenantID, WaitingFor: blockers}, nil
	}
	result, err := erase(ctx, OutsideRequest{TenantID: request.TenantID, Emails: req.GetEmailAddresses()})
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "erase the account in %s: %v", req.GetSystem(), err)
	}
	return result.Response(request.TenantID), nil
}

// ListTenantAddresses names the account's e-mail addresses, and those that other
// accounts use too, to the service that carries the erasure out. A service that holds none answers with none.
func (s *Server) ListTenantAddresses(ctx context.Context, req *erasurepb.ListTenantAddressesRequest) (*erasurepb.ListTenantAddressesResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service token required")
	}
	request, err := parseRequest(req.GetRequestId(), req.GetTenantId())
	if err != nil {
		return nil, err
	}
	blockers, err := s.Refused(ctx, request)
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "the account must not be erased now: %s", blockers[0].GetDetail())
	}
	if s.Addresses == nil {
		return &erasurepb.ListTenantAddressesResponse{}, nil
	}
	held, elsewhere, err := s.Addresses(ctx, request.TenantID, req.GetCandidates())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the account's addresses: %v", err)
	}
	return &erasurepb.ListTenantAddressesResponse{EmailAddresses: held, UsedElsewhere: elsewhere}, nil
}

// ConfirmedByOperator is the eraser of a system that offers no way to look up or
// delete an account's entries. configured names what is in use here; without any
// the system holds nothing of the account.
func ConfirmedByOperator(what string, configured func() []string) OutsideEraser {
	return func(context.Context, OutsideRequest) (OutsideResult, error) {
		names := configured()
		slices.Sort(names)
		names = slices.DeleteFunc(slices.Compact(names), func(name string) bool { return name == "" })
		if len(names) == 0 {
			return OutsideResult{NotApplicable: true}, nil
		}
		return OutsideResult{NeedsConfirmation: true, Unconfirmed: []string{what + ": " + strings.Join(names, ", ")}}, nil
	}
}
