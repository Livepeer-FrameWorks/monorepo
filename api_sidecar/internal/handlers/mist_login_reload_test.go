package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"frameworks/api_sidecar/internal/appconfig"
	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// A reload can change Mist's login. Clients that live as long as Helmsman use
// the new one without a restart.
func TestLongLivedMistClientsUseTheReloadedLogin(t *testing.T) {
	const challenge = "made-up-challenge"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var command struct {
			Authorize struct{ Username, Password string }
		}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("command")), &command)
		login := map[string]string{"status": "CHALL", "challenge": challenge}
		if command.Authorize.Username == "new-user" && command.Authorize.Password == mist.ControllerPasswordHash("new-password", challenge) {
			login = map[string]string{"status": "OK"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"authorize": login})
	}))
	defer server.Close()

	monitorLogger = logging.NewLogger()
	appconfigtest.Setenv(t, "MISTSERVER_URL", server.URL)
	appconfigtest.Setenv(t, "MIST_API_USERNAME", "old-user")
	appconfigtest.Setenv(t, "MIST_API_PASSWORD", "old-password")
	pm := &PrometheusMonitor{mistUsername: "old-user", mistAPIPassword: "old-password", mistLogin: currentMistLogin}
	runtime := pm.newNodeRuntime(1, "node-a", server.URL)
	defer runtime.cancel()
	clients := map[string]*mist.Client{
		"poller":      runtime.client,
		"audience":    runtime.audienceClient,
		"accelerator": runtime.acceleratorClient,
		"others":      mist.NewClient(monitorLogger, appconfig.MistClient()),
	}
	for name, client := range clients {
		if err := client.CheckLogin(t.Context()); err == nil {
			t.Fatalf("%s: Mist accepted the old login", name)
		}
	}

	appconfigtest.Setenv(t, "MIST_API_USERNAME", "new-user")
	appconfigtest.Setenv(t, "MIST_API_PASSWORD", "new-password")
	for name, client := range clients {
		if err := client.CheckLogin(t.Context()); err != nil {
			t.Errorf("%s: after the reload: %v", name, err)
		}
	}
	if username, password := pm.streamWSLogin(); username != "new-user" || password != "new-password" {
		t.Errorf("the stream WebSocket logs in as %q with the old password: %t", username, password == "old-password")
	}
}
