package cmd

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"frameworks/cli/pkg/inventory"

	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
)

// publicAddressService names the service behind each public address.
var publicAddressService = map[string]string{
	"GATEWAY_PUBLIC_URL":   "bridge",
	"WEBAPP_PUBLIC_URL":    "chartroom",
	"MARKETING_PUBLIC_URL": "foredeck",
	"DOCS_PUBLIC_URL":      "logbook",
	"FORMS_PUBLIC_URL":     "steward",
	"STREAMING_INGEST_URL": "edge-ingest",
	"STREAMING_PLAY_URL":   "foghorn",
	"STREAMING_EDGE_URL":   "edge-egress",
}

// The variables scripts/render-public-runtime-config.mjs requires of each app
// when its container starts.
var (
	webAppRequiredURLs = map[string][]string{
		"chartroom": {"GATEWAY_PUBLIC_URL", "WEBAPP_PUBLIC_URL", "MARKETING_PUBLIC_URL", "DOCS_PUBLIC_URL", "STREAMING_INGEST_URL", "STREAMING_PLAY_URL", "STREAMING_EDGE_URL"},
		"foredeck":  {"GATEWAY_PUBLIC_URL", "WEBAPP_PUBLIC_URL", "MARKETING_PUBLIC_URL", "DOCS_PUBLIC_URL", "FORMS_PUBLIC_URL"},
		"logbook":   {"GATEWAY_PUBLIC_URL", "WEBAPP_PUBLIC_URL", "MARKETING_PUBLIC_URL", "DOCS_PUBLIC_URL", "STREAMING_INGEST_URL", "STREAMING_PLAY_URL", "STREAMING_EDGE_URL"},
	}
	webAppRequiredMailboxes = map[string][]string{
		"chartroom": {"ABUSE_EMAIL"},
		"foredeck":  {"FROM_EMAIL", "ABUSE_EMAIL"},
		"logbook":   {"ABUSE_EMAIL"},
	}
	// An app's own address, for the apps whose image has its base path compiled
	// in. The released images are built for the root of their host.
	webAppRootOnlyURL = map[string]string{
		"chartroom": "WEBAPP_PUBLIC_URL",
		"logbook":   "DOCS_PUBLIC_URL",
	}
)

// The public addresses the Go services hand to users, agents and chat channels.
// They leave out or refuse what needs an address they do not have.
var servicePublicURLs = map[string][]string{
	"bridge":    {"GATEWAY_PUBLIC_URL", "MARKETING_PUBLIC_URL", "DOCS_PUBLIC_URL"},
	"skipper":   {"WEBAPP_PUBLIC_URL", "MARKETING_PUBLIC_URL", "DOCS_PUBLIC_URL"},
	"lookout":   {"MARKETING_PUBLIC_URL"},
	"commodore": {"MARKETING_PUBLIC_URL"},
	"foghorn":   {"MARKETING_PUBLIC_URL"},
}

// The services that name the security policy, a Foredeck page, when they refuse
// a sign-up or an account.
var securityPolicyServices = []string{"bridge", "commodore", "foghorn", "skipper"}

// applyPublicAddresses fills the public addresses the operator's env files
// leave out with the names Navigator publishes under the manifest's root
// domain. The abuse mailbox defaults to abuse@ of that domain (RFC 2142).
func applyPublicAddresses(manifest *inventory.Manifest, serviceID string, env map[string]string) {
	urls := webAppRequiredURLs[serviceID]
	if urls == nil {
		urls = servicePublicURLs[serviceID]
	}
	if urls == nil {
		return
	}
	root := strings.Trim(strings.TrimSpace(manifest.RootDomain), ".")
	if root == "" {
		return
	}
	for _, key := range urls {
		if strings.TrimSpace(env[key]) != "" {
			continue
		}
		if fqdn, ok := pkgdns.ServiceFQDN(publicAddressService[key], root); ok {
			env[key] = "https://" + fqdn
		}
	}
	if strings.TrimSpace(env["ABUSE_EMAIL"]) == "" {
		env["ABUSE_EMAIL"] = "abuse@" + root
	}
	if slices.Contains(securityPolicyServices, serviceID) && strings.TrimSpace(env["SECURITY_POLICY_URL"]) == "" {
		env["SECURITY_POLICY_URL"] = strings.TrimRight(strings.TrimSpace(env["MARKETING_PUBLIC_URL"]), "/") + "/security"
	}
}

// The renderer writes these values into HTML, JSON and a script and accepts
// only characters that need no escaping in any of them.
var (
	webAppURLPattern     = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]-]+(?:/[A-Za-z0-9._~%/-]*)?$`)
	webAppMailboxPattern = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+$`)
)

// validateWebAppPublicAddresses refuses what the container would refuse when
// it starts, so a bad value fails the preflight instead of a deployed app.
func validateWebAppPublicAddresses(serviceID string, env map[string]string) error {
	var problems []string
	for _, key := range webAppRequiredURLs[serviceID] {
		value := strings.TrimSpace(env[key])
		parsed, err := url.Parse(value)
		switch {
		case value == "":
			problems = append(problems, key+" is required (derived from the manifest's root_domain when it has one)")
		case err != nil || !webAppURLPattern.MatchString(value):
			problems = append(problems, key+" must be an absolute http(s) URL without credentials, query or fragment")
		case webAppRootOnlyURL[serviceID] == key && strings.Trim(parsed.Path, "/") != "":
			problems = append(problems, key+" must have no path: the released "+serviceID+" image serves the root of its host")
		}
	}
	for _, key := range webAppRequiredMailboxes[serviceID] {
		switch value := strings.TrimSpace(env[key]); {
		case value == "":
			problems = append(problems, key+" is required (set it in the manifest's env files, e.g. gitops config/<cluster>.env)")
		case !webAppMailboxPattern.MatchString(value):
			problems = append(problems, key+" must be a plain mailbox address")
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("service %s: non-dev deploy: %s", serviceID, strings.Join(problems, "; "))
	}
	return nil
}
