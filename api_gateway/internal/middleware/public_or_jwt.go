package middleware

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"frameworks/api_gateway/internal/clients"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/x402"

	"github.com/gin-gonic/gin"
)

// MaxGraphQLRequestBytes bounds a GraphQL HTTP request body. PublicOrJWTAuth
// reads the body before authenticating the caller, so without a bound an
// anonymous request could make Bridge buffer any amount of memory. A document
// at MaxGraphQLQueryTokens with its variables is far smaller.
const MaxGraphQLRequestBytes = 2 << 20

// RequireJWTAuth requires a valid JWT from cookie or Authorization header.
// Unlike PublicOrJWTAuth, this does not allow unauthenticated access.
func RequireJWTAuth(secret []byte) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Try to get token from Authorization header first, then fall back to cookie
		var token string
		authHeader := c.GetHeader("Authorization")
		if authHeader != "" {
			parts := strings.Split(authHeader, " ")
			if len(parts) == 2 && parts[0] == "Bearer" {
				token = parts[1]
			}
		}

		// Fall back to httpOnly cookie if no Authorization header
		if token == "" {
			if cookieToken, err := c.Cookie("access_token"); err == nil && cookieToken != "" {
				token = cookieToken
			}
		}

		if token == "" {
			MarkAuthFailure(c, AuthFailureNoCredential)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "No authorization token"})
			c.Abort()
			return
		}

		claims, err := validateSessionJWT(token, secret)
		if errors.Is(err, auth.ErrSessionStateUnavailable) {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "Session state unavailable"})
			return
		}
		if err != nil {
			if lapsedCredential(err) {
				MarkAuthFailure(c, AuthFailureNoCredential)
			}
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
			c.Abort()
			return
		}

		// Set user context for downstream handlers
		c.Set(string(ctxkeys.KeyUserID), claims.UserID)
		c.Set(string(ctxkeys.KeyTenantID), claims.TenantID)
		c.Set(string(ctxkeys.KeyEmail), claims.Email)
		c.Set(string(ctxkeys.KeyRole), claims.Role)
		c.Set(string(ctxkeys.KeyAuthType), "jwt")

		// Also set in request context for gRPC client interceptor
		ctx := c.Request.Context()
		ctx = context.WithValue(ctx, ctxkeys.KeyUserID, claims.UserID)
		ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, claims.TenantID)
		ctx = context.WithValue(ctx, ctxkeys.KeyJWTToken, token)
		ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
		ctx = context.WithValue(ctx, ctxkeys.KeyPlatformOperator, claims.HasRole(auth.RolePlatformOperator))
		c.Request = c.Request.WithContext(ctx)

		c.Next()
	}
}

