package cmd

import (
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/abuse"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
)

// inspectFinding is one rule match against collected data. Findings only
// annotate the report; collection never depends on them.
type inspectFinding struct {
	Rule    string `json:"rule"`
	Subject string `json:"subject"`
	Detail  string `json:"detail"`
}

// inspectRule is one entry of the --check table.
type inspectRule struct {
	ID   string
	Eval func(r *tenantInspectReport) []inspectFinding
}

const (
	// inspectBurstWindow is how soon after signup creations count as a burst.
	inspectBurstWindow = time.Hour
	// inspectBurstStreams and inspectBurstTokens are the creation counts
	// inside inspectBurstWindow that make a burst.
	inspectBurstStreams = 3
	inspectBurstTokens  = 2
	// inspectManySourceAddresses and inspectManySourceCountries are the
	// distinct publisher addresses and countries in the window that count as
	// ingest from many places.
	inspectManySourceAddresses = 5
	inspectManySourceCountries = 3
)

// inspectTunnelSuffixes are public tunnel services that expose a host behind
// NAT under their own domain.
var inspectTunnelSuffixes = []string{
	"trycloudflare.com", "cfargotunnel.com",
	"ngrok.io", "ngrok.app", "ngrok.dev", "ngrok-free.app", "ngrok-free.dev",
	"loca.lt", "localtunnel.me", "serveo.net", "serveousercontent.com", "localhost.run", "lhr.life", "lhr.rocks",
	"bore.pub", "pinggy.io", "pinggy.link", "pinggy.online", "telebit.cloud", "tunnelto.dev", "devtunnels.ms",
	"playit.gg", "ply.gg", "portmap.io", "localto.net", "zrok.io", "loophole.site", "tailscale.net", "ts.net",
}

var inspectNumericHost = regexp.MustCompile(`^(0x[0-9a-f]+|[0-9]+)(\.(0x[0-9a-f]+|[0-9]+))*$`)

// inspectInternalSuffixes are names that only resolve inside a private network.
var inspectInternalSuffixes = []string{".localhost", ".local", ".internal", ".lan", ".home.arpa", ".intranet", ".corp", ".private"}

// inspectNonNetworkSchemes run a local process or read a local file on the
// edge instead of connecting to a network peer.
var inspectNonNetworkSchemes = []string{"file", "exec", "pipe", "unix", "stdin", "data", "playlist"}

// inspectExpectedSchemes are the schemes each endpoint kind normally uses.
var inspectExpectedSchemes = map[string][]string{
	"pull_source": {"rtsp", "rtsps", "srt", "rist", "dtsc", "http", "https", "http-ts", "https-ts", "http-hls", "https-hls", "tsudp", "rtmp", "rtmps"},
	"push_target": {"rtmp", "rtmps", "srt"},
	"webhook":     {"https"},
}

// inspectExpectedIngestProtocols are the publisher protocols Foghorn names
// (see mist.IngestProtocol); any other value is a connector it did not map.
var inspectExpectedIngestProtocols = []string{"rtmp", "srt", "whip", "mkv"}

var inspectRules = []inspectRule{
	{ID: "private-host", Eval: ruleInspectPrivateHost},
	{ID: "tunnel-host", Eval: ruleInspectTunnelHost},
	{ID: "restream-host", Eval: ruleInspectRestreamHost},
	{ID: "non-network-scheme", Eval: ruleInspectNonNetworkScheme},
	{ID: "unusual-protocol", Eval: ruleInspectUnusualProtocol},
	{ID: "burst-after-signup", Eval: ruleInspectBurstAfterSignup},
	{ID: "many-ingest-sources", Eval: ruleInspectManyIngestSources},
}

func evaluateInspectRules(r *tenantInspectReport) []inspectFinding {
	findings := []inspectFinding{}
	for _, rule := range inspectRules {
		findings = append(findings, rule.Eval(r)...)
	}
	return findings
}

func inspectEndpointSubject(e inspectEndpoint) string {
	return e.Kind + " " + e.ID
}

// inspectHostname strips the port and IPv6 brackets from a host.
func inspectHostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return hostname.Comparable(host)
}

