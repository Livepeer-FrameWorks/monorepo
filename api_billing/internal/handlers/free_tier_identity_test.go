package handlers

import (
	"context"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type primaryUserAnswer struct {
	response *commodorepb.GetTenantPrimaryUserResponse
	err      error
}

func (a primaryUserAnswer) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return a.response, a.err
}

// A tenant without users has no identity to hold a Free account: that is an
// answer, and the tenant's remaining entitlement work continues. A lookup that
// did not complete stays an error, so it is retried.
func TestTenantFreeTierEligible(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answer   primaryUserAnswer
		eligible bool
		code     codes.Code
	}{
		{"verified identity", primaryUserAnswer{response: &commodorepb.GetTenantPrimaryUserResponse{FreeTierEligible: true}}, true, codes.OK},
		{"unverified identity", primaryUserAnswer{response: &commodorepb.GetTenantPrimaryUserResponse{}}, false, codes.OK},
		{"no users", primaryUserAnswer{err: status.Error(codes.NotFound, "no users found for tenant")}, false, codes.OK},
		{"commodore unavailable", primaryUserAnswer{err: status.Error(codes.Unavailable, "down")}, false, codes.Unavailable},
		{"database error", primaryUserAnswer{err: status.Error(codes.Internal, "database error")}, false, codes.Internal},
		{"deadline", primaryUserAnswer{err: status.Error(codes.DeadlineExceeded, "slow")}, false, codes.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eligible, err := TenantFreeTierEligible(context.Background(), tc.answer, "tenant")
			if status.Code(err) != tc.code || eligible != tc.eligible {
				t.Fatalf("eligible=%v err=%v, want eligible=%v code=%s", eligible, err, tc.eligible, tc.code)
			}
		})
	}
}
