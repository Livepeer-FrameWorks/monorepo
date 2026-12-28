package restream

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// MaxPushTargetURIBytes bounds a push target URI.
const MaxPushTargetURIBytes = 4096

// ErrPushTargetDestination marks a push target whose form is acceptable but
// whose host the destination policy refuses. Its text is what the tenant reads,
// on save and as the target's last error: it names the rule but not the address
// a name resolved to or which rule matched, which would describe the network.
var ErrPushTargetDestination = errors.New("destination is not allowed: it must be a public RTMP, RTMPS or SRT address, not a private, reserved or blocked one")

// pushTargetSchemes are the outputs a multistream target may start in Mist.
// Every other scheme names another Mist output, some of which run a command
// or write a file on the edge.
var pushTargetSchemes = map[string]bool{"rtmp": true, "rtmps": true, "srt": true}

// ParsePushTargetURI checks the form of a multistream push target and the
// checks on its host that need no DNS (DestinationPolicy.ValidateHost). Mist
// connects to the target as an outgoing caller only: rtmp, rtmps or srt, a
// host, no fragment, and an SRT target that is a plain caller (SRTMayListen).
// Errors never quote the URI, because it carries the stream key; a refusal
// by the policy matches ErrPushTargetDestination.
func ParsePushTargetURI(raw string, policy DestinationPolicy) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("URI is required")
	}
	if len(raw) > MaxPushTargetURIBytes {
		return nil, fmt.Errorf("URI exceeds %d bytes", MaxPushTargetURIBytes)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("URI is malformed")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if !pushTargetSchemes[scheme] {
		return nil, fmt.Errorf("unsupported scheme %q: must be rtmp, rtmps, or srt", parsed.Scheme)
	}
	if parsed.Hostname() == "" {
		return nil, errors.New("URI must include a host")
	}
	if parsed.Fragment != "" {
		return nil, errors.New("URI fragments are not supported")
	}
	if scheme == "srt" && SRTMayListen(raw, parsed) {
		return nil, errors.New("SRT targets must connect as a caller: no mode other than caller, no adapter, and at most one @")
	}
	if err := policy.ValidateHost(parsed.Hostname()); err != nil {
		return nil, ErrPushTargetDestination
	}
	return parsed, nil
}

// SRTMayListen reports whether an SRT URL is anything but a plain caller,
// which in Mist (as a pull source or a push target) means it binds a port on
// the edge. Mist splits the query only at "&", decodes names and values, and
// keeps the last of a repeated name. A repeated mode, or one in another case,
// counts as listening unless every value is a caller's. An adapter binds the
// connection to a local address. Mist ends the user part at the first "@" and
// net/url at the last, so with more than one they can read different hosts,
// and Mist listens when it reads none.
func SRTMayListen(raw string, parsed *url.URL) bool {
	_, authority, _ := strings.Cut(raw, "://")
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	if strings.Count(authority, "@") > 1 {
		return true
	}
	for param := range strings.SplitSeq(parsed.RawQuery, "&") {
		rawName, rawValue, _ := strings.Cut(param, "=")
		name, nameErr := url.QueryUnescape(rawName)
		if nameErr != nil {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "mode":
			value, valueErr := url.QueryUnescape(rawValue)
			if valueErr != nil || (value != "caller" && value != "client" && value != "default") {
				return true
			}
		case "adapter":
			if rawValue != "" {
				return true
			}
		}
	}
	return false
}
