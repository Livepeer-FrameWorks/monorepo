package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The status page reads the incident feed without cookies, from an origin that
// may not use the visitor's session.
func TestCORSIncidentFeedIsReadableWithoutCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(CORSMiddleware([]string{"https://app.example.com"}, false))
	router.GET("/v1/status/incidents", func(c *gin.Context) { c.Status(http.StatusOK) })
	router.POST("/auth/refresh", func(c *gin.Context) { c.Status(http.StatusOK) })

	call := func(method, path string) http.Header {
		request := httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody)
		request.Header.Set("Origin", "https://example.com")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response.Header()
	}
	feed := call(http.MethodGet, "/v1/status/incidents")
	if got := feed.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("incident feed Access-Control-Allow-Origin = %q, want *", got)
	}
	if got := feed.Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("incident feed allows credentials: %q", got)
	}
	if got := call(http.MethodPost, "/auth/refresh").Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("/auth/refresh is readable from %q", got)
	}
}
