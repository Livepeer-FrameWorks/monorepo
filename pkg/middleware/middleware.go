package middleware

import (
	"context"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingress"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

const skipAccessLogKey = "middleware.skip_access_log"

// SkipAccessLog keeps this request out of the access log. A handler that
// refuses a request and reports it itself uses it, so that a caller cannot
// fill the log.
func SkipAccessLog(c *gin.Context) { c.Set(skipAccessLogKey, true) }

// LoggingMiddleware provides structured request logging
func LoggingMiddleware(logger logging.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Start timer
		start := time.Now()

		// Process request
		c.Next()

		if c.GetBool(skipAccessLogKey) {
			return
		}

		// Log request details
		fields := logging.Fields{
			"status":     c.Writer.Status(),
			"method":     c.Request.Method,
			"path":       ingress.RedactCredentialURI(c.Request.URL.Path),
			"latency":    time.Since(start),
			"client_ip":  AttributedClientIP(c),
			"user_agent": c.Request.UserAgent(),
			"tenant_id":  c.GetString(string(ctxkeys.KeyTenantID)),
			"user_id":    c.GetString(string(ctxkeys.KeyUserID)),
			"request_id": c.GetString(string(ctxkeys.KeyRequestID)),
		}
		if len(c.Errors) > 0 {
			fields["error"] = c.Errors.String()
		}
		if sent := c.GetHeader(requestIDHeader); sent != "" {
			fields["client_request_id"] = strings.ToValidUTF8(sent[:min(len(sent), maxLoggedClientRequestID)], "")
		}
		if names, ok := graphQLFieldNames(c); ok {
			fields["graphql_fields"] = names
		}
		logger.WithFields(fields).Info("HTTP request")
	}
}

// graphQLFieldNames lists the distinct schema fields a GraphQL request selected
// at its root. Aliases and arguments are the caller's text and can hold
// credentials, so they are never logged. A request that reached execution and
// selected no API field asked for the schema itself.
func graphQLFieldNames(c *gin.Context) (string, bool) {
	value, ok := c.Get(string(ctxkeys.KeyGraphQLRootFields))
	names, isList := value.([]string)
	if !ok || !isList {
		return "", false
	}
	if len(names) == 0 {
		return "introspection", true
	}
	distinct := slices.Clone(names)
	slices.Sort(distinct)
	return strings.Join(slices.Compact(distinct), ","), true
}

// AttributedClientIP returns the address this request was resolved to, so logs
// name the same caller that rate limiting and routing telemetry did.
//
// Gin's ClientIP believes X-Forwarded-For from any peer, because services here
// do not configure SetTrustedProxies. Using it would let a direct caller write
// a chosen address into the access and panic logs while the rest of the request
// is attributed to their real one — the logs would then misattribute exactly
// the traffic someone had a reason to disguise.
func AttributedClientIP(c *gin.Context) string {
	if resolved, ok := c.Get(string(ctxkeys.KeyClientIP)); ok {
		if ip, ok := resolved.(string); ok && ip != "" {
			return ip
		}
	}
	if c.Request != nil {
		if ip, ok := c.Request.Context().Value(ctxkeys.KeyClientIP).(string); ok && ip != "" {
			return ip
		}
	}
	// No trusted resolution ran for this route: fall back to the peer address
	// rather than a forgeable header.
	return RemoteAddrIP(c.Request)
}

const publicCORSAllowHeaders = "Content-Type, Authorization, X-Tenant-Id, X-Request-Id, X-PAYMENT, PAYMENT-SIGNATURE, X-Wallet-Address, X-Wallet-Signature, X-Wallet-Message, Mcp-Session-Id, Last-Event-ID"

const publicCORSExposeHeaders = "X-Request-ID, X-RateLimit-Limit, X-RateLimit-Remaining, X-RateLimit-Reset, Retry-After, X-Access-Token, X-Access-Token-Expires-At, PAYMENT-REQUIRED, PAYMENT-RESPONSE"

