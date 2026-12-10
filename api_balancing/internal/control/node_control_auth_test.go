package control

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestNodeControlAuthInterceptorAcceptsTenantJWT(t *testing.T) {
	secret := []byte("test-secret")
	token, err := auth.GenerateJWT("user-1", "tenant-1", "user@example.test", "owner", secret)
	if err != nil {
		t.Fatalf("GenerateJWT: %v", err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token))
	interceptor := nodeControlAuthInterceptor("service-token", "", string(secret), middleware.MetadataPolicyDeny, nil)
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
