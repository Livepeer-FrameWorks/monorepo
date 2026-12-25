package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

func TestRequestIDMiddleware(t *testing.T) {
	r := gin.New()
	r.Use(RequestIDMiddleware())
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "pong") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ping", nil)
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	if w.Header().Get("X-Request-ID") == "" {
		t.Fatalf("expected X-Request-ID header to be set")
	}
}

func TestRequestIDIsServerMadeAndLogged(t *testing.T) {
	logs := &bytes.Buffer{}
	logger := logging.NewLogger()
	logger.SetOutput(logs)
	r := gin.New()
	r.Use(RequestIDMiddleware(), LoggingMiddleware(logger))
	var inContext string
	r.GET("/ping", func(c *gin.Context) {
		inContext = ctxkeys.GetRequestID(c.Request.Context())
		c.String(http.StatusOK, "pong")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ping", nil)
	req.Header.Set("X-Request-ID", "req-123"+strings.Repeat("x", 200))
	r.ServeHTTP(w, req)

	id := w.Header().Get("X-Request-ID")
	if _, err := uuid.Parse(id); err != nil || inContext != id {
		t.Fatalf("header ID = %q, context ID = %q, want one server-made UUID", id, inContext)
	}
	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("%v: %s", err, logs)
	}
	if line["request_id"] != id {
		t.Fatalf("logged request_id = %v, want %q", line["request_id"], id)
	}
	if sent, _ := line["client_request_id"].(string); !strings.HasPrefix(sent, "req-123") || len(sent) > 64 {
		t.Fatalf("logged client_request_id = %q, want the caller's value cut to 64 bytes", sent)
	}
}

func TestRecoveryAnswersWithTheLoggedRequestID(t *testing.T) {
	logs := &bytes.Buffer{}
	logger := logging.NewLogger()
	logger.SetOutput(logs)
	r := gin.New()
	r.Use(RequestIDMiddleware(), RecoveryMiddleware(logger))
	r.GET("/boom", func(*gin.Context) { panic("secret state") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/boom", nil)
	r.ServeHTTP(w, req)

	id := w.Header().Get("X-Request-ID")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("answer = %d %s, want 500 naming request %s only", w.Code, w.Body, id)
	}
	if !strings.Contains(logs.String(), id) || !strings.Contains(logs.String(), "secret state") {
		t.Fatalf("log = %s, want request %s and the panic", logs, id)
	}
}

func TestRequestIDMiddlewareGeneratesValidUUID(t *testing.T) {
	r := gin.New()
	r.Use(RequestIDMiddleware())
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "pong") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ping", nil)
	r.ServeHTTP(w, req)

	requestID := w.Header().Get("X-Request-ID")
	if requestID == "" {
		t.Fatal("expected X-Request-ID header to be set")
	}
	if _, err := uuid.Parse(requestID); err != nil {
		t.Fatalf("expected valid UUID request ID, got %q", requestID)
	}
}

func TestTimeoutMiddleware(t *testing.T) {
	r := gin.New()
	r.Use(TimeoutMiddleware(10 * time.Millisecond))

	// Test handler that respects context cancellation
	r.GET("/context-aware", func(c *gin.Context) {
		select {
		case <-time.After(20 * time.Millisecond):
			c.String(http.StatusOK, "done")
		case <-c.Request.Context().Done():
			c.AbortWithStatus(http.StatusGatewayTimeout)
			return
		}
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/context-aware", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504, got %d", w.Code)
	}
}

func TestLoggingMiddleware(t *testing.T) {
	r := gin.New()
	logger := logging.NewLogger()
	r.Use(LoggingMiddleware(logger))
	r.GET("/", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/", nil)
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestRecoveryMiddleware(t *testing.T) {
	r := gin.New()
	logger := logging.NewLogger()
	r.Use(RecoveryMiddleware(logger))
	r.GET("/panic", func(c *gin.Context) { panic("boom") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/panic", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", w.Code)
	}
}

func TestCORSMiddlewareAllowsConfiguredOriginWithCredentials(t *testing.T) {
	r := gin.New()
	r.Use(CORSMiddleware([]string{"https://app.frameworks.network"}, false))
	r.POST("/graphql", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", nil)
	req.Header.Set("Origin", "https://app.frameworks.network")
	r.ServeHTTP(w, req)

	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.frameworks.network" {
		t.Fatalf("expected configured origin to be reflected, got %q", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("expected credentialed CORS for configured origin, got %q", got)
	}
}

func TestCORSMiddlewareAllowsPublicProtocolPreflightWithoutCredentials(t *testing.T) {
	r := gin.New()
	r.Use(CORSMiddleware([]string{"https://app.frameworks.network"}, false))
	r.POST("/graphql", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodOptions, "/graphql", nil)
	req.Header.Set("Origin", "https://developer.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "content-type,x-payment,x-wallet-address")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected public protocol preflight to pass, got %d", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected wildcard public CORS, got %q", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("expected no credentialed CORS for public origin, got %q", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Headers"); got != "content-type,x-payment,x-wallet-address" {
		t.Fatalf("expected requested headers to be reflected, got %q", got)
	}
}

// End-to-end guard on the logging middleware itself: whatever the request path
// contains, the emitted log entry must not carry the key.
func TestLoggingMiddlewareRedactsStreamKey(t *testing.T) {
	logger := logrus.New()
	var captured bytes.Buffer
	logger.SetOutput(&captured)
	logger.SetFormatter(&logrus.JSONFormatter{})

	r := gin.New()
	r.Use(LoggingMiddleware(logger))
	r.POST("/ingest/:streamKey", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	for path, want := range map[string]string{
		"/ingest/sk_live_secret":        "/ingest/REDACTED",
		"/INGEST/sk_live_secret":        "/INGEST/REDACTED",
		"/ingest//sk_live_secret":       "/ingest//REDACTED",
		"/ingest/ingest/sk_live_secret": "/ingest/REDACTED",
		"/%49ngest/sk_live_secret":      "/Ingest/REDACTED",
		"/webrtc/sk_live_secret/extra":  "/webrtc/REDACTED",
		"/unknown/sk_live_secret":       "/unknown/REDACTED",
		"/play/pb_public_id":            "/play/pb_public_id",
	} {
		captured.Reset()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, path, nil)
		r.ServeHTTP(httptest.NewRecorder(), req)
		if strings.Contains(captured.String(), "sk_live_secret") || !strings.Contains(captured.String(), `"path":"`+want+`"`) {
			t.Errorf("%s: want path %s in the request log, got: %s", path, want, captured.String())
		}
	}
}

// A panicking handler logs its own path, so the credential must be redacted on
// that route too — a crash is exactly when logs get shipped and read.
func TestRecoveryMiddlewareRedactsStreamKey(t *testing.T) {
	logger := logrus.New()
	var captured bytes.Buffer
	logger.SetOutput(&captured)
	logger.SetFormatter(&logrus.JSONFormatter{})

	r := gin.New()
	r.Use(RecoveryMiddleware(logger))
	r.POST("/ingest/:streamKey", func(c *gin.Context) { panic("boom") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "/ingest/sk_live_secret", nil)
	r.ServeHTTP(w, req)

	if strings.Contains(captured.String(), "sk_live_secret") {
		t.Fatalf("stream key leaked into panic log: %s", captured.String())
	}
	if !strings.Contains(captured.String(), "/ingest/REDACTED") {
		t.Fatalf("expected redacted path in panic log, got: %s", captured.String())
	}
}

// Foghorn's ingest front door is published to customer pages: a browser WHIP
// publish POSTs application/sdp, which is never a CORS-simple content type, so
// it always preflights from an origin that cannot be in ALLOWED_ORIGINS.
func TestCORSMiddlewareAllowsIngestFrontDoorPreflight(t *testing.T) {
	r := gin.New()
	r.Use(CORSMiddleware([]string{"https://app.frameworks.network"}, false))
	r.POST("/ingest/:streamKey", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodOptions, "/ingest/sk_live_1", nil)
	req.Header.Set("Origin", "https://customer.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "content-type")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected WHIP preflight to pass, got %d", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected wildcard public CORS, got %q", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected credential-bearing preflight to be non-cacheable, got %q", got)
	}
}

// The ingest prefix must not widen CORS for unrelated paths.
func TestCORSMiddlewareStillBlocksNonPublicPreflight(t *testing.T) {
	r := gin.New()
	r.Use(CORSMiddleware([]string{"https://app.frameworks.network"}, false))
	r.POST("/internal/thumbnails", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodOptions, "/internal/thumbnails", nil)
	req.Header.Set("Origin", "https://customer.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected non-public preflight to be blocked, got %d", w.Code)
	}
}

func TestCORSMiddlewareBlocksPublicProtocolCookiesFromUnconfiguredOrigin(t *testing.T) {
	r := gin.New()
	r.Use(CORSMiddleware([]string{"https://app.frameworks.network"}, false))
	r.POST("/graphql", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "/graphql", nil)
	req.Header.Set("Origin", "https://developer.example")
	req.Header.Set("Cookie", "access_token=secret")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected cross-origin public API request with cookies to be blocked, got %d", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected public CORS header on blocked response, got %q", got)
	}
}

func TestCORSMiddlewareBlocksUnknownPreflightFromUnconfiguredOrigin(t *testing.T) {
	r := gin.New()
	r.Use(CORSMiddleware([]string{"https://app.frameworks.network"}, false))
	r.POST("/auth/me", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodOptions, "/auth/me", nil)
	req.Header.Set("Origin", "https://developer.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected unconfigured private preflight to be blocked, got %d", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("expected no CORS origin for private route, got %q", got)
	}
}

func TestCORSMiddlewareBlocksWalletLoginPreflightFromUnconfiguredOrigin(t *testing.T) {
	r := gin.New()
	r.Use(CORSMiddleware([]string{"https://app.frameworks.network"}, false))
	r.POST("/auth/wallet-login", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodOptions, "/auth/wallet-login", nil)
	req.Header.Set("Origin", "https://developer.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "content-type")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected wallet login preflight from unconfigured origin to be blocked, got %d", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("expected no CORS origin for wallet login public origin, got %q", got)
	}
}

// Third-party pages import the public network data through anonymous
// GraphQL (networkSummary, livepeerNetwork), readable cross-origin without
// credentials.
func TestCORSMiddlewarePublicNetworkImports(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			router := gin.New()
			router.Use(CORSMiddleware([]string{"https://app.frameworks.network"}, false))
			router.POST("/graphql", func(c *gin.Context) { c.JSON(200, gin.H{"data": "public"}) })
			req := httptest.NewRequestWithContext(t.Context(), method, "/graphql", nil)
			req.Header.Set("Origin", "https://explorer.livepeer.org")
			if method == http.MethodOptions {
				req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			if response.Header().Get("Access-Control-Allow-Origin") != "*" || response.Header().Get("Access-Control-Allow-Credentials") != "" {
				t.Fatalf("public import is not readable without credentials: status=%d headers=%v", response.Code, response.Header())
			}
			if method == http.MethodOptions && response.Code != http.StatusNoContent {
				t.Fatalf("public import preflight status=%d", response.Code)
			}
		})
	}
}
