package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
)

func TestServerErrorsCarryTheRequestID(t *testing.T) {
	const id = "3b1f0a52-6f0e-4a53-8d1e-0c6d5e4f3a2b"
	gin.SetMode(gin.TestMode)
	for name, tc := range map[string]struct {
		status int
		body   any
		want   string
	}{
		"server fault":        {http.StatusServiceUnavailable, gin.H{"error": "try later"}, `{"error":"try later","request_id":"` + id + `"}`},
		"empty object":        {http.StatusInternalServerError, gin.H{}, `{"request_id":"` + id + `"}`},
		"caller's fault":      {http.StatusBadRequest, gin.H{"error": "name is required"}, `{"error":"name is required"}`},
		"already referenced":  {http.StatusInternalServerError, gin.H{"request_id": "x"}, `{"request_id":"x"}`},
		"GraphQL envelope":    {http.StatusInternalServerError, gin.H{"errors": []string{}}, `{"errors":[]}`},
		"not a JSON object":   {http.StatusInternalServerError, []int{1}, `[1]`},
		"successful response": {http.StatusOK, gin.H{"ok": true}, `{"ok":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkeys.KeyRequestID, id))
			}, ReferenceServerErrors())
			router.GET("/", func(c *gin.Context) { c.JSON(tc.status, tc.body) })
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
			if w.Code != tc.status || w.Body.String() != tc.want {
				t.Fatalf("answer = %d %s, want %d %s", w.Code, w.Body, tc.status, tc.want)
			}
		})
	}
}