// PublicOrJWTAuth allows unauthenticated access for a small allowlist of read-only
// GraphQL queries; otherwise requires a valid JWT or service token. WebSocket upgrades
// pass through here so InitFunc can resolve identity; operation middleware enforces
// this same public allowlist after the upgrade.
// Supports both Authorization header and httpOnly cookies for JWT.
//
// Flow:
// 1. WebSocket upgrades → pass through (identity in InitFunc, auth at operation time)
// 2. POST requests → check allowlist FIRST
//   - If allowlisted → do NOT require auth, but apply an OPTIONAL JWT when one is
//     present so the caller's tenant/identity is available downstream (e.g. to
//     preserve owner-only fields on resolveIngestEndpoint). A missing or invalid
//     token is ignored, not rejected — the request still proceeds.
//   - If not allowlisted and only a refresh_token cookie is present → 401
//     TOKEN_EXPIRED so the browser refreshes its session
//   - If not allowlisted and no auth is provided → return a 402 x402 challenge
//   - If not allowlisted and auth is provided → require valid auth
//
// 3. Other methods → require auth
func PublicOrJWTAuth(secret []byte, serviceClients *clients.ServiceClients) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Allow WebSocket upgrades; operation auth runs after WS identity setup.
		if auth.IsWebSocketUpgrade(c.Request) {
			c.Next()
			return
		}

		// For POST requests, check allowlist FIRST (before looking at tokens)
		// This ensures public endpoints work even if client sends stale/invalid tokens
		if c.Request.Method == http.MethodPost {
			body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, MaxGraphQLRequestBytes))
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large", "limit_bytes": MaxGraphQLRequestBytes})
				return
			}
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
				c.Abort()
				return
			}
			// Restore body for downstream handler
			c.Request.Body = io.NopCloser(bytes.NewReader(body))

			// If allowlisted, don't require auth — but apply an optional JWT when
			// present so downstream can attribute the caller (invalid/stale tokens
			// are ignored, not rejected).
			if isAllowlistedQuery(body) {
				if authResult := optionalJWTAuthResult(c.Request, secret); authResult != nil {
					c.Set(string(ctxkeys.KeyUserID), authResult.UserID)
					c.Set(string(ctxkeys.KeyTenantID), authResult.TenantID)
					c.Set(string(ctxkeys.KeyEmail), authResult.Email)
					c.Set(string(ctxkeys.KeyRole), authResult.Role)
					c.Set(string(ctxkeys.KeyAuthType), authResult.AuthType)
					ctx := ApplyAuthToContext(c.Request.Context(), authResult)
					c.Request = c.Request.WithContext(ctx)
					c.Next()
					return
				}
				c.Set(string(ctxkeys.KeyPublicAllowlisted), true)
				ctx := context.WithValue(c.Request.Context(), ctxkeys.KeyPublicAllowlisted, true)
				c.Request = c.Request.WithContext(ctx)
				c.Next()
				return
			}
		}

		if !hasAuthCredentials(c.Request) {
			// A browser whose short-lived access_token cookie expired still
			// sends its refresh_token cookie. That caller is a signed-in user
			// who must refresh, not an anonymous caller to charge via x402.
			if hasRefreshTokenCookie(c.Request) {
				MarkAuthFailure(c, AuthFailureNoCredential)
				c.JSON(http.StatusUnauthorized, gin.H{"error": "access token expired", "code": "TOKEN_EXPIRED"})
				c.Abort()
				return
			}
			opName, variables := extractGraphQLRequest(c)
			resourcePath := c.Request.URL.Path
			if opName != "" {
				if resource := graphqlResourcePath(opName, variables); resource != "" {
					resourcePath = resource
				} else {
					resourcePath = "graphql://" + opName
				}
			}
			var x402Provider X402Provider
			if serviceClients != nil && serviceClients.Purser != nil {
				x402Provider = serviceClients.Purser
			}
			response, paymentRequired := build402ResponseWithHeader(c.Request.Context(), "", opName, resourcePath, x402Provider, nil)
			if paymentRequired != "" {
				c.Header(x402.PaymentRequiredHeader, paymentRequired)
			}
			c.JSON(http.StatusPaymentRequired, response)
			c.Abort()
			return
		}

		authResult, err := AuthenticateRequest(c.Request.Context(), c.Request, serviceClients, secret, AuthOptions{
			AllowCookies: true,
			AllowWallet:  true,
		}, nil)
		if errors.Is(err, ErrAuthBackendUnavailable) {
			// The credential could not be checked, which says nothing about
			// whether it is valid; 503 tells the client to retry.
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication unavailable", "code": "UNAVAILABLE"})
			c.Abort()
			return
		}
		if errors.Is(err, ErrAccountDeactivated) {
			c.AbortWithStatusJSON(http.StatusForbidden, AccountSuspendedBody())
			return
		}
		if WriteSignupRateLimited(c.Writer, err) {
			c.Abort()
			return
		}
		if err != nil {
			if lapsedCredential(err) {
				MarkAuthFailure(c, AuthFailureNoCredential)
			}
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication failed"})
			c.Abort()
			return
		}
		if authResult == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			c.Abort()
			return
		}

		c.Set(string(ctxkeys.KeyUserID), authResult.UserID)
		c.Set(string(ctxkeys.KeyTenantID), authResult.TenantID)
		c.Set(string(ctxkeys.KeyEmail), authResult.Email)
		c.Set(string(ctxkeys.KeyRole), authResult.Role)
		c.Set(string(ctxkeys.KeyAuthType), authResult.AuthType)
		c.Set(string(ctxkeys.KeyPlatformOperator), authResult.PlatformOperator)
		if authResult.AuthType == "api_token" {
			tokenID := authResult.TokenID
			if tokenID == "" {
				tokenID = authResult.APIToken
			}
			c.Set(string(ctxkeys.KeyAPITokenHash), hashIdentifier(tokenID))
			c.Set(string(ctxkeys.KeyPermissions), authResult.Permissions)
		}

		ctx := ApplyAuthToContext(c.Request.Context(), authResult)

		// Also forward X-PAYMENT header in context for downstream gRPC calls (viewer-pays flows)
		if xPayment := GetX402PaymentHeader(c.Request); xPayment != "" {
			ctx = context.WithValue(ctx, ctxkeys.KeyXPayment, xPayment)
		}

		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// lapsedCredential reports whether err rejects a token this platform issued
// that has since expired or been signed out, as opposed to one that never
// authenticated.
func lapsedCredential(err error) bool {
	return errors.Is(err, auth.ErrExpiredJWT) || errors.Is(err, ErrSessionRevoked)
}

func hasAuthCredentials(r *http.Request) bool {
	if r == nil {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return true
	}
	if strings.TrimSpace(GetX402PaymentHeader(r)) != "" {
		return true
	}
	if strings.TrimSpace(r.Header.Get("X-Wallet-Address")) != "" {
		return true
	}
	if _, err := r.Cookie("access_token"); err == nil {
		return true
	}
	return false
}

func hasRefreshTokenCookie(r *http.Request) bool {
	if r == nil {
		return false
	}
	cookie, err := r.Cookie("refresh_token")
	return err == nil && cookie.Value != ""
}

func optionalJWTAuthResult(r *http.Request, secret []byte) *AuthResult {
	if r == nil {
		return nil
	}
	token := ""
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if authHeader != "" {
		parts := strings.Split(authHeader, " ")
		if len(parts) == 2 && parts[0] == "Bearer" {
			token = parts[1]
		}
	}
	if token == "" {
		if cookieToken, err := r.Cookie("access_token"); err == nil && cookieToken != nil {
			token = cookieToken.Value
		}
	}
	if token == "" {
		return nil
	}
	claims, err := validateSessionJWT(token, secret)
	if err != nil {
		return nil
	}
	return &AuthResult{
		UserID:   claims.UserID,
		TenantID: claims.TenantID,
		Email:    claims.Email,
		Role:     claims.Role,
		AuthType: "jwt",
		JWTToken: token,
	}
}
