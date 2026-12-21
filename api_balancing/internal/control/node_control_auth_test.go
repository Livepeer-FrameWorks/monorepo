package control

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestNodeControlAuthInterceptorAcceptsTenantJWT(t *testing.T) {
	secret := []byte("test-secret")
	token, err := auth.GenerateJWT("user-1", "tenant-1", "user@example.test", "owner", secret)
	if err != nil {
		t.Fatalf("GenerateJWT: %v", err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token))
	interceptor := nodeControlAuthInterceptor("service-token", "", string(secret), middleware.MetadataPolicyDeny, nil, nil)
	info := &grpc.UnaryServerInfo{FullMethod: foghornpb.NodeControlService_GetNodeHealth_FullMethodName}

	called := false
	_, err = interceptor(ctx, nil, info, func(context.Context, any) (any, error) {
		called = true
		return nil, nil
	})
	if err != nil {
		t.Fatalf("node control JWT auth rejected: %v", err)
	}
	if !called {
		t.Fatal("handler was not called")
	}
}

// The inventory diagnosis is called with an operator session by `frameworks cluster diagnose inventory`, so the
// service-token interceptor must let a JWT through to the handler, which admits only operators and services.
func TestInventoryDiagnosisAcceptsAJWT(t *testing.T) {
	for _, method := range jwtCapableMethods() {
		if method == foghornpb.NodeControlService_DiagnoseInventory_FullMethodName {
			return
		}
	}
	t.Fatalf("%s is service-token only; operator sessions cannot reach it", foghornpb.NodeControlService_DiagnoseInventory_FullMethodName)
}

// A signed-out session's JWT, still inside its lifetime, reaches no method that
// accepts one, and neither does any session while the revocations are unread.
// The service token needs no session.
func TestNodeControlAuthInterceptorChecksTheSession(t *testing.T) {
	const secret = "test-secret"
	token, err := auth.GenerateJWT("user-1", "tenant-1", "user@example.test", "owner", []byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	refusal := map[string]error{
		"signed out": status.Error(codes.Unauthenticated, "invalid or signed-out session"),
		"unread":     status.Error(codes.Unavailable, "session state unavailable"),
	}
	for name, want := range refusal {
		interceptor := nodeControlAuthInterceptor("service-token", "", secret, middleware.MetadataPolicyDeny, func(context.Context, string) error { return want }, nil)
		for _, method := range jwtCapableMethods() {
			call := func(credential string) (called bool, callErr error) {
				ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+credential))
				_, callErr = interceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
					called = true
					return nil, nil
				})
				return called, callErr
			}
			if called, callErr := call(token); called || status.Code(callErr) != status.Code(want) {
				t.Fatalf("%s session on %s: called = %v, err = %v, want %v", name, method, called, callErr, want)
			}
			if called, callErr := call("service-token"); !called || callErr != nil {
				t.Fatalf("service token on %s: called = %v, err = %v", method, called, callErr)
			}
		}
	}
}
