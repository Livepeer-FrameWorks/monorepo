package restream

import (
	"net/url"
	"regexp"
	"strings"
)

var schemePrefix = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*):`)

// SchemeHost reduces a media or webhook URL to its lower-case scheme and its
// host with port. User info, path, query and fragment are dropped, because
// they can carry stream keys or passwords. A URL net/url cannot parse keeps
// only a scheme-shaped prefix; ok is false when not even that exists.
func SchemeHost(raw string) (scheme, host string, ok bool) {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Scheme != "" {
		return strings.ToLower(parsed.Scheme), strings.ToLower(parsed.Host), true
	}
	if m := schemePrefix.FindStringSubmatch(raw); m != nil {
		return strings.ToLower(m[1]), "", true
	}
	return "", "", false
}

// MaskTargetURI returns a display-safe destination identity. A restream URI's
// credentials may occupy any path segment, userinfo, query, or fragment, so
// only its scheme and authority are retained.
func MaskTargetURI(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "****"
	}

	masked := &url.URL{
		Scheme: strings.ToLower(parsed.Scheme),
		Host:   parsed.Host,
	}
	if parsed.Path != "" || parsed.RawPath != "" {
		masked.Path = "/redacted"
	}
	return masked.String()
}
