package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestServiceAuthMiddleware(t *testing.T) {
	r := gin.New()
	r.Use(ServiceAuthMiddleware("token123"))
	r.GET("/ok", func(c *gin.Context) { c.String(200, "ok") })

	// Missing header
	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	// Invalid header
	w = httptest.NewRecorder()
	req, _ = http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	// Valid header
	w = httptest.NewRecorder()
	req, _ = http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
	req.Header.Set("Authorization", "Bearer token123")
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestJWTAuthMiddleware(t *testing.T) {
	secret := []byte("secret")
	token, err := GenerateJWT("u1", "t1", "u@example.com", "admin", secret)
	if err != nil {
		t.Fatalf("GenerateJWT: %v", err)
	}

	r := gin.New()
	r.Use(JWTAuthMiddleware(secret))
	r.GET("/ok", func(c *gin.Context) {
		if c.GetString(string(ctxkeys.KeyUserID)) != "u1" || c.GetString(string(ctxkeys.KeyTenantID)) != "t1" {
			t.Fatalf("claims not set")
		}
		if c.GetString(string(ctxkeys.KeyAuthType)) != "jwt" {
			t.Fatalf("expected auth_type jwt")
		}
		if c.GetString(string(ctxkeys.KeyJWTToken)) == "" {
			t.Fatalf("expected jwt token in context")
		}
		c.String(200, "ok")
	})

	// Missing header -> 401
	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	// Invalid token -> 401
	w = httptest.NewRecorder()
	req, _ = http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
	req.Header.Set("Authorization", "Bearer invalid.token.value")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	// Valid token -> 200
	w = httptest.NewRecorder()
	req, _ = http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}

}

func TestJWTAuthMiddlewareRejectsRevokedSession(t *testing.T) {
	secret := []byte("session-check")
	token, err := GenerateJWT("user", "tenant", "user@example.com", "member", secret)
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.Use(JWTAuthMiddleware(secret, WithSessionValidation(func(context.Context, string) error {
		return ErrSessionRevoked
	})))
	router.GET("/api", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session status=%d want=401", response.Code)
	}
}

func TestJWTAuthMiddlewareRejectsDelegatedAPITokenJWT(t *testing.T) {
	secret := []byte("secret")
	token, err := GenerateDelegatedAPITokenJWT("u1", "t1", "u@example.com", "admin", "token1", []string{"streams:read"}, "quartermaster", secret)
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(JWTAuthMiddleware(secret))
	r.GET("/ok", func(c *gin.Context) { c.Status(http.StatusOK) })
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/ok", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestJWTAuthMiddleware_WithAPIKeyIdentity(t *testing.T) {
	secret := []byte("secret")
	apiKey := "skipper-api-key"

	r := gin.New()
	r.Use(JWTAuthMiddleware(secret, WithAPIKeys(map[string]APIKeyIdentity{
		apiKey: {
			TenantID: "tenant-docs",
			UserID:   "user-docs",
			Role:     "apikey",
		},
	})))
	r.GET("/ok", func(c *gin.Context) {
		if c.GetString(string(ctxkeys.KeyUserID)) != "user-docs" {
			t.Fatalf("expected api-key user")
		}
		if c.GetString(string(ctxkeys.KeyTenantID)) != "tenant-docs" {
			t.Fatalf("expected api-key tenant")
		}
		if c.GetString(string(ctxkeys.KeyRole)) != "apikey" {
			t.Fatalf("expected api-key role")
		}
		if c.GetString(string(ctxkeys.KeyAuthType)) != "api_key" {
			t.Fatalf("expected auth_type api_key")
		}
		if c.GetString(string(ctxkeys.KeyJWTToken)) != "" {
			t.Fatalf("api key auth should not populate jwt token")
		}
		c.String(200, "ok")
	})

	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestJWTAuthMiddleware_WebSocketUpgrade(t *testing.T) {
	secret := []byte("secret")
	r := gin.New()
	r.Use(JWTAuthMiddleware(secret))
	r.GET("/ws", func(c *gin.Context) {
		c.String(200, "ws-ok")
	})

	// WebSocket upgrade request -> allowed through without auth
	w := httptest.NewRecorder()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ws", nil)
	req.Header.Set("Upgrade", "WebSocket")
	req.Header.Set("Connection", "keep-alive, upgrade")
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("WebSocket upgrade should pass without auth, got %d", w.Code)
	}

	// Only Upgrade header without Connection -> 401
	w = httptest.NewRecorder()
	req, _ = http.NewRequestWithContext(context.Background(), "GET", "/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("Upgrade without Connection should require auth, got %d", w.Code)
	}
}

