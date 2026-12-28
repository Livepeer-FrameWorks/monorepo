package erasureserver

import (
	"context"
	"errors"
	"testing"

	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestEraseOutsideSystemRefusesBeforeItCallsTheSystem(t *testing.T) {
	called := false
	server := &Server{Confirm: confirmed, Outside: map[string]OutsideEraser{"stripe": func(context.Context, OutsideRequest) (OutsideResult, error) {
		called = true
		return OutsideResult{}, nil
	}}}
	for name, tc := range map[string]struct {
		ctx  context.Context
		req  *erasurepb.EraseOutsideSystemRequest
		want codes.Code
	}{
		"operator session": {callerContext("jwt", true), &erasurepb.EraseOutsideSystemRequest{RequestId: request, TenantId: tenant, System: "stripe"}, codes.PermissionDenied},
		"no tenant":        {callerContext("service", false), &erasurepb.EraseOutsideSystemRequest{RequestId: request, System: "stripe"}, codes.InvalidArgument},
		"no request":       {callerContext("service", false), &erasurepb.EraseOutsideSystemRequest{TenantId: tenant, System: "stripe"}, codes.InvalidArgument},
		"another system":   {callerContext("service", false), &erasurepb.EraseOutsideSystemRequest{RequestId: request, TenantId: tenant, System: "mollie"}, codes.InvalidArgument},
		"a named address":  {callerContext("service", false), &erasurepb.EraseOutsideSystemRequest{RequestId: request, TenantId: tenant, System: "stripe", EmailAddresses: []string{"A <a@example.com>"}}, codes.InvalidArgument},
	} {
		if _, err := server.EraseOutsideSystem(tc.ctx, tc.req); status.Code(err) != tc.want {
			t.Errorf("%s: err = %v, want %s", name, err, tc.want)
		}
	}
	server.Blockers = blocked
	got, err := server.EraseOutsideSystem(callerContext("service", false), &erasurepb.EraseOutsideSystemRequest{RequestId: request, TenantId: tenant, System: "stripe"})
	if err != nil || got.GetDone() || len(got.GetWaitingFor()) != 1 {
		t.Errorf("blocked: response = %v, %v", got, err)
	}
	if called {
		t.Error("the outside system was called")
	}
}

func TestEraseOutsideSystemReportsWhatTheSystemAnswered(t *testing.T) {
	for name, tc := range map[string]struct {
		result     OutsideResult
		err        error
		done, none bool
		want       codes.Code
	}{
		"erased":           {result: OutsideResult{Deleted: 2, Kept: []string{"payments"}}, done: true},
		"not in use":       {result: OutsideResult{NotApplicable: true}, done: true, none: true},
		"in progress":      {result: OutsideResult{Waiting: []string{"records of the subdomain"}}},
		"does not respond": {err: errors.New("timeout"), want: codes.Unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			server := &Server{Confirm: confirmed, Outside: map[string]OutsideEraser{"stripe": func(_ context.Context, r OutsideRequest) (OutsideResult, error) {
				if r.TenantID != tenant || len(r.Emails) != 1 {
					t.Errorf("request = %+v", r)
				}
				return tc.result, tc.err
			}}}
			got, err := server.EraseOutsideSystem(callerContext("service", false), &erasurepb.EraseOutsideSystemRequest{RequestId: request, TenantId: tenant, System: "stripe", EmailAddresses: []string{"a@example.com"}})
			if status.Code(err) != tc.want {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			if err == nil && (got.GetDone() != tc.done || got.GetNotApplicable() != tc.none || got.GetRowsDeleted() != tc.result.Deleted || len(got.GetKeptOutside()) != len(tc.result.Kept) || len(got.GetWaitingFor()) != len(tc.result.Waiting)) {
				t.Fatalf("response = %v", got)
			}
		})
	}
}

func TestListTenantAddressesAnswersOnlyAService(t *testing.T) {
	server := &Server{Confirm: confirmed, Addresses: func(_ context.Context, _ string, candidates []string) ([]string, []string, error) {
		return []string{"a@example.com"}, candidates, nil
	}}
	if _, err := server.ListTenantAddresses(callerContext("jwt", true), &erasurepb.ListTenantAddressesRequest{RequestId: request, TenantId: tenant, Candidates: []string{"b@example.com"}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("operator session: %v", err)
	}
	got, err := server.ListTenantAddresses(callerContext("service", false), &erasurepb.ListTenantAddressesRequest{RequestId: request, TenantId: tenant, Candidates: []string{"b@example.com"}})
	if err != nil || len(got.GetEmailAddresses()) != 1 || len(got.GetUsedElsewhere()) != 1 {
		t.Fatalf("response = %v, %v", got, err)
	}
}
