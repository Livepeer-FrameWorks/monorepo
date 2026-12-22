package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

var crossOriginAllowList = []string{"https://chartroom.example.net", " https://logbook.example.net/ ", "*.example.net", "not an origin"}

func crossOriginRequest(method string, headers map[string]string) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), method, "https://bridge.example.net/auth/device/approve", nil)
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	return r
}

func TestCrossOriginWrites(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const edge = "https://edge-1.customer.example.net"
	for _, tc := range []struct {
		name          string
		method        string
		headers       map[string]string
		all, withJars int
	}{
		{"native client", "POST", nil, 200, 200},
		{"native client with a cookie", "POST", map[string]string{"Cookie": "a=b"}, 200, 200},
		{"dashboard", "POST", map[string]string{"Origin": "https://chartroom.example.net", "Sec-Fetch-Site": "same-site", "Cookie": "a=b"}, 200, 200},
		{"docs, listed with spaces and a slash", "PATCH", map[string]string{"Origin": "https://logbook.example.net", "Sec-Fetch-Site": "same-site", "Cookie": "a=b"}, 200, 200},
		{"own origin that is not listed", "POST", map[string]string{"Origin": "https://bridge.example.net", "Sec-Fetch-Site": "same-origin", "Cookie": "a=b"}, 200, 200},
		{"own origin in an old browser", "POST", map[string]string{"Origin": "https://bridge.example.net", "Cookie": "a=b"}, 200, 200},
		{"customer edge under a wildcard", "POST", map[string]string{"Origin": edge, "Sec-Fetch-Site": "same-site", "Cookie": "a=b"}, 403, 403},
		{"customer edge in an old browser", "POST", map[string]string{"Origin": edge, "Cookie": "a=b"}, 403, 403},
		{"customer edge without cookies", "POST", map[string]string{"Origin": edge, "Sec-Fetch-Site": "same-site"}, 403, 200},
		{"customer edge, Origin stripped", "POST", map[string]string{"Sec-Fetch-Site": "same-site", "Cookie": "a=b"}, 403, 403},
		{"unrelated site, Origin stripped", "POST", map[string]string{"Sec-Fetch-Site": "cross-site", "Cookie": "a=b"}, 403, 403},
		{"opaque origin", "POST", map[string]string{"Origin": "null", "Cookie": "a=b"}, 403, 403},
		{"opaque origin with fetch metadata", "POST", map[string]string{"Origin": "null", "Sec-Fetch-Site": "cross-site", "Cookie": "a=b"}, 403, 403},
		{"allowed host over http", "POST", map[string]string{"Origin": "http://chartroom.example.net", "Sec-Fetch-Site": "cross-site", "Cookie": "a=b"}, 403, 403},
		{"allowed host on another port", "POST", map[string]string{"Origin": "https://chartroom.example.net:8443", "Sec-Fetch-Site": "same-site", "Cookie": "a=b"}, 403, 403},
		{"allowed host as a prefix", "POST", map[string]string{"Origin": "https://chartroom.example.net.evil.org", "Cookie": "a=b"}, 403, 403},
		{"own bearer token", "POST", map[string]string{"Origin": edge, "Authorization": "Bearer t", "Cookie": "a=b"}, 200, 200},
		{"replayed basic credentials", "POST", map[string]string{"Origin": edge, "Authorization": "Basic t", "Cookie": "a=b"}, 403, 403},
		{"read", "GET", map[string]string{"Origin": edge, "Sec-Fetch-Site": "same-site", "Cookie": "a=b"}, 200, 200},
		{"delete", "DELETE", map[string]string{"Origin": edge, "Sec-Fetch-Site": "same-site", "Cookie": "a=b"}, 403, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := NewCrossOriginWrites(crossOriginAllowList, false)
			dev := NewCrossOriginWrites(nil, true)
			for _, check := range []struct {
				name    string
				handler gin.HandlerFunc
				want    int
			}{
				{"Reject", guard.Reject(), tc.all},
				{"RejectWithCookies", guard.RejectWithCookies(), tc.withJars},
				{"dev Reject", dev.Reject(), 200},
			} {
				router := gin.New()
				router.Handle(tc.method, "/auth/device/approve", check.handler, func(c *gin.Context) { c.Status(http.StatusOK) })
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, crossOriginRequest(tc.method, tc.headers))
				if rec.Code != check.want {
					t.Errorf("%s = %d, want %d", check.name, rec.Code, check.want)
				}
			}
		})
	}
}

func BenchmarkCrossOriginWrites(b *testing.B) {
	guard := NewCrossOriginWrites(crossOriginAllowList, false)
	for name, headers := range map[string]map[string]string{
		"dashboard": {"Origin": "https://chartroom.example.net", "Sec-Fetch-Site": "same-site", "Cookie": "a=b"},
		"native":    nil,
		"refused":   {"Origin": "https://edge-1.customer.example.net", "Sec-Fetch-Site": "same-site", "Cookie": "a=b"},
	} {
		r := crossOriginRequest(http.MethodPost, headers)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = guard.allowed(r)
			}
		})
	}
}
