package clients

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestCallOutcomesSeparateRefusalsFromFaults(t *testing.T) {
	interceptor := FailsafeUnaryInterceptor("call-outcomes-test", logging.NewLogger())
	for _, tc := range []struct {
		code             codes.Code
		refused, faulted bool
	}{
		{codes.OK, false, false},
		{codes.InvalidArgument, true, false},
		{codes.PermissionDenied, true, false},
		{codes.NotFound, false, false},
		{codes.AlreadyExists, false, false},
		{codes.ResourceExhausted, false, false},
		{codes.Canceled, false, false},
		{codes.Internal, false, true},
		{codes.Unavailable, false, true},
		{codes.DeadlineExceeded, false, true},
		{codes.Unknown, false, true},
	} {
		ctx, outcomes := WithCallOutcomes(WithSingleAttempt(context.Background()))
		_ = interceptor(ctx, "/svc/Method", nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
			if tc.code == codes.OK {
				return nil
			}
			return status.Error(tc.code, "test")
		})
		if outcomes.Refused() != tc.refused || outcomes.Faulted() != tc.faulted {
			t.Errorf("%s: refused=%v faulted=%v, want %v %v", tc.code, outcomes.Refused(), outcomes.Faulted(), tc.refused, tc.faulted)
		}
	}
}
