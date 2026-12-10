package provisioner

import (
	"context"
	"testing"

	"frameworks/cli/pkg/inventory"
)

// The redis role runs with protected-mode off and binds the host's WireGuard
// address on a mesh host, so a server or Sentinel there without a password is
// open to every mesh peer. Provisioning refuses it; loopback-only stays allowed.
func TestRedisRoleRefusesMeshBindWithoutPassword(t *testing.T) {
	for _, c := range []struct {
		name     string
		metadata map[string]any
		allowed  bool
	}{
		{"mesh server without password", map[string]any{"instance": "foghorn", "bind": "127.0.0.1 10.88.0.5"}, false},
		{"mesh sentinel without password", map[string]any{"instance": "foghorn", "redis_role": "sentinel", "bind": "127.0.0.1 10.88.0.5"}, false},
		{"mesh server with password", map[string]any{"instance": "foghorn", "bind": "127.0.0.1 10.88.0.5", "password": "pw"}, true},
		{"loopback server without password", map[string]any{"instance": "foghorn", "bind": "127.0.0.1 ::1"}, true},
		{"default bind without password", map[string]any{"instance": "foghorn"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := redisRoleVars(context.Background(), inventory.Host{}, ServiceConfig{Metadata: c.metadata}, exporterTestHelpers(t, map[string]bool{}))
			if (err == nil) != c.allowed {
				t.Fatalf("allowed=%v, want %v (err=%v)", err == nil, c.allowed, err)
			}
		})
	}
}

// The ClickHouse role's frameworks user accepts every network and carries the
// shared password only when one is set, so a mesh-listening ClickHouse without
// a password admits any mesh peer as a writer. Loopback-only stays allowed.
func TestClickHouseRoleRefusesMeshListenWithoutPassword(t *testing.T) {
	mesh := inventory.Host{WireguardIP: "10.88.0.7"}
	for _, c := range []struct {
		name     string
		host     inventory.Host
		metadata map[string]any
		allowed  bool
	}{
		{"mesh listener without password", mesh, map[string]any{}, false},
		{"explicit public listener without password", inventory.Host{}, map[string]any{"listen_host": "::"}, false},
		{"mesh listener with password", mesh, map[string]any{"clickhouse_password": "pw"}, true},
		{"loopback listener without password", inventory.Host{}, map[string]any{}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := clickhouseRoleVars(context.Background(), c.host, ServiceConfig{Version: "26.8.60.11", Metadata: c.metadata}, RoleBuildHelpers{})
			if (err == nil) != c.allowed {
				t.Fatalf("allowed=%v, want %v (err=%v)", err == nil, c.allowed, err)
			}
		})
	}
}