// inspectPrivateHostReason names why a host is not a public internet host,
// or returns "" for a public one.
func inspectPrivateHostReason(host string) string {
	name := inspectHostname(host)
	if name == "" {
		return ""
	}
	if ip, err := netip.ParseAddr(name); err == nil {
		ip = ip.Unmap()
		switch {
		case ip.IsLoopback():
			return "loopback address"
		case ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast():
			return "link-local address"
		case ip.IsPrivate():
			return "private address"
		case ip.IsUnspecified():
			return "unspecified address"
		case ip.IsMulticast():
			return "multicast address"
		case netip.MustParsePrefix("100.64.0.0/10").Contains(ip):
			return "shared address space (CGNAT)"
		}
		return ""
	}
	if name == "localhost" {
		return "localhost"
	}
	for _, suffix := range inspectInternalSuffixes {
		if strings.HasSuffix(name, suffix) {
			return "internal name (" + suffix + ")"
		}
	}
	// Resolvers read 2130706433 or 0x7f.1 as IPv4 addresses.
	if inspectNumericHost.MatchString(name) {
		return "numeric name that resolvers may read as an IP address"
	}
	if !strings.Contains(name, ".") {
		return "single-label name"
	}
	return ""
}

// inspectEndpointFindings runs the endpoint rules over one tenant's
// endpoints; `admin signals` shares them with `admin tenants inspect`.
func inspectEndpointFindings(endpoints []inspectEndpoint) []inspectFinding {
	var out []inspectFinding
	out = append(out, endpointPrivateHostFindings(endpoints)...)
	out = append(out, endpointTunnelHostFindings(endpoints)...)
	out = append(out, endpointRestreamHostFindings(endpoints)...)
	out = append(out, endpointNonNetworkSchemeFindings(endpoints)...)
	out = append(out, endpointUnusualSchemeFindings(endpoints)...)
	return out
}

func ruleInspectPrivateHost(r *tenantInspectReport) []inspectFinding {
	return endpointPrivateHostFindings(r.Endpoints)
}

func endpointPrivateHostFindings(endpoints []inspectEndpoint) []inspectFinding {
	var out []inspectFinding
	for _, e := range endpoints {
		if reason := inspectPrivateHostReason(e.Host); reason != "" {
			out = append(out, inspectFinding{Rule: "private-host", Subject: inspectEndpointSubject(e), Detail: fmt.Sprintf("%s://%s is a %s", e.Scheme, e.Host, reason)})
		}
	}
	return out
}

func ruleInspectTunnelHost(r *tenantInspectReport) []inspectFinding {
	return endpointTunnelHostFindings(r.Endpoints)
}

func endpointTunnelHostFindings(endpoints []inspectEndpoint) []inspectFinding {
	var out []inspectFinding
	for _, e := range endpoints {
		name := inspectHostname(e.Host)
		for _, suffix := range inspectTunnelSuffixes {
			if name == suffix || strings.HasSuffix(name, "."+suffix) {
				out = append(out, inspectFinding{Rule: "tunnel-host", Subject: inspectEndpointSubject(e), Detail: fmt.Sprintf("%s://%s is on tunnel service %s", e.Scheme, e.Host, suffix)})
				break
			}
		}
	}
	return out
}

func ruleInspectRestreamHost(r *tenantInspectReport) []inspectFinding {
	return endpointRestreamHostFindings(r.Endpoints)
}

// endpointRestreamHostFindings flags hosts matching the IPTV panel and
// restream relay patterns Foghorn's live abuse evaluator also alerts on.
func endpointRestreamHostFindings(endpoints []inspectEndpoint) []inspectFinding {
	var out []inspectFinding
	for _, e := range endpoints {
		if e.Kind == "webhook" {
			continue
		}
		if pattern := abuse.MatchRestreamHost(e.Host); pattern != "" {
			out = append(out, inspectFinding{Rule: "restream-host", Subject: inspectEndpointSubject(e), Detail: fmt.Sprintf("%s://%s matches IPTV/restream pattern %q", e.Scheme, e.Host, pattern)})
		}
	}
	return out
}

func inspectNonNetwork(e inspectEndpoint) bool {
	if e.Kind == "mist_source" {
		return true
	}
	return slices.Contains(inspectNonNetworkSchemes, e.Scheme) || strings.HasSuffix(e.Scheme, "exec")
}

func ruleInspectNonNetworkScheme(r *tenantInspectReport) []inspectFinding {
	return endpointNonNetworkSchemeFindings(r.Endpoints)
}

