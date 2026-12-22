package appconfig

import (
	"net/url"
	"strings"
)

// SessionOrigins are the ALLOWED_ORIGINS whose pages may use the visitor's
// session cookies. The marketing website is left out: it never signs anyone in,
// and it plays streams from any server a visitor or a link names. It keeps its
// entry when it shares an origin with the web application or the docs, which do
// use the session.
func (c *Bridge) SessionOrigins() []string {
	marketing := urlOrigin(c.MarketingPublicURL)
	if marketing == "" || marketing == urlOrigin(c.WebappPublicURL) || marketing == urlOrigin(c.DocsPublicURL) {
		return c.AllowedOrigins
	}
	origins := make([]string, 0, len(c.AllowedOrigins))
	for _, origin := range c.AllowedOrigins {
		if urlOrigin(origin) != marketing {
			origins = append(origins, origin)
		}
	}
	return origins
}

// urlOrigin is the origin a browser sends for a page at raw, or "" when raw is
// not an absolute URL.
func urlOrigin(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	scheme, host := strings.ToLower(parsed.Scheme), strings.ToLower(parsed.Host)
	switch scheme {
	case "https":
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	}
	return scheme + "://" + host
}
