package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// CrossOriginWrites refuses state-changing requests that a browser page outside
// the allowed origins sends with credentials the browser attached on its own.
//
// SameSite does not cover this: customers' edges have names below the platform
// domain, so their pages are same-site with every platform host. Only exact
// origins count. A wildcard such as *.example.com would cover those edges.
//
// Every decision reads request headers only.
type CrossOriginWrites struct {
	protection *http.CrossOriginProtection
	devMode    bool
}

// NewCrossOriginWrites builds the check from the CORS allow list. Wildcard
// entries are ignored. In dev mode every origin is allowed, as in
// CORSMiddleware.
func NewCrossOriginWrites(allowedOrigins []string, devMode bool) *CrossOriginWrites {
	w := &CrossOriginWrites{protection: http.NewCrossOriginProtection(), devMode: devMode}
	for _, origin := range allowedOrigins {
		origin = strings.TrimRight(strings.TrimSpace(origin), "/")
		if origin == "" || strings.HasPrefix(origin, "*") {
			continue
		}
		if err := w.protection.AddTrustedOrigin(origin); err != nil {
			// A malformed entry can never equal a browser's Origin header.
			continue
		}
	}
	return w
}

// Reject refuses every write from a foreign page, with or without cookies. It
// belongs on routes that can also set a session, where a foreign page could
// sign the visitor in to its own account.
func (w *CrossOriginWrites) Reject() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !w.allowed(c.Request) {
			abortCrossOrigin(c)
			return
		}
		c.Next()
	}
}

// RejectWithCookies refuses a write from a foreign page only when it carries
// cookies, for routes that customers' sites call without them.
func (w *CrossOriginWrites) RejectWithCookies() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader("Cookie") != "" && !w.allowed(c.Request) {
			abortCrossOrigin(c)
			return
		}
		c.Next()
	}
}

func (w *CrossOriginWrites) allowed(r *http.Request) bool {
	if w.devMode {
		return true
	}
	// A page cannot attach a bearer token to another origin's request without
	// passing the CORS preflight, so a caller that has one holds its own
	// credential. Browsers do replay Basic credentials by themselves.
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		return true
	}
	return w.protection.Check(r) == nil
}

func abortCrossOrigin(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
		"error":      "requests from this website are not allowed",
		"error_code": "ORIGIN_NOT_ALLOWED",
	})
}
