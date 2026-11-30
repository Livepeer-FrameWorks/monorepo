package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRequireMistAdminOrigin(t *testing.T) {
	const host = "edge.example.test"
	gin.SetMode(gin.TestMode)
	reached := false
	r := gin.New()
	r.Any("/_mist/*proxy", RequireMistAdminOrigin(), func(c *gin.Context) { reached = true })

	socket := map[string]string{"Connection": "keep-alive, Upgrade", "Upgrade": "websocket"}
	with := func(base map[string]string, name, value string) map[string]string {
		headers := map[string]string{name: value}
		for key, existing := range base {
			headers[key] = existing
		}
		return headers
	}
	own := map[string]string{"Origin": "https://" + host}
	for name, tc := range map[string]struct {
		method, target, body string
		headers              map[string]string
		allowed              bool
	}{
		"page":                     {method: "GET", target: "/_mist/", allowed: true},
		"page opened from a link":  {method: "GET", target: "/_mist/", headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, allowed: true},
		"script with a version":    {method: "GET", target: "/_mist/main.js?v=12", allowed: true},
		"head":                     {method: "HEAD", target: "/_mist/main.js", allowed: true},
		"command":                  {method: "POST", target: "/_mist/api2", body: "{}", headers: own, allowed: true},
		"command, fetch metadata":  {method: "POST", target: "/_mist/api2", body: "{}", headers: with(own, "Sec-Fetch-Site", "same-origin"), allowed: true},
		"default port":             {method: "POST", target: "/_mist/api2", headers: map[string]string{"Origin": "https://" + strings.ToUpper(host)}, allowed: true},
		"socket":                   {method: "GET", target: "/_mist/ws?logs=100&streams=1", headers: with(socket, "Origin", "https://"+host), allowed: true},
		"stream details":           {method: "GET", target: "/_mist/http/LSP_123/json_live.js?inclzero=1&noinput=1", allowed: true},
		"player media":             {method: "GET", target: "/_mist/http/LSP_123/live%2Bx/index.m3u8?rate=1&metaeverywhere=1", allowed: true},
		"player socket":            {method: "GET", target: "/_mist/http/LSP_123/json_live.js?inclzero=1", headers: with(socket, "Origin", "https://"+host), allowed: true},
		"player socket, no origin": {method: "GET", target: "/_mist/http/LSP_123/json_live.js?inclzero=1", headers: socket},
		"token, command":           {method: "GET", target: "/_mist/http/x/?command=%7B%7D"},
		"token, command after":     {method: "GET", target: "/_mist/http/x/?rate=1&c%6Fmmand=%7B%7D"},
		"token, command, own page": {method: "POST", target: "/_mist/http/x/api2?command=%7B%7D", headers: own},
		"token, callback":          {method: "GET", target: "/_mist/http/x/json_live.js?callback=y"},
		"token, jsonp":             {method: "GET", target: "/_mist/http/x/json_live.js?rate=1&%6Asonp=y"},
		"token, question mark":     {method: "GET", target: "/_mist/http/x/%3Fcommand=1?rate=1"},
		"token, bad encoding":      {method: "GET", target: "/_mist/http/x/y?%zz&rate=1"},
		"token, get with a body":   {method: "GET", target: "/_mist/http/x/y?rate=1", body: "{}", headers: own},
		"empty token":              {method: "GET", target: "/_mist/http//y?rate=1"},
		"token without a path":     {method: "GET", target: "/_mist/http/x?rate=1"},
		"other path":               {method: "GET", target: "/_mist/api/http/x/y?rate=1"},
		"command in a link":        {method: "GET", target: "/_mist/api2?command=%7B%7D"},
		"command after another":    {method: "GET", target: "/_mist/api?a=1&command=%7B%7D"},
		"command after a newline":  {method: "GET", target: "/_mist/api?a=1;command=%7B%7D"},
		"encoded name":             {method: "GET", target: "/_mist/api2?c%6Fmmand=%7B%7D"},
		"encoded name, own origin": {method: "GET", target: "/_mist/api2?%63ommand=%7B%7D", headers: own},
		"invalid encoding":         {method: "GET", target: "/_mist/api2?%zz&command=1"},
		"encoded question mark":    {method: "GET", target: "/_mist/api2%3Fcommand=1"},
		"callback":                 {method: "GET", target: "/_mist/api?callback=x"},
		"jsonp":                    {method: "GET", target: "/_mist/api?jsonp=x"},
		"head command":             {method: "HEAD", target: "/_mist/api2?command=1"},
		"socket command":           {method: "GET", target: "/_mist/ws?command=1", headers: with(socket, "Origin", "https://"+host)},
		"get with a body":          {method: "GET", target: "/_mist/api2", body: "{}", headers: own},
		"command in a post link":   {method: "POST", target: "/_mist/api2?command=1", headers: own},
		"no origin":                {method: "POST", target: "/_mist/api2", body: "{}"},
		"null origin":              {method: "POST", target: "/_mist/api2", headers: map[string]string{"Origin": "null"}},
		"other site":               {method: "POST", target: "/_mist/api2", headers: map[string]string{"Origin": "https://other.test"}},
		"sibling":                  {method: "POST", target: "/_mist/api2", headers: map[string]string{"Origin": "https://tenant.example.test"}},
		"suffix":                   {method: "POST", target: "/_mist/api2", headers: map[string]string{"Origin": "https://" + host + ".other.test"}},
		"other port":               {method: "POST", target: "/_mist/api2", headers: map[string]string{"Origin": "https://" + host + ":8443"}},
		"plain http":               {method: "POST", target: "/_mist/api2", headers: map[string]string{"Origin": "http://" + host}},
		"user info":                {method: "POST", target: "/_mist/api2", headers: map[string]string{"Origin": "https://" + host + "@other.test"}},
		"fetch metadata disagrees": {method: "POST", target: "/_mist/api2", headers: with(own, "Sec-Fetch-Site", "same-site")},
		"delete from another site": {method: "DELETE", target: "/_mist/x", headers: map[string]string{"Origin": "https://other.test"}},
		"preflight":                {method: "OPTIONS", target: "/_mist/api2", headers: map[string]string{"Origin": "https://other.test"}},
		"socket without an origin": {method: "GET", target: "/_mist/ws", headers: socket},
		"socket of another site":   {method: "GET", target: "/_mist/ws", headers: with(socket, "Origin", "https://other.test")},
		"socket in other case":     {method: "GET", target: "/_mist/ws", headers: map[string]string{"Upgrade": "WebSocket", "Origin": "https://other.test"}},
	} {
		t.Run(name, func(t *testing.T) {
			reached = false
			req := httptest.NewRequestWithContext(t.Context(), tc.method, "https://"+host+tc.target, strings.NewReader(tc.body))
			for key, value := range tc.headers {
				req.Header.Set(key, value)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if reached != tc.allowed {
				t.Errorf("reached the proxy: %t, want %t", reached, tc.allowed)
			}
			if !tc.allowed && w.Code != http.StatusForbidden {
				t.Errorf("status = %d, want %d", w.Code, http.StatusForbidden)
			}
		})
	}
}
