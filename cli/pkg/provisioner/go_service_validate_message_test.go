package provisioner

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestGoServiceValidateReportsHTTPAnswer runs the role's health step against a
// listener that refuses readiness and against a closed port.
func TestGoServiceValidateReportsHTTPAnswer(t *testing.T) {
	if _, err := exec.LookPath("ansible-playbook"); err != nil {
		t.Skip("ansible-playbook not available")
	}
	unready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"ready":false,"reasons":["catalog: provider refused"]}`))
	}))
	t.Cleanup(unready.Close)
	healthy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(healthy.Close)
	healthyAddress, err := url.Parse(healthy.URL)
	if err != nil {
		t.Fatal(err)
	}
	address, err := url.Parse(unready.URL)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, closedPort, err := net.SplitHostPort(closed.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err = closed.Close(); err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, port, keystoreDir string) string {
		t.Helper()
		tasks, absErr := filepath.Abs(filepath.Join("..", "..", "..", "ansible/collections/ansible_collections/frameworks/infra/roles/go_service/tasks/validate.yml"))
		if absErr != nil {
			t.Fatal(absErr)
		}
		play := []map[string]any{{
			"hosts": "localhost", "gather_facts": false,
			"vars": map[string]any{
				"go_service_name": "probe", "go_service_port": port, "go_service_health_host": "127.0.0.1",
				"go_service_health_path": "/ready", "go_service_health_protocol": "http",
				"go_service_validate_timeout": 2, "go_service_livepeer_expected_keystore_dir": keystoreDir,
				"go_service_livepeer_expected_keystore_path": keystoreDir + "/key", "go_service_livepeer_expected_wallet_address": "0x0",
			},
			"tasks": []map[string]any{{"ansible.builtin.include_tasks": tasks}},
		}}
		raw, marshalErr := yaml.Marshal(play)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		playbook := filepath.Join(t.TempDir(), "play.yml")
		if writeErr := os.WriteFile(playbook, raw, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		output, runErr := exec.CommandContext(t.Context(), "ansible-playbook", "-i", "localhost,", "-c", "local", playbook).CombinedOutput()
		if runErr == nil {
			t.Fatalf("the health step passed:\n%s", output)
		}
		return string(output)
	}
	t.Run("refused readiness", func(t *testing.T) {
		t.Parallel()
		output := run(t, address.Port(), "")
		if !strings.Contains(output, "answered HTTP 503") || !strings.Contains(output, "catalog: provider refused") || strings.Contains(output, "did not ") {
			t.Fatalf("the failure hides the HTTP answer:\n%s", output)
		}
	})
	t.Run("refused Livepeer health", func(t *testing.T) {
		t.Parallel()
		output := run(t, address.Port(), t.TempDir())
		if !strings.Contains(output, "answered HTTP 503") || !strings.Contains(output, "/healthz") {
			t.Fatalf("the failure hides the HTTP answer:\n%s", output)
		}
	})
	t.Run("keystore changed after a healthy start", func(t *testing.T) {
		t.Parallel()
		output := run(t, healthyAddress.Port(), t.TempDir())
		_, message, found := strings.Cut(output, "Fail with go_service diagnostics")
		if !found || !strings.Contains(message, "keystore directory changed after service start") || strings.Contains(message, "did not ") || strings.Contains(message, "expected 200") {
			t.Fatalf("the failure does not name the keystore:\n%s", output)
		}
	})
	t.Run("closed port", func(t *testing.T) {
		t.Parallel()
		if output := run(t, closedPort, ""); !strings.Contains(output, "did not answer on 127.0.0.1:"+closedPort) {
			t.Fatalf("the failure does not name the closed port:\n%s", output)
		}
	})
}
