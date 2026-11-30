package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const loginTestChallenge = "made-up-challenge"

// serveLoginMist serves a Mist with the account frameworks/password. With
// trustLocal, requests without X-Real-IP need no login.
func serveLoginMist(t *testing.T, password string, trustLocal bool) (baseURL string, requests *atomic.Int32) {
	t.Helper()
	requests = &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var command struct {
			Authorize struct{ Username, Password string }
		}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("command")), &command)
		login := map[string]string{"status": "CHALL", "challenge": loginTestChallenge}
		if (trustLocal && r.Header.Get("X-Real-IP") == "") ||
			(command.Authorize.Username == "frameworks" && command.Authorize.Password == mist.ControllerPasswordHash(password, loginTestChallenge)) {
			login = map[string]string{"status": "OK"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"authorize": login})
	}))
	t.Cleanup(server.Close)
	return server.URL, requests
}

type signalCountingController struct {
	fakeServiceController
	calls *atomic.Int32
}

func (c signalCountingController) SignalMistUSR1(context.Context) error { c.calls.Add(1); return nil }
func (c signalCountingController) RestartMist(context.Context) error    { c.calls.Add(1); return nil }

// applyMistWithLogin applies a Mist update whose artifact cannot be downloaded,
// and returns how often it was requested and how often Mist was signalled or
// restarted.
func applyMistWithLogin(t *testing.T, mistURL string) (result Result, downloads, signals int32) {
	t.Helper()
	appconfigtest.Setenv(t, "MISTSERVER_URL", mistURL)
	appconfigtest.Setenv(t, "MIST_API_USERNAME", "frameworks")
	appconfigtest.Setenv(t, "MIST_API_PASSWORD", "helmsman-password")
	appconfigtest.Setenv(t, "DEPLOY_MODE", "native")

	var downloadCount, signalCount atomic.Int32
	artifact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloadCount.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer artifact.Close()
	defer SetServiceControllerForTest(signalCountingController{calls: &signalCount})()
	result = Apply(t.Context(), &ipcpb.DesiredComponent{
		Component:   "mist",
		Version:     "v9.9.9",
		ArtifactUrl: artifact.URL,
		Checksum:    "sha256:" + strings.Repeat("a", 64),
	})
	return result, downloadCount.Load(), signalCount.Load()
}

func TestApplyMistStopsWhenMistRefusesTheLogin(t *testing.T) {
	for name, trustLocal := range map[string]bool{"trusts local clients": true, "asks everyone to log in": false} {
		t.Run(name, func(t *testing.T) {
			mistURL, requests := serveLoginMist(t, "another-password", trustLocal)
			result, downloads, signals := applyMistWithLogin(t, mistURL)
			if result.Success || result.NotStarted || !strings.Contains(result.Detail, mist.ErrMistLogin.Error()) {
				t.Errorf("result = %+v, want a failure with the refused login as the reason", result)
			}
			for _, private := range []string{"helmsman-password", loginTestChallenge, mist.ControllerPasswordHash("helmsman-password", loginTestChallenge)} {
				if strings.Contains(result.Detail, private) {
					t.Errorf("the reason shows the login: %s", result.Detail)
				}
			}
			if downloads != 0 || signals != 0 {
				t.Errorf("downloads = %d, signals and restarts = %d, want none", downloads, signals)
			}
			if got := requests.Load(); got > 3 {
				t.Errorf("Mist got %d requests for one refused login", got)
			}
		})
	}
}

func TestApplyMistContinuesWhenMistAcceptsTheLogin(t *testing.T) {
	for name, trustLocal := range map[string]bool{"trusts local clients": true, "asks everyone to log in": false} {
		t.Run(name, func(t *testing.T) {
			mistURL, requests := serveLoginMist(t, "helmsman-password", trustLocal)
			result, downloads, _ := applyMistWithLogin(t, mistURL)
			if downloads != 1 || !strings.Contains(result.Detail, "HTTP 418") {
				t.Errorf("downloads = %d, result = %+v, want the download to start", downloads, result)
			}
			if requests.Load() == 0 {
				t.Error("the login was not checked")
			}
		})
	}
}

func TestApplyMistStopsWhenMistDoesNotAnswer(t *testing.T) {
	timeout, poll := mistLoginCheckTimeout, mistAPIReadyPoll
	mistLoginCheckTimeout, mistAPIReadyPoll = 30*time.Millisecond, 10*time.Millisecond
	defer func() { mistLoginCheckTimeout, mistAPIReadyPoll = timeout, poll }()

	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	result, downloads, signals := applyMistWithLogin(t, stopped.URL)
	if result.Success || result.Detail == "" || strings.Contains(result.Detail, mist.ErrMistLogin.Error()) {
		t.Errorf("result = %+v, want Mist's missing answer as the reason", result)
	}
	if !result.NotStarted {
		t.Error("the result does not say that the update can be sent again")
	}
	if downloads != 0 || signals != 0 {
		t.Errorf("downloads = %d, signals and restarts = %d, want none", downloads, signals)
	}
}

// While an installed Helmsman update does not run yet, the next Helmsman may not
// be able to log in to the new Mist.
func TestApplyMistWaitsForAnInstalledHelmsmanToRun(t *testing.T) {
	mistURL, _ := serveLoginMist(t, "helmsman-password", false)
	defer replacedHelmsmanVersion.Store(nil)

	t.Run("before the download", func(t *testing.T) {
		keepRunningHelmsmanVersion()
		result, downloads, signals := applyMistWithLogin(t, mistURL)
		if result.Success || !result.NotStarted || !strings.Contains(result.Detail, "restart") {
			t.Errorf("result = %+v, want an update that waits for the restart", result)
		}
		if downloads != 0 || signals != 0 {
			t.Errorf("downloads = %d, signals and restarts = %d, want none", downloads, signals)
		}
	})
	t.Run("installed during the download", func(t *testing.T) {
		replacedHelmsmanVersion.Store(nil)
		appconfigtest.Setenv(t, "MISTSERVER_URL", mistURL)
		appconfigtest.Setenv(t, "MIST_API_USERNAME", "frameworks")
		appconfigtest.Setenv(t, "MIST_API_PASSWORD", "helmsman-password")
		appconfigtest.Setenv(t, "DEPLOY_MODE", "native")
		var signals atomic.Int32
		defer SetServiceControllerForTest(signalCountingController{calls: &signals})()
		const content = "not a Mist archive"
		artifact := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			keepRunningHelmsmanVersion()
			_, _ = w.Write([]byte(content))
		}))
		defer artifact.Close()
		digest := sha256.Sum256([]byte(content))
		result := Apply(t.Context(), &ipcpb.DesiredComponent{
			Component: "mist", Version: "v9.9.9", ArtifactUrl: artifact.URL, Checksum: "sha256:" + hex.EncodeToString(digest[:]),
		})
		if result.Success || !result.NotStarted || !strings.Contains(result.Detail, "restart") {
			t.Errorf("result = %+v, want an update that waits for the restart", result)
		}
		if got := signals.Load(); got != 0 {
			t.Errorf("signals and restarts = %d, want none", got)
		}
	})
}
