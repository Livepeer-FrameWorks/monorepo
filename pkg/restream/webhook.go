package restream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
)

const maxWebhookURLLength = 2048

// ErrInvalidWebhookURL wraps every rejection of a tenant-supplied webhook URL,
// including a host that does not exist. A resolver failure that may clear on
// retry is reported with ErrDestinationResolution instead.
var ErrInvalidWebhookURL = errors.New("invalid webhook url")

// WebhookDestinationPolicy is the destination policy for tenant-supplied
// webhook endpoints: Bosun's outbound webhooks and playback-auth webhooks.
// Operator restream CIDR exceptions never apply to it. allowPrivate admits
// private (RFC 1918 / ULA) addresses for an isolated cluster whose receivers
// live on its own network. It never opens the platform itself: loopback,
// link-local, cloud metadata, this host's own addresses, and private
// addresses routed into the service mesh (IsPlatformAddress) stay blocked
// either way, as do platform host names (IsPlatformHostName).
func WebhookDestinationPolicy(allowPrivate bool) DestinationPolicy {
	policy := TenantFetchDestinationPolicy()
	policy.AllowPrivate = allowPrivate
	return policy
}

// TenantFetchDestinationPolicy is the policy for a platform host that
// connects to a tenant-supplied URL itself, such as a VOD import source:
// public destinations only, never an address of the platform
// (IsPlatformAddress). A public address assigned to the connecting host
// reaches that host's own services over the local path, past any firewall in
// front of it, so it is refused although it is public.
func TenantFetchDestinationPolicy() DestinationPolicy {
	policy := PublicDestinationPolicy()
	policy.PlatformAddress = IsPlatformAddress
	return policy
}

// IsPlatformHostName reports host names that only ever name the platform:
// the operator domain, the Privateer mesh namespace (*.internal, where every
// platform service is registered), and the local host. They are refused
// whether or not private destinations are allowed, because a customer
// receiver on an isolated network is never addressed through them.
func IsPlatformHostName(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return inDomain(host, "frameworks.network") || inDomain(host, "internal") || isLoopbackHostName(host)
}

func invalidWebhookURL(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidWebhookURL, fmt.Sprintf(format, args...))
}

// ValidateWebhookURL checks a webhook endpoint URL before it is stored and
// returns its normalized form, with an internationalized host in punycode:
// https, a host, no credentials or fragment, no platform host name, a host
// that resolves, and a destination the policy allows. A literal forbidden
// address and a host that resolves to one are both rejected. The sender
// applies the same policy to the address of every connection, so a later
// change of the DNS answer is refused at send time. A policy that allows
// private destinations also accepts plain http and mDNS (.local) host names,
// because a receiver on an isolated network rarely has a publicly trusted
// certificate; the resolved address still decides.
func ValidateWebhookURL(ctx context.Context, policy DestinationPolicy, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", invalidWebhookURL("url is required")
	}
	if len(raw) > maxWebhookURLLength {
		return "", invalidWebhookURL("url is longer than %d characters", maxWebhookURLLength)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", invalidWebhookURL("url does not parse")
	}
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !policy.AllowPrivate) {
		return "", invalidWebhookURL("url must use https")
	}
	if parsed.User != nil {
		return "", invalidWebhookURL("url must not contain credentials; requests are authenticated by their signature")
	}
	if parsed.Fragment != "" || strings.Contains(raw, "#") {
		return "", invalidWebhookURL("url must not contain a fragment")
	}
	if parsed.Hostname() == "" {
		return "", invalidWebhookURL("url must name a host")
	}
	host, err := hostname.Normalize(parsed.Hostname())
	if err != nil {
		return "", invalidWebhookURL("url host is not a valid name")
	}
	if !hostname.IsASCII(parsed.Hostname()) {
		if port := parsed.Port(); port != "" {
			parsed.Host = net.JoinHostPort(host, port)
		} else {
			parsed.Host = host
		}
	}
	if IsPlatformHostName(host) {
		return "", invalidWebhookURL("url host is operator-internal")
	}
	if port := parsed.Port(); port != "" {
		if n, convErr := strconv.Atoi(port); convErr != nil || n <= 0 || n > 65535 {
			return "", invalidWebhookURL("url port is not valid")
		}
	}
	if !policy.AllowPrivate && strings.HasSuffix(host, ".local") {
		return "", invalidWebhookURL("url host is not a public destination")
	}
	if err := policy.ValidateURI(ctx, parsed); err != nil {
		if errors.Is(err, ErrDestinationNotFound) {
			return "", NewResolutionError(fmt.Sprintf("%v: url host %s does not resolve to an address", ErrInvalidWebhookURL, host), ResolutionCause(err), ErrInvalidWebhookURL)
		}
		if errors.Is(err, ErrDestinationResolution) {
			return "", NewResolutionError(fmt.Sprintf("%v: %s", ErrDestinationResolution, host), ResolutionCause(err), ErrDestinationResolution)
		}
		return "", invalidWebhookURL("url is not a public destination: %v", err)
	}
	return parsed.String(), nil
}
