package foghorn

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	controlpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type slowTenantServer struct {
	foghornpb.UnimplementedTenantControlServiceServer
	slow atomic.Bool
}

func (s *slowTenantServer) TerminateTenantStreams(ctx context.Context, _ *controlpb.TerminateTenantStreamsRequest) (*controlpb.TerminateTenantStreamsResponse, error) {
	if s.slow.Load() {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return &controlpb.TerminateTenantStreamsResponse{}, nil
}

func startSlowTenantServer(t *testing.T, timeout time.Duration) (*slowTenantServer, foghornpb.TenantControlServiceClient) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	backend := &slowTenantServer{}
	foghornpb.RegisterTenantControlServiceServer(server, backend)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := NewGRPCClient(GRPCConfig{GRPCAddr: listener.Addr().String(), AllowInsecure: true, Timeout: timeout, Logger: logging.NewLogger()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return backend, foghornpb.NewTenantControlServiceClient(client.Conn())
}

func deadlineExpired(err error) bool {
	return status.Code(err) == codes.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded)
}

// A caller that hands a healthy cell only a sliver of the client's RPC
// timeout learns nothing about that cell when the sliver runs out. Those
// expiries must not open the cell's breaker for every other caller.
func TestCallerShortenedDeadlinesDoNotOpenCellBreaker(t *testing.T) {
	backend, stub := startSlowTenantServer(t, 5*time.Second)
	backend.slow.Store(true)
	for range 20 {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		_, err := stub.TerminateTenantStreams(ctx, &controlpb.TerminateTenantStreamsRequest{})
		cancel()
		if !deadlineExpired(err) {
			t.Fatalf("shortened call err=%v, want a deadline expiry", err)
		}
	}
	backend.slow.Store(false)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := stub.TerminateTenantStreams(ctx, &controlpb.TerminateTenantStreamsRequest{}); err != nil {
		t.Fatalf("healthy cell refused after caller-shortened deadlines: %v", err)
	}
}

// A server that does not answer within the client's own RPC timeout is the
// failure the breaker exists for, and keeps counting.
func TestFullTimeoutExpiriesStillOpenCellBreaker(t *testing.T) {
	backend, stub := startSlowTenantServer(t, 40*time.Millisecond)
	backend.slow.Store(true)
	for range 20 {
		_, err := stub.TerminateTenantStreams(t.Context(), &controlpb.TerminateTenantStreamsRequest{})
		if !deadlineExpired(err) {
			t.Fatalf("full-timeout call err=%v, want a deadline expiry", err)
		}
	}
	backend.slow.Store(false)
	// One attempt, so the open breaker answers instead of retry backoff
	// outlasting the 40ms RPC timeout.
	_, err := stub.TerminateTenantStreams(clients.WithSingleAttempt(t.Context()), &controlpb.TerminateTenantStreamsRequest{})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("server timeouts at the client's RPC timeout left the breaker closed: err=%v", err)
	}
}
