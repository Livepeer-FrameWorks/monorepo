package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestSkipAccessLogKeepsARequestOutOfTheAccessLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger, hook := logtest.NewNullLogger()
	r := gin.New()
	r.Use(LoggingMiddleware(logger))
	r.GET("/logged", func(*gin.Context) {})
	r.GET("/skipped", SkipAccessLog)
	for path, want := range map[string]int{"/logged": 1, "/skipped": 0} {
		hook.Reset()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if got := len(hook.AllEntries()); got != want {
			t.Errorf("%s wrote %d access log lines, want %d", path, got, want)
		}
	}
}
