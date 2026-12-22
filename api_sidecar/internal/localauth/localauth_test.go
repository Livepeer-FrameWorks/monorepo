package localauth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const testGrace = 30 * time.Millisecond

func load(t *testing.T, dir string) (*Auth, *logtest.Hook) {
	t.Helper()
	logger, hook := logtest.NewNullLogger()
	auth, err := Load(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	auth.grace = testGrace
	return auth, hook
}

func awaitClosed(t *testing.T, auth *Auth) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for auth.acceptsOldTriggers() {
		if time.Now().After(deadline) {
			t.Fatal("calls without the token are still accepted")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSecretIsOwnerOnlyAndStable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	first, _ := load(t, dir)
	path := filepath.Join(dir, SecretFile)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	second, _ := load(t, dir)
	if second.managementToken != first.managementToken || second.triggerToken != first.triggerToken {
		t.Error("a restart changed the secret")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("secret file mode = %v, want 0600", info.Mode().Perm())
	}
	if strings.Contains(first.managementToken, first.triggerToken) {
		t.Error("the trigger token reveals part of the management token")
	}

	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repaired, _ := load(t, dir)
	if repaired.managementToken == "" || repaired.managementToken == first.managementToken {
		t.Error("an empty secret file was not replaced by a new secret")
	}
}

// Without its state directory Helmsman still serves MistServer.
func TestUnwritableStateDirectoryStillGivesAnAuth(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logger, _ := logtest.NewNullLogger()
	auth, err := Load(filepath.Join(blocked, "state"), logger)
	if err == nil || auth == nil || !auth.acceptsOldTriggers() || auth.managementTokenValid("") || auth.triggerTokenValid("") {
		t.Fatalf("Load = %v, %v; want an error and an Auth that accepts no empty token", auth, err)
	}
}

func TestOldTriggersAreAcceptedUntilMistUsesTheToken(t *testing.T) {
	dir := t.TempDir()
	auth, _ := load(t, dir)
	auth.grace = time.Hour
	auth.ObserveMistTriggers(false)
	auth.ObserveMistTriggers(true)
	if !auth.acceptsOldTriggers() {
		t.Fatal("a call that started before the change is refused")
	}

	// A crash inside the grace period leaves nothing behind: the next start
	// waits the whole period again.
	restarted, _ := load(t, dir)
	restarted.grace = time.Hour
	restarted.ObserveMistTriggers(true)
	if !restarted.acceptsOldTriggers() {
		t.Fatal("a crash inside the grace period closed the window")
	}

	settled, _ := load(t, dir)
	settled.ObserveMistTriggers(true)
	awaitClosed(t, settled)

	// A later start refuses them once it has read MistServer's configuration.
	next, _ := load(t, dir)
	next.grace = time.Hour
	if !next.acceptsOldTriggers() {
		t.Fatal("calls are refused before MistServer's configuration was read")
	}
	next.ObserveMistTriggers(true)
	if next.acceptsOldTriggers() {
		t.Fatal("the restarted Helmsman still accepts calls without the token")
	}

	// An older Helmsman wrote its own URLs in between.
	afterRollback, _ := load(t, dir)
	afterRollback.grace = time.Hour
	afterRollback.ObserveMistTriggers(false)
	afterRollback.ObserveMistTriggers(true)
	if !afterRollback.acceptsOldTriggers() {
		t.Fatal("the record from before the rollback closed the window at once")
	}
	crashed, _ := load(t, dir)
	crashed.grace = time.Hour
	crashed.ObserveMistTriggers(true)
	if !crashed.acceptsOldTriggers() {
		t.Fatal("the record from before the rollback survived")
	}
}

func TestReplacedMistConfigurationReopensAndStopsTheGracePeriod(t *testing.T) {
	auth, _ := load(t, t.TempDir())
	auth.ObserveMistTriggers(true)
	awaitClosed(t, auth)
	auth.ObserveMistTriggers(false)
	if !auth.acceptsOldTriggers() {
		t.Fatal("calls to the URLs MistServer has now are refused")
	}
	auth.ObserveMistTriggers(true)
	auth.ObserveMistTriggers(false)
	time.Sleep(3 * testGrace)
	if !auth.acceptsOldTriggers() {
		t.Fatal("an ended grace period closed the window")
	}
}

// A new secret (the state directory was lost) does not take over the record of
// the old one.
func TestRecordOfAnotherSecretDoesNotCount(t *testing.T) {
	dir := t.TempDir()
	auth, _ := load(t, dir)
	auth.ObserveMistTriggers(true)
	awaitClosed(t, auth)
	if err := os.Remove(filepath.Join(dir, SecretFile)); err != nil {
		t.Fatal(err)
	}
	other, _ := load(t, dir)
	other.grace = time.Hour
	other.ObserveMistTriggers(true)
	if !other.acceptsOldTriggers() {
		t.Fatal("the record of another secret closed the window")
	}
}

func triggerServer(auth *Auth) (http.Handler, *string) {
	gin.SetMode(gin.TestMode)
	var payload string
	r := gin.New()
	r.POST("/webhooks/mist/push_end", auth.RequireTriggerToken(), func(c *gin.Context) {
		body, _ := io.ReadAll(c.Request.Body)
		payload = string(body) + c.Request.URL.RawQuery
	})
	return r, &payload
}

func post(t *testing.T, handler http.Handler, target, body string) int {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("User-Agent", "evil-agent")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code
}

// MistServer logs the URL of each trigger, and PUSH_END carries log lines.
func TestTriggerPayloadLosesTheToken(t *testing.T) {
	auth, _ := load(t, t.TempDir())
	handler, payload := triggerServer(auth)
	target := auth.TriggerURL("http://localhost:18007/webhooks/mist/push_end")
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(target) > 127 {
		t.Errorf("trigger URL has %d bytes; older MistServers keep 127", len(target))
	}
	if code := post(t, handler, parsed.RequestURI(), `["Executing PUSH_OUT_START trigger: `+target+`"]`); code != http.StatusOK {
		t.Fatalf("call with the token = %d", code)
	}
	if strings.Contains(*payload, auth.triggerToken) || !strings.Contains(*payload, "?k=redacted") {
		t.Errorf("payload = %q, want the token redacted", *payload)
	}
}

func TestRefusedTriggersAreCountedAndLoggedOnceWithoutTheirText(t *testing.T) {
	auth, hook := load(t, t.TempDir())
	handler, _ := triggerServer(auth)
	rechecked := make(chan struct{}, 10)
	auth.OnUnknownTrigger(func() { rechecked <- struct{}{} })
	auth.ObserveMistTriggers(true)
	awaitClosed(t, auth)
	hook.Reset()

	const endpoint = "/webhooks/mist/push_end"
	missing := testutil.ToFloat64(refusalsTotal.WithLabelValues(endpoint, ReasonMissing))
	wrong := testutil.ToFloat64(refusalsTotal.WithLabelValues(endpoint, ReasonWrong))
	for range 20 {
		if code := post(t, handler, endpoint, "evil-body"); code != http.StatusForbidden {
			t.Fatalf("call without the token = %d, want 403", code)
		}
		if code := post(t, handler, endpoint+"?k=evil-token", ""); code != http.StatusForbidden {
			t.Fatalf("call with another token = %d, want 403", code)
		}
	}
	if got := testutil.ToFloat64(refusalsTotal.WithLabelValues(endpoint, ReasonMissing)) - missing; got != 20 {
		t.Errorf("counted %v calls without a token, want 20", got)
	}
	if got := testutil.ToFloat64(refusalsTotal.WithLabelValues(endpoint, ReasonWrong)) - wrong; got != 20 {
		t.Errorf("counted %v calls with a wrong token, want 20", got)
	}
	if got := len(hook.AllEntries()); got != 2 {
		t.Errorf("%d log lines for 40 refused calls, want one per reason", got)
	}
	for _, entry := range hook.AllEntries() {
		line, _ := entry.String()
		if strings.Contains(line, "evil") || strings.Contains(line, auth.triggerToken) || !strings.Contains(line, endpoint) {
			t.Errorf("log line = %q, want the endpoint, no token and nothing the caller wrote", line)
		}
	}
	<-rechecked
	select {
	case <-rechecked:
		t.Error("refused calls started more than one check of MistServer's configuration")
	case <-time.After(50 * time.Millisecond):
	}
}
