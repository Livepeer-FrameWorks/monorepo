package grpcutil

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func serveHealth(t *testing.T, addr string) (*grpc.Server, string) {
	t.Helper()
	var lis net.Listener
	var err error
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if lis, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr); err == nil || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	return srv, lis.Addr().String()
}

// A replica that restarts must be redialed on the ReconnectBackoff schedule.
// After a 3.5 s outage gRPC's own schedule next dials about 4 s in, and its
// waits keep growing to 120 s, so a client of a restarted peer refuses every
// short-deadline call long after the peer is back.
func TestReplicaTargetRedialsRestartedPeerOnReconnectBackoff(t *testing.T) {
	previous := ReconnectBackoff
	ReconnectBackoff = backoff.Config{BaseDelay: 20 * time.Millisecond, Multiplier: 1.6, MaxDelay: 100 * time.Millisecond}
	t.Cleanup(func() { ReconnectBackoff = previous })

	srv, addr := serveHealth(t, "127.0.0.1:0")
	target, opts := ReplicaTarget(addr)
	conn, err := grpc.NewClient(target, append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := healthpb.NewHealthClient(conn)
	check := func(timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, err := client.Check(ctx, &healthpb.HealthCheckRequest{}, grpc.WaitForReady(true))
		return err
	}
	if err := check(5 * time.Second); err != nil {
		t.Fatalf("initial call: %v", err)
	}

	srv.Stop()
	time.Sleep(3500 * time.Millisecond)
	srv, _ = serveHealth(t, addr)
	t.Cleanup(srv.Stop)

	if err := check(500 * time.Millisecond); err != nil {
		t.Fatalf("restarted peer still unreachable 500 ms after it came back: %v", err)
	}
}
