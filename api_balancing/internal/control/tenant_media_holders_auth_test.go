package control

import (
	"context"
	"net"
	"testing"

	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// An operator's repair triggers the drop fan-out with the operator's session
// in its context. Quartermaster lets only services read a tenant's cluster
// access history, so Foghorn reads it as itself; the operator's session would
// be refused and leave the node untold.
func TestDropTargetHistoryIsReadAsFoghornFromAnOperatorContext(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	captured := make(chan metadata.MD, 1)
	server := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, _ any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		captured <- md.Copy()
		return &quartermasterpb.ListTenantClusterAccessResponse{}, nil
	}))
	quartermasterpb.RegisterClusterServiceServer(server, quartermasterpb.UnimplementedClusterServiceServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})
	client, err := qmclient.NewGRPCClient(qmclient.GRPCConfig{
		GRPCAddr: listener.Addr().String(), ServiceToken: "foghorn-service-token",
		AllowInsecure: true, Logger: logging.NewLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	previous := servedClustersClient.Swap(client)
	t.Cleanup(func() { servedClustersClient.Store(previous) })

	ctx := context.WithValue(context.Background(), ctxkeys.KeyJWTToken, "operator-jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "operator-user")
	if _, err = listTenantClusterAccessFn(ctx, "tenant-1"); status.Code(err) != codes.OK {
		t.Fatalf("history read: %v", err)
	}
	md := <-captured
	if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer foghorn-service-token" {
		t.Fatalf("history read sent authorization %v, want Foghorn's service token", got)
	}
	if len(md.Get("x-user-id")) != 0 {
		t.Fatalf("history read carried the operator's identity: %v", md.Get("x-user-id"))
	}
}
