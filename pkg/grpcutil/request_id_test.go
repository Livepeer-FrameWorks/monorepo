package grpcutil

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const testRequestID = "0d9f4c1e-6f0a-4f43-9d8b-1c5b2f1f7a10"

func incomingContext(id string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(RequestIDMetadataKey, id))
}

func TestRequestIDServerInterceptorAcceptsOnlyGeneratedIDs(t *testing.T) {
	for name, tc := range map[string]struct{ sent, want string }{
		"generated":   {testRequestID, testRequestID},
		"caller text": {"line\nbreak", ""},
		"braced uuid": {"{" + testRequestID + "}", ""},
	} {
		t.Run(name, func(t *testing.T) {
			var got string
			_, err := requestIDUnaryServerInterceptor(incomingContext(tc.sent), nil, &grpc.UnaryServerInfo{}, func(ctx context.Context, _ any) (any, error) {
				got = ctxkeys.GetRequestID(ctx)
				return nil, nil
			})
			if err != nil || got != tc.want {
				t.Fatalf("request ID = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

func TestSanitizeLoggedKeepsTheCauseInTheLogOnly(t *testing.T) {
	logs := &bytes.Buffer{}
	logger := logging.NewLogger()
	logger.SetOutput(logs)
	ctx := context.WithValue(context.Background(), ctxkeys.KeyRequestID, testRequestID)
	const cause = "database error: pq: relation tenants does not exist"

	_, err := SanitizeLoggedUnaryServerInterceptor(logger)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/svc/Method"}, func(context.Context, any) (any, error) {
		return nil, status.Error(codes.Internal, cause)
	})
	if status.Code(err) != codes.Internal || strings.Contains(err.Error(), "pq") {
		t.Fatalf("returned error = %v, want an Internal status without its cause", err)
	}
	for _, want := range []string{cause, testRequestID, "/svc/Method"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log %s lacks %q", logs, want)
		}
	}
}

type contextStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s contextStream) Context() context.Context { return s.ctx }

func TestSanitizeLoggedStreamKeepsTheCauseInTheLogOnly(t *testing.T) {
	logs := &bytes.Buffer{}
	logger := logging.NewLogger()
	logger.SetOutput(logs)
	err := SanitizeLoggedStreamServerInterceptor(logger)(nil, contextStream{ctx: context.Background()}, &grpc.StreamServerInfo{FullMethod: "/svc/Watch"}, func(any, grpc.ServerStream) error {
		return status.Error(codes.Internal, "pq: connection reset")
	})
	if status.Code(err) != codes.Internal || strings.Contains(err.Error(), "pq") {
		t.Fatalf("returned error = %v, want an Internal status without its cause", err)
	}
	if !strings.Contains(logs.String(), "pq: connection reset") {
		t.Errorf("log %s lacks the cause", logs)
	}
}

// Foghorn starts token-authorized key rotation from these two refusals.
func TestNodeIdentityRefusalsSurviveSanitizing(t *testing.T) {
	for _, tc := range []struct {
		err  error
		text string
	}{
		{NodeIdentityKeyMismatchError(), NodeIdentityKeyMismatchMessage},
		{NodeIdentityRotationRequiredError(), NodeIdentityRotationRequiredMessage},
	} {
		got := status.Convert(SanitizeError(tc.err))
		if got.Code() != codes.PermissionDenied || got.Message() != tc.text {
			t.Errorf("sanitized refusal = %v %q, want PermissionDenied %q", got.Code(), got.Message(), tc.text)
		}
	}
	if got := status.Convert(SanitizeError(status.Error(codes.PermissionDenied, NodeIdentityKeyMismatchMessage))).Message(); got != "permission denied" {
		t.Errorf("an untyped refusal kept its text: %q", got)
	}
}
