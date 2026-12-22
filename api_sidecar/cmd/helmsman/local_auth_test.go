package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// seed sends a configuration, after which Helmsman writes MistServer's.
func (h *updatedHelmsman) seed(t *testing.T) {
	t.Helper()
	if err := h.foghorn.send(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_ConfigSeed{ConfigSeed: &ipcpb.ConfigSeed{
		NodeId: "edge-update-test", SeedVersion: 1, FoghornBalancerBase: "http://127.0.0.1:1",
	}}}); err != nil {
		t.Fatal(err)
	}
}

func (h *updatedHelmsman) request(t *testing.T, port int, method, path, authorization, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, "http://127.0.0.1:"+strconv.Itoa(port)+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "attacker-text")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 20 s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A program on the node that can be made to send a request must not be able to
// command Helmsman.
func TestForgedLocalRequestsCannotCommandHelmsman(t *testing.T) {
	h := startHelmsman(t, os.Args[0], 0, time.Second)
	changes := []struct{ method, path, body string }{
		{http.MethodPost, "/node/mode", `{"mode":"draining"}`},
		{http.MethodPost, "/prometheus/nodes", `{"node_id":"edge-update-test","base_url":"http://127.0.0.1:1"}`},
		{http.MethodDelete, "/prometheus/nodes/some-node", ""},
		{http.MethodPost, "/triggers/wal/replay", ""},
	}
	for _, change := range changes {
		for _, authorization := range []string{"", "Bearer guess"} {
			if code, _ := h.request(t, h.manage, change.method, change.path, authorization, change.body); code != http.StatusUnauthorized {
				t.Errorf("forged %s %s with authorization %q = %d, want 401", change.method, change.path, authorization, code)
			}
		}
	}
	for _, path := range []string{"/node/mode", "/node/capacity", "/triggers/wal", "/prometheus/nodes", "/metrics", "/health"} {
		if code, body := h.request(t, h.manage, http.MethodGet, path, "", ""); code == http.StatusUnauthorized {
			t.Errorf("GET %s = %d %s, want it readable", path, code, body)
		}
	}
	if t.Failed() {
		return
	}
	secret, err := os.ReadFile(filepath.Join(h.dir, "state", "local-auth"))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range changes {
		if code, body := h.request(t, h.manage, change.method, change.path, "Bearer "+strings.TrimSpace(string(secret)), change.body); code >= 400 {
			t.Errorf("%s %s with the secret = %d %s", change.method, change.path, code, body)
		}
	}
	h.assertSecretStaysPrivate(t, strings.TrimSpace(string(secret)))
}

func (h *updatedHelmsman) assertSecretStaysPrivate(t *testing.T, secrets ...string) {
	t.Helper()
	output, err := os.ReadFile(filepath.Join(h.dir, "output"))
	if err != nil {
		t.Fatal(err)
	}
	_, metrics := h.request(t, h.port, http.MethodGet, "/metrics", "", "")
	for _, secret := range secrets {
		if secret == "" || strings.Contains(string(output), secret) || strings.Contains(metrics, secret) {
			t.Error("a local secret is empty, in the log or in the metrics")
		}
	}
	if !strings.Contains(metrics, "helmsman_local_auth_refusals_total{") {
		t.Error("the metrics do not count refused calls")
	}
}

// An edge that runs an older Helmsman has trigger URLs without a token. Its
// update must lose none of the calls to those URLs, and once MistServer uses
// the new ones a forged trigger call must not pass.
func TestTriggerURLsMoveToTheTokenWithoutLosingATrigger(t *testing.T) {
	const viewer = "live+forged\n192.0.2.20\nconn-1\nHTTP\nhttp://edge.test/view/live+forged.html"
	h := startHelmsman(t, os.Args[0], 0, time.Second)
	forged := func() int {
		code, _ := h.request(t, h.port, http.MethodPost, "/webhooks/mist/play_rewrite", "", viewer)
		return code
	}
	if code := forged(); code != http.StatusOK {
		t.Fatalf("call to a trigger URL of the older Helmsman = %d, want 200", code)
	}

	stop, ended := make(chan struct{}), make(chan *triggerLoad, 1)
	go func() { ended <- fireTriggers(h.port, h.mist.triggerPath, stop) }()
	time.Sleep(300 * time.Millisecond)
	h.seed(t)
	hasToken := func() bool { return strings.Contains(h.mist.triggerPath("play_rewrite"), "?") }
	eventually(t, "MistServer has trigger URLs with a token", hasToken)
	time.Sleep(300 * time.Millisecond)
	close(stop)
	if load := <-ended; load.blockingFailed+load.asyncFailed != 0 {
		t.Fatalf("%d triggers failed while the URLs changed: %v", load.blockingFailed+load.asyncFailed, load.lastError)
	}
	if code := forged(); code != http.StatusOK {
		t.Fatalf("a call that started with the older URL = %d right after the change, want 200", code)
	}

	// A minute later Helmsman records that no older call is left. The next
	// program then refuses such calls as soon as it has read MistServer's
	// configuration.
	configured, err := url.Parse(h.mist.triggerPath("play_rewrite"))
	if err != nil {
		t.Fatal(err)
	}
	token := configured.Query().Get("k")
	sum := sha256.Sum256([]byte(token))
	if writeErr := os.WriteFile(filepath.Join(h.dir, "state", "local-auth.mist-confirmed"), []byte(hex.EncodeToString(sum[:])+"\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	load := h.updateUnderLoad(t, os.Args[0], time.Second)
	if load.blockingFailed+load.asyncFailed != 0 {
		t.Errorf("%d triggers failed during the update: %v", load.blockingFailed+load.asyncFailed, load.lastError)
	}
	eventually(t, "a forged trigger call is refused", func() bool { return forged() == http.StatusForbidden })
	if callErr := fireTriggerURL(h.port, h.mist.triggerPath("play_rewrite"), viewer, true); callErr != nil {
		t.Errorf("MistServer's own call: %v", callErr)
	}

	// The configuration an older Helmsman or a restored file leaves behind.
	// The updated program may still be writing its own, which replaces this one
	// before it was read. It is then left behind again.
	leaveOlderURLs := func() {
		h.mist.mu.Lock()
		defer h.mist.mu.Unlock()
		triggers := h.mist.config["triggers"].(map[string]any)
		for _, entries := range triggers {
			for _, entry := range entries.([]any) {
				fields := entry.(map[string]any)
				fields["handler"], _, _ = strings.Cut(fields["handler"].(string), "?")
			}
		}
	}
	leaveOlderURLs()
	eventually(t, "calls to the older URLs pass again", func() bool {
		if forged() == http.StatusOK {
			return true
		}
		if hasToken() {
			leaveOlderURLs()
		}
		return false
	})
	eventually(t, "the URLs have the token again", hasToken)

	secret, err := os.ReadFile(filepath.Join(h.dir, "state", "local-auth"))
	if err != nil {
		t.Fatal(err)
	}
	h.assertSecretStaysPrivate(t, strings.TrimSpace(string(secret)), token)
}
