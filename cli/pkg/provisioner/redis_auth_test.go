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
