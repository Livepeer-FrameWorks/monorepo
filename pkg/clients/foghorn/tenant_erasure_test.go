package foghorn

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type slowErasure struct {
	foghornpb.UnimplementedTenantControlServiceServer
}

func (slowErasure) EraseTenantMedia(ctx context.Context, _ *foghornpb.EraseTenantMediaRequest) (*foghornpb.EraseTenantMediaResponse, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(300 * time.Millisecond):
		return &foghornpb.EraseTenantMediaResponse{Remaining: []*foghornpb.TenantMediaRemaining{{Kind: "upload"}}}, nil
	}
}

// A pass deletes for longer than an ordinary call may take.
func TestEraseTenantMediaIsBoundedByTheCallerOnly(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	foghornpb.RegisterTenantControlServiceServer(server, slowErasure{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := NewGRPCClient(GRPCConfig{GRPCAddr: listener.Addr().String(), Timeout: 100 * time.Millisecond, Logger: logging.NewLogger(), AllowInsecure: true, ServiceToken: "token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	answer, err := client.EraseTenantMedia(t.Context(), "request", "tenant", "operator", false)
	if err != nil || len(answer.GetRemaining()) != 1 {
		t.Fatalf("answer = %v, %v", answer, err)
	}
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := client.EraseTenantMedia(short, "request", "tenant", "operator", false); !errors.Is(err, context.DeadlineExceeded) && status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("err = %v, want the caller's deadline", err)
	}
}