func endpointNonNetworkSchemeFindings(endpoints []inspectEndpoint) []inspectFinding {
	var out []inspectFinding
	for _, e := range endpoints {
		if !inspectNonNetwork(e) {
			continue
		}
		detail := fmt.Sprintf("scheme %q does not connect to a network peer", e.Scheme)
		if e.Kind == "mist_source" {
			detail = fmt.Sprintf("Mist-native %s source (scheme %q) runs on the edge itself", dashIfEmpty(e.Platform), e.Scheme)
		}
		out = append(out, inspectFinding{Rule: "non-network-scheme", Subject: inspectEndpointSubject(e), Detail: detail})
	}
	return out
}

func endpointUnusualSchemeFindings(endpoints []inspectEndpoint) []inspectFinding {
	var out []inspectFinding
	for _, e := range endpoints {
		expected, known := inspectExpectedSchemes[e.Kind]
		if !known || e.Unreadable != "" || inspectNonNetwork(e) || slices.Contains(expected, e.Scheme) {
			continue
		}
		out = append(out, inspectFinding{Rule: "unusual-protocol", Subject: inspectEndpointSubject(e), Detail: fmt.Sprintf("scheme %q is not one of %s", e.Scheme, strings.Join(expected, ", "))})
	}
	return out
}

func ruleInspectUnusualProtocol(r *tenantInspectReport) []inspectFinding {
	out := endpointUnusualSchemeFindings(r.Endpoints)
	protocols := map[string]int{}
	for _, s := range r.Ingest.Starts {
		if s.Protocol != "" && !slices.Contains(inspectExpectedIngestProtocols, strings.ToLower(s.Protocol)) {
			protocols[s.Protocol]++
		}
	}
	for _, p := range inspectSortedKeys(protocols) {
		out = append(out, inspectFinding{Rule: "unusual-protocol", Subject: "ingest", Detail: fmt.Sprintf("%d ingest start(s) over %q, not one of %s", protocols[p], p, strings.Join(inspectExpectedIngestProtocols, ", "))})
	}
	return out
}

func ruleInspectBurstAfterSignup(r *tenantInspectReport) []inspectFinding {
	signup, err := time.Parse(time.RFC3339, r.Account.CreatedAt)
	if err != nil {
		return nil
	}
	within := func(at string) bool {
		t, parseErr := time.Parse(time.RFC3339, at)
		return parseErr == nil && !t.Before(signup) && t.Sub(signup) <= inspectBurstWindow
	}
	var out []inspectFinding
	streams := 0
	for _, s := range r.Streams {
		if within(s.CreatedAt) {
			streams++
		}
	}
	if streams >= inspectBurstStreams {
		out = append(out, inspectFinding{Rule: "burst-after-signup", Subject: "streams", Detail: fmt.Sprintf("%d streams created within %s of signup", streams, inspectBurstWindow)})
	}
	tokens := 0
	for _, t := range r.API.Tokens {
		if within(t.CreatedAt) {
			tokens++
		}
	}
	if tokens >= inspectBurstTokens {
		out = append(out, inspectFinding{Rule: "burst-after-signup", Subject: "api tokens", Detail: fmt.Sprintf("%d API tokens created within %s of signup", tokens, inspectBurstWindow)})
	}
	return out
}

func ruleInspectManyIngestSources(r *tenantInspectReport) []inspectFinding {
	addresses, countries := map[string]int{}, map[string]int{}
	for _, s := range r.Ingest.Starts {
		if s.SourceAddress != "" {
			addresses[s.SourceAddress]++
		}
		if s.CountryCode != "" {
			countries[s.CountryCode]++
		}
	}
	var out []inspectFinding
	if len(addresses) >= inspectManySourceAddresses {
		out = append(out, inspectFinding{Rule: "many-ingest-sources", Subject: "ingest", Detail: fmt.Sprintf("%d distinct publisher addresses in the window", len(addresses))})
	}
	if len(countries) >= inspectManySourceCountries {
		out = append(out, inspectFinding{Rule: "many-ingest-sources", Subject: "ingest", Detail: fmt.Sprintf("publishers in %d countries: %s", len(countries), strings.Join(inspectSortedKeys(countries), ", "))})
	}
	return out
}

func inspectSortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
