package database

import (
	"net"
	"testing"
	"time"
)

// A session advisory lock ends only when the server ends its session. A
// holder whose host vanishes without closing its connection sends no FIN, so
// every physical connection must ask the server to probe its socket and drop
// it within about a minute, whatever the DSN or the server's own defaults say.
func TestConnConfigAsksServerToDropAVanishedClientWithinAMinute(t *testing.T) {
	cfg, err := connConfig("postgres://u:p@db.internal:5433/app?sslmode=disable&tcp_keepalives_idle=7200&tcp_user_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"tcp_keepalives_idle":     "10s",
		"tcp_keepalives_interval": "5s",
		"tcp_keepalives_count":    "4",
		"tcp_user_timeout":        "30s",
	}
	for key, value := range want {
		if got := cfg.RuntimeParams[key]; got != value {
			t.Errorf("startup parameter %s = %q, want %q", key, got, value)
		}
	}
	if cfg.RuntimeParams["timezone"] != "UTC" {
		t.Errorf("startup parameter timezone = %q, want UTC", cfg.RuntimeParams["timezone"])
	}
}

// A replica cut off from the database must find its idle sessions dead within
// about a minute, so the next statement on one, such as a SessionLeader proving
// its hold, fails instead of waiting on the operating system's defaults.
func TestConnConfigDialsWithKeepAliveThatGivesUpWithinAMinute(t *testing.T) {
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

	cfg, err := connConfig("postgres://u:p@" + listener.Addr().String() + "/app?sslmode=disable&connect_timeout=5")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := cfg.DialFunc(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	enabled, idle, interval, count := socketKeepAlive(t, conn.(*net.TCPConn))
	if !enabled {
		t.Fatal("the database connection's socket has keepalive off")
	}
	if idle != 10*time.Second || interval != 5*time.Second || count != 4 {
		t.Fatalf("keepalive = idle %s, interval %s, count %d; want idle 10s, interval 5s, count 4", idle, interval, count)
	}
	if giveUp := idle + time.Duration(count)*interval; giveUp > time.Minute {
		t.Fatalf("keepalive gives up after %s, want at most a minute", giveUp)
	}
}
