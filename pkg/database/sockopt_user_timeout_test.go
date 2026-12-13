package database

import (
	"context"
	"net"
	"testing"
	"time"
)

// A statement already written to a database or ClickHouse server that then
// vanishes without closing the socket keeps the connection waiting until TCP
// retransmission gives up, about fifteen minutes on Linux defaults, because
// keepalive probes only idle sockets. Every client socket must carry a
// TCP_USER_TIMEOUT that fails such a statement within about 30 s.
func TestClientDialersBoundUnacknowledgedWrites(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	addr := listener.Addr().String()

	cfg, err := connConfig("postgres://u:p@" + addr + "/app?sslmode=disable&connect_timeout=5")
	if err != nil {
		t.Fatal(err)
	}
	dialers := map[string]func(context.Context) (net.Conn, error){
		"postgres": func(ctx context.Context) (net.Conn, error) { return cfg.DialFunc(ctx, "tcp", addr) },
		"clickhouse": func(ctx context.Context) (net.Conn, error) {
			return dialClickHouse(ctx, addr)
		},
	}
	for name, dial := range dialers {
		t.Run(name, func(t *testing.T) {
			conn, err := dial(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			got, supported := socketUserTimeout(t, conn.(*net.TCPConn))
			if !supported {
				t.Skip("TCP_USER_TIMEOUT is a Linux socket option")
			}
			if got <= 0 || got > 30*time.Second {
				t.Fatalf("%s socket TCP_USER_TIMEOUT = %s, want a bound of at most 30s", name, got)
			}
		})
	}
}

// Every client dialer installs the socket control that sets TCP_USER_TIMEOUT,
// on every platform, so the Linux hosts that run the services get it.
func TestClientDialersInstallUserTimeoutControl(t *testing.T) {
	cfg, err := connConfig("postgres://u:p@db.internal:5433/app?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DialFunc == nil {
		t.Fatal("postgres connections dial with the driver's default dialer")
	}
	if clickHouseDialer.Control == nil {
		t.Fatal("ClickHouse dialer sets no socket control: a statement sent to a silent server waits for TCP retransmission to give up")
	}
	if postgresDialer(5*time.Second).Control == nil {
		t.Fatal("postgres dialer sets no socket control: a statement sent to a silent server waits for TCP retransmission to give up")
	}
}
