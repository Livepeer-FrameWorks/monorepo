package main

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// discoveryAddresses are the deployment's own addresses, written into the agent
// discovery files. Those files (docs/skills) are kept with the hosted
// platform's addresses, which name what each link points to.
type discoveryAddresses struct {
	Gateway    string
	Docs       string
	Marketing  string
	AbuseEmail string
}

const canonicalAbuseEmail = "abuse@frameworks.network"

var canonicalHost = regexp.MustCompile(`(https://)?(\*\.)?(bridge\.frameworks\.network|logbook\.frameworks\.network|frameworks\.network)`)

// localize points content at the deployment. It fails when the content needs an
// address that is not configured, so a file never sends an agent to another
// deployment. scripts/render-public-runtime-config.mjs applies the same rules
// to the copies the web apps serve.
func (a discoveryAddresses) localize(content string) (string, error) {
	addresses := map[string]struct{ key, value string }{
		"bridge.frameworks.network":  {"GATEWAY_PUBLIC_URL", a.Gateway},
		"logbook.frameworks.network": {"DOCS_PUBLIC_URL", a.Docs},
		"frameworks.network":         {"MARKETING_PUBLIC_URL", a.Marketing},
	}
	var out strings.Builder
	end := 0
	for _, m := range canonicalHost.FindAllStringSubmatchIndex(content, -1) {
		if partOfLongerName(content, m[0], m[1]) {
			continue
		}
		address := addresses[content[m[6]:m[7]]]
		value := strings.TrimRight(strings.TrimSpace(address.value), "/")
		parsed, err := url.Parse(value)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return "", fmt.Errorf("%s is not set to an absolute http(s) URL", address.key)
		}
		scheme, wildcard := m[2] >= 0, m[4] >= 0
		out.WriteString(content[end:m[0]])
		if scheme && !wildcard {
			out.WriteString(value)
		} else {
			out.WriteString(strings.TrimSuffix(content[m[0]:m[1]], content[m[6]:m[7]]) + parsed.Hostname())
		}
		end = m[1]
	}
	out.WriteString(content[end:])
	localized := out.String()
	if !strings.Contains(localized, canonicalAbuseEmail) {
		return localized, nil
	}
	abuse := strings.TrimSpace(a.AbuseEmail)
	if abuse == "" {
		return "", fmt.Errorf("ABUSE_EMAIL is not set")
	}
	return strings.ReplaceAll(localized, canonicalAbuseEmail, abuse), nil
}

// partOfLongerName reports a match inside another host name or a mailbox, such
// as security@frameworks.network, which receives reports for every deployment.
func partOfLongerName(s string, start, end int) bool {
	if start > 0 && (wordByte(s[start-1]) || strings.IndexByte(".@-", s[start-1]) >= 0) {
		return true
	}
	if end == len(s) {
		return false
	}
	return wordByte(s[end]) || s[end] == '-' || (s[end] == '.' && end+1 < len(s) && wordByte(s[end+1]))
}

func wordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
