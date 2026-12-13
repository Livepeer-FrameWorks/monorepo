package database

import (
	"testing"
	"time"
)

func TestClickHouseProbeContextIsBounded(t *testing.T) {
	ctx, cancel := clickHouseProbeContext(ClickHouseConfig{ProbeTimeout: 20 * time.Millisecond})
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 100*time.Millisecond {
		t.Fatalf("probe context deadline = %v, want a near-term bound", deadline)
	}

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("probe context did not expire")
	}
}

func TestDefaultClickHouseConfigBoundsProbes(t *testing.T) {
	if got := DefaultClickHouseConfig().ProbeTimeout; got != defaultClickHouseProbeTimeout {
		t.Fatalf("ProbeTimeout = %s, want %s", got, defaultClickHouseProbeTimeout)
	}
}

// A ClickHouse replica that vanishes without closing its sockets must cost a
// new connection one bounded connect attempt before the driver moves to the
// next address, and must fail a query waiting on an open connection within
// about half a minute instead of the driver's five minute read timeout.
func TestClickHouseDialBoundsASilentReplica(t *testing.T) {
	opts := clickHouseOptions(ClickHouseConfig{Addr: []string{"a:9000", "b:9000"}})
	if opts.DialContext == nil {
		t.Fatal("ClickHouse options dial with the driver's default dialer: a silent address costs every new connection 30 s and no keepalive is set")
	}
	if clickHouseDialer.Timeout <= 0 || clickHouseDialer.Timeout > 5*time.Second {
		t.Fatalf("ClickHouse connect attempt bound = %s, want at most 5s", clickHouseDialer.Timeout)
	}
	ka := clickHouseDialer.KeepAliveConfig
	if !ka.Enable || ka.Idle+time.Duration(ka.Count)*ka.Interval > 30*time.Second {
		t.Fatalf("ClickHouse keepalive = %+v, want a dead idle peer found within 30s", ka)
	}
}
