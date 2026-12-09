package updater

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
)

func TestDetectServiceControllerHonorsEnvOverride(t *testing.T) {
	cases := map[string]ServiceController{
		"s6":      s6Controller{},
		"systemd": systemdController{},
		"launchd": launchdController{},
		"S6":      s6Controller{},
	}
	for value, want := range cases {
		appconfigtest.Setenv(t, "HELMSMAN_SUPERVISOR", value)
		got := detectServiceController()
		if got != want {
			t.Fatalf("HELMSMAN_SUPERVISOR=%s: got %T, want %T", value, got, want)
		}
	}
}

func TestSetServiceControllerForTestRestores(t *testing.T) {
	original := currentServiceController()
	fake := fakeServiceController{}
	restore := SetServiceControllerForTest(fake)
	if currentServiceController() != fake {
		t.Fatal("override not applied")
	}
	restore()
	if currentServiceController() != original {
		t.Fatal("restore did not reinstate previous controller")
	}
}

type fakeServiceController struct{}

func (fakeServiceController) RestartCaddy(context.Context) error   { return nil }
func (fakeServiceController) SignalMistUSR1(context.Context) error { return nil }
func (fakeServiceController) RestartMist(context.Context) error    { return nil }

func TestS6RestartCaddyStopsAndWaitsForAdmin(t *testing.T) {
	var stops, polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/stop":
			stops.Add(1)
		case r.Method == http.MethodGet && r.URL.Path == "/config/":
			polls.Add(1)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	appconfigtest.Setenv(t, "CADDY_ADMIN_SOCKET", "")
	appconfigtest.Setenv(t, "CADDY_ADMIN_URL", server.URL)
	restoreTimings := setCaddyRestartTimingsForTest(t, 10*time.Millisecond, time.Second, 10*time.Millisecond)
	defer restoreTimings()

	if err := (s6Controller{}).RestartCaddy(context.Background()); err != nil {
		t.Fatalf("RestartCaddy: %v", err)
	}
	if stops.Load() != 1 {
		t.Fatalf("stops = %d, want 1", stops.Load())
	}
	if polls.Load() == 0 {
		t.Fatal("expected at least one readiness poll")
	}
}

func TestS6RestartCaddyFailsWhenAdminNeverReturns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := server.URL
	server.Close()

	appconfigtest.Setenv(t, "CADDY_ADMIN_SOCKET", "")
	appconfigtest.Setenv(t, "CADDY_ADMIN_URL", url)
	restoreTimings := setCaddyRestartTimingsForTest(t, time.Millisecond, 100*time.Millisecond, 10*time.Millisecond)
	defer restoreTimings()

	if err := (s6Controller{}).RestartCaddy(context.Background()); err == nil {
		t.Fatal("expected error when admin endpoint never comes back")
	}
}

// fakeSystemdCaddy stands in for systemctl: the unit restart is refused, as
// it is for Helmsman's unit, and the main process changes to newPID once the
// admin API was asked to stop (newPID 0 keeps the old process).
func fakeSystemdCaddy(t *testing.T, stops *atomic.Int32, newPID int) {
	t.Helper()
	prevRestart, prevPID := restartCaddyUnit, caddyUnitMainPID
	restartCaddyUnit = func(context.Context) error { return errors.New("Interactive authentication required") }
	caddyUnitMainPID = func(context.Context) (int, error) {
		if stops.Load() > 0 && newPID != 0 {
			return newPID, nil
		}
		return 100, nil
	}
	t.Cleanup(func() { restartCaddyUnit, caddyUnitMainPID = prevRestart, prevPID })
}

func caddyAdminServerForTest(t *testing.T, stops, readyAfterStop *atomic.Int32) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/stop":
			stops.Add(1)
		case r.Method == http.MethodGet && r.URL.Path == "/config/":
			if stops.Load() > 0 {
				readyAfterStop.Add(1)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	appconfigtest.Setenv(t, "CADDY_ADMIN_SOCKET", "")
	appconfigtest.Setenv(t, "CADDY_ADMIN_URL", server.URL)
	t.Cleanup(setCaddyRestartTimingsForTest(t, time.Millisecond, 300*time.Millisecond, 10*time.Millisecond))
}

func TestSystemdRestartCaddyWithoutUnitRightsStopsThroughAdminAndWaitsForNewProcess(t *testing.T) {
	var stops, ready atomic.Int32
	caddyAdminServerForTest(t, &stops, &ready)
	fakeSystemdCaddy(t, &stops, 200)

	if err := (systemdController{}).RestartCaddy(context.Background()); err != nil {
		t.Fatalf("RestartCaddy: %v", err)
	}
	if stops.Load() != 1 {
		t.Fatalf("admin stops = %d, want 1", stops.Load())
	}
	if ready.Load() == 0 {
		t.Fatal("RestartCaddy returned before the admin API of the new process answered")
	}
}

func TestSystemdRestartCaddyFailsWhileTheOldProcessStillRuns(t *testing.T) {
	var stops, ready atomic.Int32
	caddyAdminServerForTest(t, &stops, &ready)
	fakeSystemdCaddy(t, &stops, 0)

	err := (systemdController{}).RestartCaddy(context.Background())
	if err == nil {
		t.Fatal("RestartCaddy succeeded although frameworks-caddy kept its old main process")
	}
	if ready.Load() != 0 {
		t.Fatalf("the old process's admin API was taken as the restarted Caddy (%d readiness answers)", ready.Load())
	}
}

func setCaddyRestartTimingsForTest(t *testing.T, grace, timeout, poll time.Duration) func() {
	t.Helper()
	prevGrace, prevTimeout, prevPoll := caddyRestartGrace, caddyRestartTimeout, caddyReadyPollEvery
	caddyRestartGrace, caddyRestartTimeout, caddyReadyPollEvery = grace, timeout, poll
	return func() {
		caddyRestartGrace, caddyRestartTimeout, caddyReadyPollEvery = prevGrace, prevTimeout, prevPoll
	}
}
