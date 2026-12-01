package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"frameworks/api_sidecar/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

type mistTestLogin struct{ username, password string }

func (l mistTestLogin) configure(t *testing.T) {
	t.Helper()
	appconfigtest.Setenv(t, "MIST_API_USERNAME", l.username)
	appconfigtest.Setenv(t, "MIST_API_PASSWORD", l.password)
}

// startTestMonitor starts the monitor as Helmsman does, while the first login is
// configured. The returned Mist accepts only the login that accepted holds.
func startTestMonitor(t *testing.T, first mistTestLogin) (baseURL string, accepted *atomic.Pointer[mistTestLogin]) {
	t.Helper()
	const challenge = "made-up-challenge"
	accepted = &atomic.Pointer[mistTestLogin]{}
	accepted.Store(&first)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var command struct {
			Authorize struct{ Username, Password string }
		}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("command")), &command)
		answer := map[string]string{"status": "CHALL", "challenge": challenge}
		login := accepted.Load()
		if command.Authorize.Username == login.username && command.Authorize.Password == mist.ControllerPasswordHash(login.password, challenge) {
			answer = map[string]string{"status": "OK"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"authorize": answer})
	}))
	t.Cleanup(server.Close)

	previousMonitor, previousLogger := prometheusMonitor, monitorLogger
	first.configure(t)
	prometheusMonitor = nil
	InitPrometheusMonitor(logging.NewLogger())
	t.Cleanup(func() {
		control.SetConnectionNodeLifecycleReporter(nil)
		prometheusMonitor.Stop()
		prometheusMonitor, monitorLogger = previousMonitor, previousLogger
	})
	return server.URL, accepted
}

func checkNodeLogins(t *testing.T, when string) {
	t.Helper()
	runtime := prometheusMonitor.currentNodeRuntime()
	if runtime == nil {
		t.Fatal("the monitor has no node")
	}
	for name, client := range map[string]*mist.Client{
		"poller": runtime.client, "audience": runtime.audienceClient, "accelerator": runtime.acceleratorClient,
	} {
		if err := client.CheckLogin(t.Context()); err != nil {
			t.Errorf("%s: the %s client cannot log in: %v", when, name, err)
		}
	}
}

// A reload reaches the API clients and the stream WebSocket of a node that the
// monitor already has.
func TestInitPrometheusMonitorUsesTheReloadableLogin(t *testing.T) {
	first := mistTestLogin{"first-user", "first-password"}
	second := mistTestLogin{"second-user", "second-password"}
	baseURL, accepted := startTestMonitor(t, first)
	AddPrometheusNodeDirect("node-a", baseURL, "https://edge.test/view")
	checkNodeLogins(t, "at startup")

	second.configure(t)
	accepted.Store(&second)
	checkNodeLogins(t, "after the reload")
	if username, password := prometheusMonitor.streamWSLogin(); username != second.username || password != second.password {
		t.Errorf("the stream WebSocket logs in as %q after the reload, with the reloaded password: %t", username, password == second.password)
	}
}

// A node that is added after a reload uses the reloaded login, and follows later
// reloads too.
func TestAddNodeUsesTheReloadedLogin(t *testing.T) {
	first := mistTestLogin{"first-user", "first-password"}
	second := mistTestLogin{"second-user", "second-password"}
	third := mistTestLogin{"third-user", "third-password"}
	baseURL, accepted := startTestMonitor(t, first)

	second.configure(t)
	accepted.Store(&second)
	prometheusMonitor.AddNode("node-a", baseURL, "https://edge.test/view")
	checkNodeLogins(t, "added after the reload")

	third.configure(t)
	accepted.Store(&third)
	checkNodeLogins(t, "after another reload")
}
