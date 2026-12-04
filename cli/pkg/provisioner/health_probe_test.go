package provisioner

import "testing"

// The Go readiness probe must ask the URL the role's own validation waits on,
// and must not invent an HTTP probe where the role only checks a TCP listener.
func TestServiceHealthURLMatchesTheRoleValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		vars map[string]any
		want string
	}{
		{
			name: "native service with an HTTP readiness path",
			vars: map[string]any{"go_service_name": "bridge", "go_service_port": 18000, "go_service_health_protocol": "http", "go_service_health_path": "/ready"},
			want: "http://127.0.0.1:18000/ready",
		},
		{
			name: "native service probed on a specific bind address",
			vars: map[string]any{"go_service_name": "livepeer-signer", "go_service_port": 8935, "go_service_health_host": "10.88.0.4", "go_service_livepeer_expected_keystore_dir": "/var/lib/livepeer/keystore"},
			want: "http://10.88.0.4:8935/healthz",
		},
		{
			name: "native service whose validation is a TCP listener check",
			vars: map[string]any{"go_service_name": "decklog", "go_service_port": 18006, "go_service_health_protocol": "grpc", "go_service_health_path": "/health"},
			want: "",
		},
		{
			name: "native service without a port",
			vars: map[string]any{"go_service_name": "worker", "go_service_health_protocol": "http", "go_service_health_path": "/health"},
			want: "",
		},
		{
			name: "compose service with a health path",
			vars: map[string]any{"compose_stack_name": "grafana", "compose_stack_service": map[string]any{"port": 3000, "health_path": "/api/health"}},
			want: "http://127.0.0.1:3000/api/health",
		},
		{
			name: "compose service without a health path",
			vars: map[string]any{"compose_stack_name": "listmonk", "compose_stack_service": map[string]any{"port": 9000, "health_path": ""}},
			want: "",
		},
		{
			name: "cleanup render",
			vars: map[string]any{"compose_stack_name": "grafana"},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := serviceHealthURL(tc.vars); got != tc.want {
				t.Fatalf("serviceHealthURL = %q, want %q", got, tc.want)
			}
		})
	}
}
