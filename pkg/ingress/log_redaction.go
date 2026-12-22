package ingress

import (
	"fmt"
	"regexp"
	"strings"
)

// CredentialURIRegexp matches the stream key in every publishing URI a
// FrameWorks HTTP ingress serves: WHIP (/webrtc/<key>, /whip/<key>), the
// Foghorn ingest front door (/ingest/<key>) and HTTP Matroska pushes
// (/<key>.mkv, /<key>.webm, under any prefix such as /view/). Playback IDs
// share the Matroska URL shape and are redacted with it. A stream key (sk_...)
// is also matched anywhere else in the URI.
//
// A misspelled path carries the key as well, so segments match in any case,
// percent-encoding and number of slashes, and everything that follows a
// publishing segment is matched up to the query.
//
// It is one RE2 expression with one replacement so it renders as a single
// Caddy `regexp` log filter, which every supported Caddy version has; the
// `multi_regexp` filter only exists from Caddy 2.11. Characters that would
// need escaping in a Caddyfile, Jinja or YAML string are avoided.
var CredentialURIRegexp = `(` + credentialSlash + `+)(?:(` + credentialPathPrefix + `)[^?]+|[^/?]+(` + matroskaSuffix + `))|(` + streamKeyBoundary + `)` + streamKey

// The parts every rendered redaction is built from.
const (
	// credentialPathSegments are the path segments a stream key follows:
	// the Foghorn ingest front door and WHIP's two publish paths.
	credentialPathSegments = `ingest|webrtc|whip`
	credentialSlash        = `(?:/|%2[fF])`
	// streamKeyBoundary is the character in front of a stream key, which keeps
	// words that end in sk, as in disk_usage, out of the redaction.
	streamKeyBoundary = `[^a-zA-Z0-9]|%[0-9a-fA-F][0-9a-fA-F]`
)

// Both proxies log the original, escaped request target, while the upstream
// may decode it, so each letter matches in all its raw spellings.
var (
	credentialPathPrefix = `(?:` + anySpelling("ingest") + `|` + anySpelling("webrtc") + `|` + anySpelling("whip") + `)` + credentialSlash + `+`
	matroskaSuffix       = `(?:[.]|%2[eE])(?:` + anySpelling("mkv") + `|` + anySpelling("webm") + `)`
	streamKey            = anySpelling("sk") + `(?:_|%5[fF])[^/?&]*`
)

// anySpelling matches a lower-case word in either case, each letter raw or
// percent-encoded.
func anySpelling(word string) string {
	var pattern strings.Builder
	for _, c := range []byte(word) {
		upper := c - 'a' + 'A'
		low := fmt.Sprintf("%x", c&0xf)
		if low[0] >= 'a' {
			low = "[" + low + strings.ToUpper(low) + "]"
		}
		fmt.Fprintf(&pattern, "(?:[%c%c]|%%[%x%x]%s)", c, upper, upper>>4, c>>4, low)
	}
	return pattern.String()
}

// CredentialURIReplacement replaces a CredentialURIRegexp match, keeping the
// path prefix and the Matroska extension.
const CredentialURIReplacement = `${1}${2}${4}REDACTED${3}`

var credentialURI = regexp.MustCompile(CredentialURIRegexp)

// RedactCredentialURI applies the redaction exactly as Caddy's regexp log
// filter does (Regexp.ReplaceAllString over the logged request URI).
func RedactCredentialURI(uri string) string {
	return credentialURI.ReplaceAllString(uri, CredentialURIReplacement)
}

// CaddyCredentialURILogField is the Caddy `format filter` fields entry that
// redacts publishing credentials from logged request URIs.
func CaddyCredentialURILogField() string {
	return `request>uri regexp "` + CredentialURIRegexp + `" "` + CredentialURIReplacement + `"`
}

// NginxMapEntry is one regex key and value of an Nginx map block.
type NginxMapEntry struct {
	Regex string
	Value string
}

// NginxCredentialURIMap returns the regex entries of the Nginx
// `map $request_uri $frameworks_path_redacted_uri` block, in order (Nginx uses
// the first matching regex). An Nginx map cannot substitute inside a value, so
// each path alternative of CredentialURIRegexp becomes one whole-URI entry
// that rebuilds the URI around the redacted key. NginxStreamKeyMap then
// redacts what is left of the result.
func NginxCredentialURIMap() []NginxMapEntry {
	const value = `${fw_prefix}REDACTED${fw_rest}`
	return []NginxMapEntry{
		{Regex: `^(?<fw_prefix>.*?` + credentialSlash + credentialPathPrefix + `)[^?]+(?<fw_rest>.*)$`, Value: value},
		{Regex: `^(?<fw_prefix>.*?` + credentialSlash + `)[^/?]+(?<fw_rest>` + matroskaSuffix + `.*)$`, Value: value},
	}
}

// NginxStreamKeyMap returns the map entry that cuts a logged value at the
// first stream key in it. It drops the rest of the value, which may contain
// another key.
func NginxStreamKeyMap() []NginxMapEntry {
	return []NginxMapEntry{{Regex: `^(?<fw_prefix>.*?(?:` + streamKeyBoundary + `))` + streamKey, Value: `${fw_prefix}REDACTED`}}
}

// NginxCredentialMapBlocks renders the Nginx maps that set
// $frameworks_logged_uri and $frameworks_logged_referer, indented for the http
// block.
func NginxCredentialMapBlocks(indent string) string {
	return nginxMapBlock(indent, "$request_uri", "$frameworks_path_redacted_uri", NginxCredentialURIMap()) +
		nginxMapBlock(indent, "$frameworks_path_redacted_uri", "$frameworks_logged_uri", NginxStreamKeyMap()) +
		nginxMapBlock(indent, "$http_referer", "$frameworks_logged_referer", NginxStreamKeyMap())
}

func nginxMapBlock(indent, source, target string, entries []NginxMapEntry) string {
	var b strings.Builder
	b.WriteString(indent + "map " + source + " " + target + " {\n")
	for _, e := range entries {
		b.WriteString(indent + `    "~` + e.Regex + `" "` + e.Value + "\";\n")
	}
	b.WriteString(indent + "    default " + source + ";\n" + indent + "}\n")
	return b.String()
}

// CredentialPathPrefixes returns the request path prefixes whose next segment
// is a publishing credential, in the order renderers emit them.
func CredentialPathPrefixes() []string {
	segments := strings.Split(credentialPathSegments, "|")
	prefixes := make([]string, len(segments))
	for i, segment := range segments {
		prefixes[i] = "/" + segment + "/"
	}
	return prefixes
}
