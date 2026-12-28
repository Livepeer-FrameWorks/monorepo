package erasure

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type authorizationServer struct {
	erasurepb.UnimplementedTenantErasureServiceServer
	seen []string
}

func (s *authorizationServer) CountTenantData(ctx context.Context, req *erasurepb.CountTenantDataRequest) (*erasurepb.CountTenantDataResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.seen = append(s.seen, md.Get("authorization")...)
	return &erasurepb.CountTenantDataResponse{TenantId: req.GetTenantId()}, nil
}

func TestCountTenantDataSendsTheOperatorSessionBeforeTheServiceToken(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := &authorizationServer{}
	server := grpc.NewServer()
	erasurepb.RegisterTenantErasureServiceServer(server, handler)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	client, err := NewGRPCClient(GRPCConfig{Service: "purser", GRPCAddr: listener.Addr().String(), Timeout: 5 * time.Second, Logger: logging.NewLogger(), ServiceToken: "service", AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	for _, ctx := range []context.Context{context.WithValue(t.Context(), ctxkeys.KeyJWTToken, "operator"), t.Context()} {
		got, callErr := client.CountTenantData(ctx, "tenant")
		if callErr != nil || got.GetTenantId() != "tenant" {
			t.Fatalf("response %v, %v", got, callErr)
		}
	}
	if len(handler.seen) != 2 || handler.seen[0] != "Bearer operator" || handler.seen[1] != "Bearer service" {
		t.Fatalf("authorization = %q", handler.seen)
	}
}
