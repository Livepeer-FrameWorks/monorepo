package foghorn

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

// A warmed peer replica is connected before any call uses it and survives
// idle sweeps; a replica the next Warm leaves out ages out as before.
func TestFoghornPoolWarmPreDialsAndKeepsPeerReplicas(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	addr := listener.Addr().String()

	pool := NewPool(PoolConfig{Logger: logging.NewLogger(), ServiceToken: "unit", AllowInsecure: true, MaxIdleTime: time.Nanosecond, HealthCheckInterval: time.Hour})
	defer func() { _ = pool.Close() }()
	pool.Warm("cell-a", []string{addr})
	client, err := pool.GetOrCreate("cell-a", addr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for state := client.conn.GetState(); state != connectivity.Ready; state = client.conn.GetState() {
		if !client.conn.WaitForStateChange(ctx, state) {
			t.Fatalf("warmed replica never connected without a call; state %s", state)
		}
	}

	time.Sleep(time.Millisecond)
	pool.sweep()
	if again, _ := pool.GetOrCreate("cell-a", addr); again != client || client.conn.GetState() == connectivity.Shutdown {
		t.Fatal("idle sweep evicted a warmed peer replica")
	}

	pool.Warm("cell-a", nil)
	time.Sleep(time.Millisecond)
	pool.sweep()
	if client.conn.GetState() != connectivity.Shutdown {
		t.Fatal("a replica no longer warmed was kept past its idle time")
	}
}