func TestJWTAuthMiddleware_CookieFallback(t *testing.T) {
	secret := []byte("secret")
	token, err := GenerateJWT("u1", "t1", "u@example.com", "admin", secret)
	if err != nil {
		t.Fatalf("GenerateJWT: %v", err)
	}

	r := gin.New()
	r.Use(JWTAuthMiddleware(secret))
	r.GET("/ok", func(c *gin.Context) {
		c.String(200, "ok")
	})

	t.Run("valid cookie without Authorization header proceeds", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
		req.AddCookie(&http.Cookie{Name: "access_token", Value: token})
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 with valid cookie, got %d", w.Code)
		}
	})

	t.Run("empty cookie without Authorization header returns 401", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
		req.AddCookie(&http.Cookie{Name: "access_token", Value: ""})
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 with empty cookie, got %d", w.Code)
		}
	})

	t.Run("no cookie and no Authorization header returns 401", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 with no cookie and no header, got %d", w.Code)
		}
	})
}

func TestJWTAuthMiddleware_ServiceTokenFallback(t *testing.T) {
	secret := []byte("secret")
	serviceToken := "test-service-token-xyz"
	acceptedToken := "rotation-token"
	systemTenantID := "11111111-2222-3333-4444-555555555555"

	newRouter := func(opts ...JWTOption) *gin.Engine {
		r := gin.New()
		r.Use(JWTAuthMiddleware(secret, opts...))
		r.GET("/ok", func(c *gin.Context) { c.String(200, "ok") })
		return r
	}
	r := gin.New()
	tokens := ServiceTokens{Current: serviceToken, Accepted: acceptedToken}
	r.Use(JWTAuthMiddleware(secret, WithServiceTokenIdentity(tokens, uuid.MustParse(systemTenantID))))
	r.GET("/ok", func(c *gin.Context) {
		if c.GetString(string(ctxkeys.KeyUserID)) != "00000000-0000-0000-0000-000000000000" {
			t.Fatalf("expected service user ID")
		}
		if c.GetString(string(ctxkeys.KeyTenantID)) != systemTenantID {
			t.Fatalf("expected service tenant ID")
		}
		if c.GetString(string(ctxkeys.KeyEmail)) != "service@internal" {
			t.Fatalf("expected service email")
		}
		if c.GetString(string(ctxkeys.KeyRole)) != "service" {
			t.Fatalf("expected service role")
		}
		if c.GetString(string(ctxkeys.KeyAuthType)) != "service" {
			t.Fatalf("expected auth_type service")
		}
		c.String(200, "ok")
	})

	for _, token := range []string{serviceToken, acceptedToken} {
		t.Run(token, func(t *testing.T) {
			w := httptest.NewRecorder()
			req, _ := http.NewRequestWithContext(t.Context(), "GET", "/ok", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200 with service token, got %d", w.Code)
			}
		})
	}

	t.Run("service token without the option returns 401 even when SERVICE_TOKEN is set", func(t *testing.T) {
		t.Setenv("SERVICE_TOKEN", serviceToken)
		w := httptest.NewRecorder()
		req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
		req.Header.Set("Authorization", "Bearer "+serviceToken)
		newRouter().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 without WithServiceIdentity, got %d", w.Code)
		}
	})

	t.Run("empty configured service token returns 401", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
		req.Header.Set("Authorization", "Bearer ")
		newRouter(WithServiceIdentity("", uuid.MustParse(systemTenantID))).ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 with empty service token, got %d", w.Code)
		}
	})

	t.Run("invalid JWT with wrong service token returns 401", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
		req.Header.Set("Authorization", "Bearer wrong-token")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 with wrong service token, got %d", w.Code)
		}
	})
}

func TestJWTAuthMiddleware_WebSocketBypass(t *testing.T) {
	secret := []byte("secret")
	r := gin.New()
	r.Use(JWTAuthMiddleware(secret))
	r.GET("/ok", func(c *gin.Context) { c.String(200, "ok") })

	tests := []struct {
		name    string
		upgrade string
		conn    string
		want    int
	}{
		{
			name:    "websocket upgrade bypasses auth",
			upgrade: "websocket",
			conn:    "Upgrade",
			want:    http.StatusOK,
		},
		{
			name:    "upgrade header only",
			upgrade: "websocket",
			conn:    "",
			want:    http.StatusUnauthorized,
		},
		{
			name:    "connection header only",
			upgrade: "",
			conn:    "Upgrade",
			want:    http.StatusUnauthorized,
		},
		{
			name:    "http2 upgrade not allowed",
			upgrade: "h2c",
			conn:    "Upgrade",
			want:    http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req, _ := http.NewRequestWithContext(context.Background(), "GET", "/ok", nil)
			if tt.upgrade != "" {
				req.Header.Set("Upgrade", tt.upgrade)
			}
			if tt.conn != "" {
				req.Header.Set("Connection", tt.conn)
			}
			r.ServeHTTP(w, req)
			if w.Code != tt.want {
				t.Fatalf("expected %d, got %d", tt.want, w.Code)
			}
		})
	}
}