// CORSMiddleware handles CORS headers with origin validation. Credentialed
// CORS stays restricted to configured first-party origins; public protocol
// endpoints allow non-cookie browser clients from any origin.
func CORSMiddleware(allowedOrigins []string, devMode bool) gin.HandlerFunc {
	exactOrigins := make(map[string]bool, len(allowedOrigins))
	var wildcardSuffixes []string
	for _, o := range allowedOrigins {
		trimmed := strings.TrimRight(strings.TrimSpace(o), "/")
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "*.") {
			// "*.example.com" → match origins ending in ".example.com"
			wildcardSuffixes = append(wildcardSuffixes, trimmed[1:]) // store ".example.com"
		} else {
			exactOrigins[trimmed] = true
		}
	}

	isAllowed := func(origin string) bool {
		if devMode {
			return true
		}
		if exactOrigins[origin] {
			return true
		}
		// Extract scheme + host for wildcard matching
		// e.g. "https://app.us.example.com" → check if "://app.us.example.com" has suffix ".example.com"
		for _, suffix := range wildcardSuffixes {
			if idx := strings.Index(origin, "://"); idx >= 0 {
				host := origin[idx+3:]
				if strings.HasSuffix(host, suffix) {
					return true
				}
			}
		}
		return false
	}

	return func(c *gin.Context) {
		c.Header("Vary", "Origin, Access-Control-Request-Method, Access-Control-Request-Headers")

		origin := c.GetHeader("Origin")
		allowed := origin != "" && isAllowed(origin)
		publicAPI := origin != "" && isPublicCORSPath(c.Request.URL.Path)
		if strings.HasPrefix(c.Request.URL.Path, "/ingest/") {
			// The publishing credential is part of the request URI. Apply the
			// cache policy here so OPTIONS responses that abort in this middleware
			// receive the same protection as handler responses.
			c.Header("Cache-Control", "no-store")
		}

		if allowed {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Access-Control-Expose-Headers", publicCORSExposeHeaders)

			if m := c.GetHeader("Access-Control-Request-Method"); m != "" {
				c.Header("Access-Control-Allow-Methods", m)
			} else {
				c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			}

			if h := c.GetHeader("Access-Control-Request-Headers"); h != "" {
				c.Header("Access-Control-Allow-Headers", h)
			} else {
				c.Header("Access-Control-Allow-Headers", publicCORSAllowHeaders)
			}
		} else if publicAPI {
			c.Header("Access-Control-Allow-Origin", "*")
			c.Header("Access-Control-Expose-Headers", publicCORSExposeHeaders)

			if m := c.GetHeader("Access-Control-Request-Method"); m != "" {
				c.Header("Access-Control-Allow-Methods", m)
			} else {
				c.Header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			}

			if h := c.GetHeader("Access-Control-Request-Headers"); h != "" {
				c.Header("Access-Control-Allow-Headers", h)
			} else {
				c.Header("Access-Control-Allow-Headers", publicCORSAllowHeaders)
			}
		}

		if c.Request.Method == http.MethodOptions {
			if allowed || publicAPI {
				c.AbortWithStatus(http.StatusNoContent)
			} else {
				c.AbortWithStatus(http.StatusForbidden)
			}
			return
		}

		if publicAPI && !allowed && c.GetHeader("Cookie") != "" {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}

		c.Next()
	}
}

func isPublicCORSPath(path string) bool {
	switch path {
	case "/graphql", "/graphql/", "/graphql/ws", "/graphql/ws/", "/mcp", "/mcp/":
		return true
	case "/SKILL.md", "/heartbeat.md", "/skill.json", "/llms.txt":
		return true
	case "/v1/status/incidents":
		return true
	case "/.well-known/mcp.json", "/.well-known/oauth-protected-resource", "/.well-known/did.json":
		return true
	}
	// Public publishing and playback are embedded on customer origins. Their
	// handlers enforce media credentials independently of browser cookies.
	if strings.HasPrefix(path, "/ingest/") || strings.HasPrefix(path, "/play/") || strings.HasPrefix(path, "/resolve/") {
		return true
	}
	return strings.HasPrefix(path, "/mcp/")
}

// RecoveryMiddleware provides panic recovery with logging
func RecoveryMiddleware(logger logging.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if err := recover(); err != nil {
				logger.WithFields(logging.Fields{
					"error":      err,
					"stacktrace": string(debug.Stack()),
					"client_ip":  AttributedClientIP(c),
					"method":     c.Request.Method,
					"path":       ingress.RedactCredentialURI(c.Request.URL.Path),
					"request_id": c.GetString(string(ctxkeys.KeyRequestID)),
				}).Error("Request handler panic")

				if c.Writer.Written() {
					c.Abort()
					return
				}
				c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
					"error": "internal error", "request_id": c.GetString(string(ctxkeys.KeyRequestID)),
				})
			}
		}()

		c.Next()
	}
}

const (
	requestIDHeader          = "X-Request-ID"
	maxLoggedClientRequestID = 64
)

// RequestIDMiddleware gives each request an ID made here and returns it in the
// X-Request-ID header. An ID the caller sent is never used, because it could
// repeat or imitate another request's; the access log records it separately.
func RequestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		requestID := GenerateRequestID()
		c.Set(string(ctxkeys.KeyRequestID), requestID)
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkeys.KeyRequestID, requestID))
		c.Header(requestIDHeader, requestID)
		c.Next()
	}
}

// TimeoutMiddleware adds a timeout context to requests
// Note: This sets a timeout context but doesn't interrupt handlers.
// Handlers must check ctx.Done() themselves for true timeout behavior.
func TimeoutMiddleware(timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Create a timeout context
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()

		// Set the timeout context on the request
		c.Request = c.Request.WithContext(ctx)

		// Process request normally - handlers should check ctx.Done()
		c.Next()
	}
}

// GenerateRequestID generates a unique request ID
func GenerateRequestID() string {
	return uuid.New().String()
}
