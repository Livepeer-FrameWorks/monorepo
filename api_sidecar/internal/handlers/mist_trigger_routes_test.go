package handlers

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"frameworks/api_sidecar/internal/control"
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
	RegisterMistTriggerRoutes(r)
	const body = "live+stream-1\n192.0.2.20\nconn-1\nHLS\nhttp://example.com/view\nsess-1"

	send := func(header, value string) int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/mist/user_new", bytes.NewBufferString(body))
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
