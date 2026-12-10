package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenants"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// ServiceAuthMiddleware validates a bearer against one service token.
func ServiceAuthMiddleware(expectedToken string) gin.HandlerFunc {
	return ServiceTokens{Current: expectedToken}.Middleware()
}

// Middleware validates a bearer against the configured service tokens.
func (tokens ServiceTokens) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		auth := c.GetHeader("Authorization")
		if auth == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "No authorization header"})
			c.Abort()
			return
		}

		// Extract Bearer token
		parts := strings.Split(auth, " ")
		if len(parts) != 2 || parts[0] != "Bearer" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid authorization header"})
			c.Abort()
			return
		}

		// Validate token
		if err := tokens.Validate(parts[1]); err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			c.Abort()
			return
		}

		c.Next()
	}
}

// APIKeyIdentity holds the claims injected when a request authenticates via API key.
type APIKeyIdentity struct {
	TenantID string
	UserID   string
	Role     string
}

type jwtMiddlewareConfig struct {
	apiKeys         map[string]APIKeyIdentity
	serviceTokens   ServiceTokens
	systemTenantID  uuid.UUID
	validateSession func(context.Context, string) error
}

// JWTOption configures optional behaviour for JWTAuthMiddleware.
type JWTOption func(*jwtMiddlewareConfig)

// WithSessionValidation checks service-owned session state after signature
// verification; static API keys and service credentials bypass this check.
func WithSessionValidation(check func(context.Context, string) error) JWTOption {
	return func(cfg *jwtMiddlewareConfig) { cfg.validateSession = check }
}

// IsWebSocketUpgrade reports whether the request carries the two HTTP upgrade
// tokens required for a WebSocket handshake. Header token matching is
// case-insensitive and comma-aware per HTTP semantics.
func IsWebSocketUpgrade(r *http.Request) bool {
	if r == nil || !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for token := range strings.SplitSeq(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}

// WithAPIKeys registers static API keys that are accepted as Bearer tokens.
// When a request's bearer token matches a key, the associated identity is
// injected into the Gin context and JWT validation is skipped.
func WithAPIKeys(keys map[string]APIKeyIdentity) JWTOption {
	return func(cfg *jwtMiddlewareConfig) {
		cfg.apiKeys = keys
	}
}

// WithServiceIdentity accepts the shared service token as a Bearer token and
// authenticates it as the service account acting for systemTenantID. Without
// this option, or with an empty token, service tokens are rejected.
func WithServiceIdentity(token string, systemTenantID uuid.UUID) JWTOption {
	return WithServiceTokenIdentity(ServiceTokens{Current: token}, systemTenantID)
}

// WithServiceTokenIdentity authenticates either configured service token as
// the same service account.
func WithServiceTokenIdentity(tokens ServiceTokens, systemTenantID uuid.UUID) JWTOption {
	return func(cfg *jwtMiddlewareConfig) {
		cfg.serviceTokens = tokens
		cfg.systemTenantID = systemTenantID
	}
}

// JWTAuthMiddleware validates JWT tokens for web sessions and, with
// WithServiceIdentity, service tokens for service-to-service calls.
// It supports WebSocket upgrade requests by allowing them through for later authentication.
func JWTAuthMiddleware(secret []byte, opts ...JWTOption) gin.HandlerFunc {
	var cfg jwtMiddlewareConfig
	for _, o := range opts {
		o(&cfg)
	}

	return func(c *gin.Context) {
		// Check if this is a WebSocket upgrade request
		if IsWebSocketUpgrade(c.Request) {
			c.Next()
			return
		}

		auth := c.GetHeader("Authorization")
		if auth == "" {
			// Browser clients typically use httpOnly cookies for auth.
			if cookieToken, err := c.Cookie("access_token"); err == nil && cookieToken != "" {
				auth = "Bearer " + cookieToken
			} else {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "No authorization header"})
				c.Abort()
				return
			}
		}

		// Extract Bearer token
		parts := strings.Split(auth, " ")
		if len(parts) != 2 || parts[0] != "Bearer" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid authorization header"})
			c.Abort()
			return
		}

		token := parts[1]

		// Try static API key match first (cheapest check)
		if identity, ok := cfg.apiKeys[token]; ok && token != "" {
			c.Set(string(ctxkeys.KeyUserID), identity.UserID)
			c.Set(string(ctxkeys.KeyTenantID), identity.TenantID)
			c.Set(string(ctxkeys.KeyRole), identity.Role)
			c.Set(string(ctxkeys.KeyAuthType), "api_key")
			c.Next()
			return
		}

		// Try JWT validation
		claims, err := ValidateRevocableSessionJWT(token, secret, nil)
		if err == nil {
			if cfg.validateSession != nil {
				if err := cfg.validateSession(c.Request.Context(), token); err != nil {
					if errors.Is(err, ErrSessionRevoked) {
						c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Session signed out"})
					} else {
						c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "Session state unavailable"})
					}
					return
				}
			}
			c.Set(string(ctxkeys.KeyUserID), claims.UserID)
			c.Set(string(ctxkeys.KeyTenantID), claims.TenantID)
			c.Set(string(ctxkeys.KeyEmail), claims.Email)
			c.Set(string(ctxkeys.KeyRole), claims.Role)
			c.Set(string(ctxkeys.KeyAuthType), "jwt")
			c.Set(string(ctxkeys.KeyJWTToken), token)
			c.Next()
			return
		}

		if cfg.serviceTokens.Matches(token) {
			c.Set(string(ctxkeys.KeyUserID), tenants.ServiceAccountUserID.String())
			c.Set(string(ctxkeys.KeyTenantID), cfg.systemTenantID.String())
			c.Set(string(ctxkeys.KeyEmail), "service@internal")
			c.Set(string(ctxkeys.KeyRole), "service")
			c.Set(string(ctxkeys.KeyAuthType), "service")
			c.Next()
			return
		}

		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid JWT token"})
		c.Abort()
	}
}
