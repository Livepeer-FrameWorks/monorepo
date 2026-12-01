package handlers

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

// mistAdminQueryNames are the query parameters that Mist's admin page uses: a
// version for its files, and the subscriptions of its WebSocket. Mist runs the
// commands in other parameters, also for a GET, so they are refused.
var mistAdminQueryNames = map[string]bool{"v": true, "logs": true, "accs": true, "streams": true}

// mistCommandQueryNames are the query parameters that Mist's API reads: a
// command, and the function that a script gets its response with.
var mistCommandQueryNames = map[string]bool{"command": true, "callback": true, "jsonp": true}

// RequireMistAdminOrigin only lets pages of the admin page's own origin send
// commands through the /_mist proxy. The session cookie alone does not show
// that: browsers also send it when another site opens a link, and when another
// host of the same site sends a request.
//
// Reading the page and its files needs no Origin, which browsers leave out of
// those requests. Commands in their URL or body are refused for every request.
func RequireMistAdminOrigin() gin.HandlerFunc {
	return func(c *gin.Context) {
		read := c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead
		upgrade := c.Request.Header.Get("Upgrade") != ""
		switch {
		case !mistAdminURLHasNoCommand(c.Request.URL),
			read && (c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) > 0),
			(!read || upgrade) && !fromMistAdminOrigin(c.Request):
			c.AbortWithStatus(http.StatusForbidden)
		default:
			c.Next()
		}
	}
}

func mistAdminURLHasNoCommand(u *url.URL) bool {
	// Mist decodes the path after it has looked for its parameters, so an
	// encoded question mark must not start any.
	if strings.Contains(u.Path, "?") {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	media := isMistMediaPath(mistAdminUpstreamPath(u.Path))
	for name := range query {
		if mistCommandQueryNames[name] || (!media && !mistAdminQueryNames[name]) {
			return false
		}
	}
	return true
}

// mistAdminUpstreamPath returns the path that the proxy requests from Mist for a
// path below its own mount.
func mistAdminUpstreamPath(path string) string {
	if path = strings.TrimPrefix(path, MistAdminCookiePath); path != "" {
		return path
	}
	return "/"
}

// isMistMediaPath reports whether Mist passes a path on to its HTTP output, as
// the stream details and the player of the admin page need. Those have
// parameters of their own. Mist treats such a path as an API request while it
// has no tokens, so the parameters of its API stay refused.
//
// Mist decodes a path once and compares it as it is, with its case, dot segments
// and repeated slashes. The path has to be the decoded one that the proxy sends.
func isMistMediaPath(path string) bool {
	token, ok := mistMediaToken(path)
	return ok && token != ""
}

// mistMediaToken returns the token that Mist reads from a media path. Mist can
// have an empty token, and then takes a path without one for media too.
func mistMediaToken(path string) (token string, ok bool) {
	rest, ok := strings.CutPrefix(path, "/http/")
	if !ok {
		return "", false
	}
	token, _, ok = strings.Cut(rest, "/")
	return token, ok
}

// fromMistAdminOrigin reports whether a page of the origin that serves the
// request sent it. Caddy serves that origin over HTTPS and keeps its Host.
func fromMistAdminOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) != 1 {
		return false
	}
	origin, err := url.Parse(origins[0])
	if err != nil || origin.Scheme != "https" || origin.User != nil || origin.Host == "" ||
		origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return false
	}
	return strings.EqualFold(httpsHostPort(origin.Host), httpsHostPort(r.Host))
}

// httpsHostPort adds the port of HTTPS to a host without a port.
func httpsHostPort(host string) string {
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), "443")
}
