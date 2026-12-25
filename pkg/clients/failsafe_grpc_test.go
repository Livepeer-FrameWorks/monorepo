package clients

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestNormalizeCircuitBreakerErrorMakesUnaryOutageRetryable(t *testing.T) {
	err := normalizeCircuitBreakerError(circuitbreaker.ErrOpen, "quartermaster")
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("breaker-open code = %s, want Unavailable", status.Code(err))
	}
	original := errors.New("domain failure")
	if got := normalizeCircuitBreakerError(original, "quartermaster"); !errors.Is(got, original) {
		t.Fatalf("non-breaker error changed: %v", got)
	}
}

func TestGRPCUnaryPolicyForMethodIsolatesConfiguredMethod(t *testing.T) {
	defaultPolicy := grpcUnaryFailsafePolicy{name: "foghorn-cell-a"}
	authorityPolicy := grpcUnaryFailsafePolicy{name: "foghorn-cell-a-media-authority"}
	policies := map[string]grpcUnaryFailsafePolicy{
		"/foghorn.MediaAuthorityControlService/ApplyMediaAuthority": authorityPolicy,
	}

	if got := grpcUnaryPolicyForMethod(defaultPolicy, policies, "/foghorn.MediaAuthorityControlService/ApplyMediaAuthority").name; got != authorityPolicy.name {
		t.Fatalf("authority policy = %q, want %q", got, authorityPolicy.name)
	}
	if got := grpcUnaryPolicyForMethod(defaultPolicy, policies, "/foghorn.ViewerControlService/ResolveViewerEndpoint").name; got != defaultPolicy.name {
		t.Fatalf("default policy = %q, want %q", got, defaultPolicy.name)
	}
}

// A single-attempt call runs once and asks gRPC not to wait for a ready
// connection, overriding a connection default of WaitForReady(true); an
// unmarked call keeps the retry policy.
func TestFailsafeUnaryInterceptorSingleAttempt(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "connection refused")
	for _, single := range []bool{true, false} {
		interceptor := FailsafeUnaryInterceptor("single-attempt-test", nil)
		attempts := 0
		failFast := false
		invoker := func(_ context.Context, _ string, _, _ any, _ *grpc.ClientConn, opts ...grpc.CallOption) error {
			attempts++
			failFast = false
			for _, opt := range opts {
				if option, ok := opt.(grpc.FailFastCallOption); ok {
					failFast = option.FailFast
				}
			}
			return unavailable
		}
		ctx := context.Background()
		if single {
			ctx = WithSingleAttempt(ctx)
		}
		err := interceptor(ctx, "/svc/Method", nil, nil, nil, invoker, grpc.WaitForReady(true))
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("single=%v: err=%v, want Unavailable", single, err)
		}
		if single && (attempts != 1 || !failFast) {
			t.Fatalf("single attempt: attempts=%d failFast=%v, want one fail-fast attempt", attempts, failFast)
		}
		if !single && (attempts <= 1 || failFast) {
			t.Fatalf("unmarked call: attempts=%d failFast=%v, want retries waiting for ready", attempts, failFast)
		}
	}
}

func TestCallerShortenedDeadlineUsesTheCallsOwnBudget(t *testing.T) {
	full, cancelFull := context.WithTimeout(context.Background(), time.Second)
	defer cancelFull()
	if callerShortenedDeadline(full, time.Second) {
		t.Fatal("a call given the whole RPC timeout counted as shortened")
	}
	if !callerShortenedDeadline(full, time.Minute) {
		t.Fatal("a one-second deadline under a one-minute RPC timeout was not shortened")
	}
	if callerShortenedDeadline(WithCallRPCTimeout(full, time.Second), time.Minute) {
		t.Fatal("a wrapper's stated one-second budget was ignored")
	}
	if callerShortenedDeadline(context.Background(), time.Second) {
		t.Fatal("a call without a deadline counted as shortened")
	}
	if callerShortenedDeadline(full, 0) {
		t.Fatal("a client without a configured timeout classified a deadline")
	}
}

func TestCallerDeadlineIsNeitherBreakerFailureNorRetried(t *testing.T) {
	expired := markCallerDeadline(status.Error(codes.DeadlineExceeded, "deadline"), true)
	if isCircuitBreakerFailure(expired) || isRetryableGRPCError(expired) {
		t.Fatal("caller-shortened deadline counted or retried")
	}
	if got := unmarkCallerDeadline(expired); status.Code(got) != codes.DeadlineExceeded || isCallerDeadline(got) {
		t.Fatalf("unmarked error = %v", got)
	}
	transport := markCallerDeadline(status.Error(codes.Unavailable, "connection refused"), true)
	if !isCircuitBreakerFailure(transport) {
		t.Fatal("transport failure on a shortened call stopped counting")
	}
	if !isCircuitBreakerFailure(markCallerDeadline(status.Error(codes.DeadlineExceeded, "deadline"), false)) {
		t.Fatal("full-budget deadline stopped counting")
	}
}

func TestFailsafeUnaryInterceptorForwardsTheRequestID(t *testing.T) {
	const id = "0d9f4c1e-6f0a-4f43-9d8b-1c5b2f1f7a10"
	ctx := context.WithValue(context.Background(), ctxkeys.KeyRequestID, id)
	var sent []string
	err := FailsafeUnaryInterceptor("request-id-test", nil)(ctx, "/svc/Method", nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		md, _ := metadata.FromOutgoingContext(ctx)
		sent = md.Get(grpcutil.RequestIDMetadataKey)
		return nil
	})
	if err != nil || len(sent) != 1 || sent[0] != id {
		t.Fatalf("forwarded request ID = %v (%v), want %s once", sent, err, id)
	}
}
