package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/control"
	"frameworks/api_sidecar/internal/localauth"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/gin-gonic/gin"
)

// The edge's Caddy reaches Helmsman on loopback and adds X-Forwarded-For to
// every request it relays. A trigger relayed that way comes from the internet,
// not from Mist, and must not be forwarded to Foghorn as this node's own.
func TestMistTriggerRoutesRefuseProxiedRequests(t *testing.T) {
	setupTriggerTest(t, "tenant-routes")
	forwarded := 0
	stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		forwarded++
		return &control.MistTriggerResult{Response: "true"}, nil
	})
	r := gin.New()
	auth := testLocalAuth(t)
	RegisterMistTriggerRoutes(r, auth)
	const body = "live+stream-1\n192.0.2.20\nconn-1\nHLS\nhttp://example.com/view\nsess-1"

	send := func(header, value string) int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, auth.TriggerURL("/webhooks/mist/user_new"), bytes.NewBufferString(body))
		req.Header.Set("X-Trigger-UUID", "test-trigger-uuid")
		if header != "" {
			req.Header.Set(header, value)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}

	for _, header := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "Via"} {
		if code := send(header, "203.0.113.9"); code != http.StatusForbidden {
			t.Errorf("USER_NEW relayed with %s answered %d, want %d", header, code, http.StatusForbidden)
		}
	}
	if forwarded != 0 {
		t.Fatalf("%d proxied trigger requests were forwarded to Foghorn", forwarded)
	}
	if code := send("", ""); code != http.StatusOK || forwarded != 1 {
		t.Fatalf("direct USER_NEW from Mist answered %d with %d forwards, want 200 and 1", code, forwarded)
	}
}

func testLocalAuth(t *testing.T) *localauth.Auth {
	t.Helper()
	auth, err := localauth.Load(t.TempDir(), logger)
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

// Every trigger route is behind the token: none answers a caller that has not
// got it once MistServer uses it.
func TestEveryMistTriggerRouteRefusesACallerWithoutTheToken(t *testing.T) {
	setupTriggerTest(t, "tenant-routes")
	forwarded := 0
	stubSendMistTrigger(t, func(*ipcpb.MistTrigger) (*control.MistTriggerResult, error) {
		forwarded++
		return &control.MistTriggerResult{Response: "true"}, nil
	})
	dir := t.TempDir()
	first, err := localauth.Load(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	// The record that MistServer uses the token, from an earlier run.
	_, token, _ := strings.Cut(first.TriggerURL(""), "=")
	sum := sha256.Sum256([]byte(token))
	if writeErr := os.WriteFile(filepath.Join(dir, "local-auth.mist-confirmed"), []byte(hex.EncodeToString(sum[:])+"\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	auth, err := localauth.Load(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	auth.ObserveMistTriggers(true)
	r := gin.New()
	RegisterMistTriggerRoutes(r, auth)
	routes := r.Routes()
	if len(routes) != 19 {
		t.Fatalf("%d trigger routes, want the 19 managed triggers", len(routes))
	}
	for _, route := range routes {
		req := httptest.NewRequestWithContext(t.Context(), route.Method, route.Path, bytes.NewBufferString("live+x"))
		req.Header.Set("X-Trigger", "USER_NEW")
		req.Header.Set("X-Trigger-UUID", "forged")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("forged %s = %d, want 403", route.Path, rec.Code)
		}
	}
	if forwarded != 0 {
		t.Errorf("%d forged triggers reached Foghorn", forwarded)
	}
}
