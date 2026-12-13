package cmd

import (
	"fmt"
	"testing"
	"time"
)

func endpointReport(endpoints ...inspectEndpoint) *tenantInspectReport {
	return &tenantInspectReport{Endpoints: endpoints}
}

func ruleSubjects(findings []inspectFinding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Subject)
	}
	return out
}

func TestInspectRulePrivateHost(t *testing.T) {
	for host, want := range map[string]string{
		"127.0.0.1:1935":         "loopback address",
		"[::1]:9000":             "loopback address",
		"169.254.169.254":        "link-local address",
		"[fe80::1]":              "link-local address",
		"10.1.2.3":               "private address",
		"192.168.1.20:554":       "private address",
		"[fd00::5]":              "private address",
		"[::ffff:10.0.0.1]":      "private address",
		"0.0.0.0":                "unspecified address",
		"239.1.1.1:5000":         "multicast address",
		"100.64.3.4":             "shared address space (CGNAT)",
		"localhost:8080":         "localhost",
		"cam.local":              "internal name (.local)",
		"db.svc.internal":        "internal name (.internal)",
		"router.home.arpa":       "internal name (.home.arpa)",
		"nas":                    "single-label name",
		"2130706433":             "numeric name that resolvers may read as an IP address",
		"0x7f.1":                 "numeric name that resolvers may read as an IP address",
		"live.twitch.tv":         "",
		"203.0.113.7:1935":       "",
		"[2001:4860:4860::8888]": "",
		"":                       "",
	} {
		if got := inspectPrivateHostReason(host); got != want {
			t.Errorf("%q: got %q, want %q", host, got, want)
		}
	}
	findings := ruleInspectPrivateHost(endpointReport(
		inspectEndpoint{Kind: "pull_source", ID: "a", Scheme: "rtsp", Host: "10.0.0.5:554"},
		inspectEndpoint{Kind: "push_target", ID: "b", Scheme: "rtmp", Host: "live.twitch.tv"},
		inspectEndpoint{Kind: "webhook", ID: "c", Scheme: "http", Host: "localhost:9000"},
	))
	if got := fmt.Sprint(ruleSubjects(findings)); got != "[pull_source a webhook c]" {
		t.Fatalf("subjects = %s", got)
	}
}

func TestInspectRuleTunnelHost(t *testing.T) {
	findings := ruleInspectTunnelHost(endpointReport(
		inspectEndpoint{Kind: "pull_source", ID: "a", Scheme: "https", Host: "foo-bar.trycloudflare.com"},
		inspectEndpoint{Kind: "webhook", ID: "b", Scheme: "https", Host: "abcd.ngrok-free.app:443"},
		inspectEndpoint{Kind: "push_target", ID: "c", Scheme: "rtmp", Host: "Box.Tail1234.TS.NET"},
		inspectEndpoint{Kind: "pull_source", ID: "d", Scheme: "https", Host: "nottrycloudflare.com"},
		inspectEndpoint{Kind: "pull_source", ID: "e", Scheme: "https", Host: "cdn.example.com"},
	))
	if got := fmt.Sprint(ruleSubjects(findings)); got != "[pull_source a webhook b push_target c]" {
		t.Fatalf("subjects = %s", got)
	}
}

func TestInspectRuleRestreamHost(t *testing.T) {
	findings := ruleInspectRestreamHost(endpointReport(
		inspectEndpoint{Kind: "pull_source", ID: "a", Scheme: "http", Host: "line.xtreamcast.example:8080"},
		inspectEndpoint{Kind: "push_target", ID: "b", Scheme: "rtmp", Host: "best-IPTV.example"},
		inspectEndpoint{Kind: "webhook", ID: "c", Scheme: "https", Host: "iptv-hooks.example"},
		inspectEndpoint{Kind: "push_target", ID: "d", Scheme: "rtmp", Host: "live.twitch.tv"},
	))
	if got := fmt.Sprint(ruleSubjects(findings)); got != "[pull_source a push_target b]" {
		t.Fatalf("subjects = %s", got)
	}
}

func TestInspectRuleNonNetworkScheme(t *testing.T) {
	findings := ruleInspectNonNetworkScheme(endpointReport(
		inspectEndpoint{Kind: "mist_source", ID: "a", Scheme: "", Platform: "file"},
		inspectEndpoint{Kind: "pull_source", ID: "b", Scheme: "ts-exec"},
		inspectEndpoint{Kind: "pull_source", ID: "c", Scheme: "file"},
		inspectEndpoint{Kind: "pull_source", ID: "d", Scheme: "h-exec"},
		inspectEndpoint{Kind: "pull_source", ID: "e", Scheme: "srt", Host: "ingest.example.com:9000"},
		inspectEndpoint{Kind: "webhook", ID: "f", Scheme: "https", Host: "hooks.example.com"},
	))
	if got := fmt.Sprint(ruleSubjects(findings)); got != "[mist_source a pull_source b pull_source c pull_source d]" {
		t.Fatalf("subjects = %s", got)
	}
}

