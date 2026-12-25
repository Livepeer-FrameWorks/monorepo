package purser

import (
	"context"
	"net"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type admissionCredentialServer struct {
	purserpb.UnimplementedBillingServiceServer
	authorization []string
}

func (s *admissionCredentialServer) GetTenantAdmissionStatus(ctx context.Context, _ *purserpb.GetTenantAdmissionStatusRequest) (*purserpb.GetTenantAdmissionStatusResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.authorization = md.Get("authorization")
	return &purserpb.GetTenantAdmissionStatusResponse{}, nil
}

// A signed-in viewer who pays for another tenant's stream needs that tenant's
// admission, which the viewer's own token may not read.
func TestAdmissionStatusUsesTheServiceCredential(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	purser := &admissionCredentialServer{}
	server := grpc.NewServer()
	purserpb.RegisterBillingServiceServer(server, purser)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := NewGRPCClient(GRPCConfig{GRPCAddr: listener.Addr().String(), ServiceToken: "service-token", AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	ctx := context.WithValue(t.Context(), ctxkeys.KeyJWTToken, "viewer-session")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, "viewer-tenant")
	if _, err := client.GetTenantAdmissionStatus(ctx, "owner-tenant"); err != nil {
		t.Fatal(err)
	}
	if len(purser.authorization) != 1 || purser.authorization[0] != "Bearer service-token" {
		t.Fatalf("authorization = %q, want the service token", purser.authorization)
	}
}
