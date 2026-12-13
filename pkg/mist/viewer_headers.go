package mist

import (
	"net/url"
	"strings"
	"unicode"
)

// maxViewerHeaderBytes bounds a stored referrer or user agent so one viewer
// cannot write an arbitrarily large analytics row.
const maxViewerHeaderBytes = 512

// SanitizedViewerURL reduces a viewer request's Origin or Referer header to
// scheme, host and path. Userinfo, query strings and fragments carry session
// tokens and are never kept. A value without a host returns "".
func SanitizedViewerURL(raw string) string {
	parsed := viewerHeaderURL(raw)
	if parsed == nil {
		return ""
	}
	return bound(strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host) + parsed.EscapedPath())
}

// ViewerReferrer reduces a viewer request's Referer, or its Origin when the
// Referer has no host, to the page's host and path, the stored referrer.
func ViewerReferrer(origin, referer string) string {
	for _, raw := range []string{referer, origin} {
		if parsed := viewerHeaderURL(raw); parsed != nil {
			return bound(strings.ToLower(parsed.Host) + parsed.EscapedPath())
		}
	}
	return ""
}

func viewerHeaderURL(raw string) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "null") {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return nil
	}
	return parsed
}

func bound(value string) string {
	if len(value) > maxViewerHeaderBytes {
		return strings.ToValidUTF8(value[:maxViewerHeaderBytes], "")
	}
	return value
}

// ViewerUserAgent returns a viewer request's User-Agent as given, without
// control characters and bounded in length.
func ViewerUserAgent(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	return bound(cleaned)
}
