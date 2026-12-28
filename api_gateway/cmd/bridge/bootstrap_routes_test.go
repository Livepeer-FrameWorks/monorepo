package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/handlers"
	"frameworks/api_gateway/internal/middleware"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/gin-gonic/gin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type bootstrapQuartermaster struct {
	*clientstest.FakeQuartermaster
	err   error
	calls int
	// clientIP is the machine address of the last call.
	clientIP string
}

func (q *bootstrapQuartermaster) BootstrapInfrastructureNode(_ context.Context, req *quartermasterpb.BootstrapInfrastructureNodeRequest) (*quartermasterpb.BootstrapInfrastructureNodeResponse, error) {
	q.calls++
	q.clientIP = req.GetClientIp()
	return &quartermasterpb.BootstrapInfrastructureNodeResponse{}, q.err
}

// The bootstrap token is the only credential of this public endpoint, so one
// address may neither guess tokens nor call it without bound.
func TestInfrastructureBootstrapIsLimitedPerClientIP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, tc := range map[string]struct {
		err      error
		maxCalls int
	}{
		"rejected token (unauthenticated)": {err: status.Error(codes.Unauthenticated, "rejected"), maxCalls: 30},
		"rejected token (denied)":          {err: status.Error(codes.PermissionDenied, "rejected"), maxCalls: 30},
		"accepted token":                   {maxCalls: 90},
	} {
		t.Run(name, func(t *testing.T) {
			rl := middleware.NewRateLimiter(middleware.RateLimitConfig{Logger: logging.NewLogger()})
			t.Cleanup(rl.Stop)
			logs := &bytes.Buffer{}
			logger := logging.NewLogger()
			logger.SetOutput(logs)
			qm := &bootstrapQuartermaster{FakeQuartermaster: &clientstest.FakeQuartermaster{}, err: tc.err}
			app := gin.New()
			app.Use(middleware.CaptureAuthClientMetadata(nil))
			mountInfrastructureBootstrap(app, handlers.NewInfrastructureBootstrapHandler(qm, logger), rl, nil, middleware.AuthFailureGuard(rl, nil, nil))
			post := func(remote string) int {
				req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/bootstrap/infrastructure-node", strings.NewReader(`{"token":"presented-token","wireguard_public_key":"k"}`))
				req.RemoteAddr = remote
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, req)
				return rec.Code
			}
			last := 0
			for range 200 {
				last = post("203.0.113.7:4000")
			}
			if last != http.StatusTooManyRequests || qm.calls > tc.maxCalls {
				t.Fatalf("200 calls ended with %d and %d reached Quartermaster, want 429 and at most %d", last, qm.calls, tc.maxCalls)
			}
			if code := post("198.51.100.9:4000"); code == http.StatusTooManyRequests {
				t.Fatal("another client address shared the exhausted bucket")
			}
			if qm.clientIP != "198.51.100.9" {
				t.Fatalf("Quartermaster was told the machine calls from %q", qm.clientIP)
			}
			if tc.err != nil && (!strings.Contains(logs.String(), "203.0.113.7") || strings.Contains(logs.String(), "presented-token")) {
				t.Fatalf("the refusal log needs the client address and no token: %s", logs)
			}
		})
	}
}
