package clients

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The observer sees every refused call made through the shared client
// interceptor, and a denial outranks a later not-found answer.
func TestRefusalObserverReportsServiceRefusals(t *testing.T) {
	intercept := FailsafeUnaryInterceptor("refusal-test", logging.NewLogger())
	for name, tc := range map[string]struct {
		answers []codes.Code
		want    codes.Code
	}{
		"success":             {[]codes.Code{codes.OK}, codes.OK},
		"invalid argument":    {[]codes.Code{codes.InvalidArgument}, codes.OK},
		"not found":           {[]codes.Code{codes.OK, codes.NotFound}, codes.NotFound},
		"denied then missing": {[]codes.Code{codes.PermissionDenied, codes.NotFound}, codes.PermissionDenied},
		"missing then denied": {[]codes.Code{codes.NotFound, codes.PermissionDenied}, codes.PermissionDenied},
	} {
		for attempt, base := range map[string]context.Context{"retrying": t.Context(), "single attempt": WithSingleAttempt(t.Context())} {
			ctx, observer := WithRefusalObserver(base)
			for _, code := range tc.answers {
				_ = intercept(ctx, "/svc/Method", nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
					return status.Error(code, "answer")
				})
			}
			if got := observer.Code(); got != tc.want {
				t.Errorf("%s, %s: observed %s, want %s", name, attempt, got, tc.want)
			}
		}
	}
}