func TestInspectRuleUnusualProtocol(t *testing.T) {
	r := endpointReport(
		inspectEndpoint{Kind: "pull_source", ID: "a", Scheme: "gopher", Host: "x.example.com"},
		inspectEndpoint{Kind: "push_target", ID: "b", Scheme: "https", Host: "x.example.com"},
		inspectEndpoint{Kind: "webhook", ID: "c", Scheme: "http", Host: "x.example.com"},
		inspectEndpoint{Kind: "webhook", ID: "d", Scheme: "https", Host: "x.example.com"},
		inspectEndpoint{Kind: "pull_source", ID: "e", Scheme: "srt", Host: "x.example.com"},
		// Already a non-network finding, and an unreadable one has no scheme to judge.
		inspectEndpoint{Kind: "pull_source", ID: "f", Scheme: "ts-exec"},
		inspectEndpoint{Kind: "push_target", ID: "g", Unreadable: "decrypt_failed"},
	)
	r.Ingest.Starts = []inspectIngestStart{{Protocol: "rtmp"}, {Protocol: "WHIP"}, {Protocol: "rtsp"}, {Protocol: "rtsp"}, {Protocol: ""}}
	findings := ruleInspectUnusualProtocol(r)
	if got := fmt.Sprint(ruleSubjects(findings)); got != "[pull_source a push_target b webhook c ingest]" {
		t.Fatalf("subjects = %s (%+v)", got, findings)
	}
	if last := findings[len(findings)-1].Detail; last != `2 ingest start(s) over "rtsp", not one of rtmp, srt, whip, mkv` {
		t.Fatalf("ingest detail = %q", last)
	}
}

func TestInspectRuleBurstAfterSignup(t *testing.T) {
	signup := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return signup.Add(d).Format(time.RFC3339) }
	r := &tenantInspectReport{Account: inspectAccount{CreatedAt: at(0)}}
	r.Streams = []inspectStream{{CreatedAt: at(time.Minute)}, {CreatedAt: at(59 * time.Minute)}, {CreatedAt: at(2 * time.Hour)}}
	r.API.Tokens = []inspectAPIToken{{CreatedAt: at(time.Minute)}, {CreatedAt: at(-time.Minute)}}
	if findings := ruleInspectBurstAfterSignup(r); len(findings) != 0 {
		t.Fatalf("below the thresholds: %+v", findings)
	}
	r.Streams = append(r.Streams, inspectStream{CreatedAt: at(time.Hour)})
	r.API.Tokens = append(r.API.Tokens, inspectAPIToken{CreatedAt: at(30 * time.Minute)})
	if got := fmt.Sprint(ruleSubjects(ruleInspectBurstAfterSignup(r))); got != "[streams api tokens]" {
		t.Fatalf("subjects = %s", got)
	}
	r.Account.CreatedAt = ""
	if findings := ruleInspectBurstAfterSignup(r); len(findings) != 0 {
		t.Fatalf("without a signup time: %+v", findings)
	}
}

func TestInspectRuleManyIngestSources(t *testing.T) {
	r := &tenantInspectReport{}
	for i := range 4 {
		r.Ingest.Starts = append(r.Ingest.Starts, inspectIngestStart{SourceAddress: fmt.Sprintf("203.0.113.%d", i), CountryCode: []string{"NL", "DE", "NL", ""}[i]})
	}
	r.Ingest.Starts = append(r.Ingest.Starts, inspectIngestStart{SourceAddress: "203.0.113.0"}, inspectIngestStart{})
	if findings := ruleInspectManyIngestSources(r); len(findings) != 0 {
		t.Fatalf("4 addresses in 2 countries: %+v", findings)
	}
	r.Ingest.Starts = append(r.Ingest.Starts, inspectIngestStart{SourceAddress: "198.51.100.1", CountryCode: "US"})
	findings := ruleInspectManyIngestSources(r)
	if len(findings) != 2 || findings[1].Detail != "publishers in 3 countries: DE, NL, US" {
		t.Fatalf("findings = %+v", findings)
	}
}

// Every rule in the table has a test above and a distinct ID; evaluation
// returns an empty list, never nil, for a clean report.
func TestInspectRuleTableIsComplete(t *testing.T) {
	want := []string{"private-host", "tunnel-host", "restream-host", "non-network-scheme", "unusual-protocol", "burst-after-signup", "many-ingest-sources"}
	if len(inspectRules) != len(want) {
		t.Fatalf("rule table has %d rules, want %d", len(inspectRules), len(want))
	}
	for i, rule := range inspectRules {
		if rule.ID != want[i] {
			t.Errorf("rule %d = %s, want %s", i, rule.ID, want[i])
		}
	}
	if findings := evaluateInspectRules(&tenantInspectReport{}); findings == nil || len(findings) != 0 {
		t.Fatalf("clean report findings = %#v", findings)
	}
}
