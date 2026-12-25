package restream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"syscall"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
)

const (
	allowPrivateEnv = "RESTREAM_ALLOW_PRIVATE_DESTINATIONS"
	allowedCIDRsEnv = "RESTREAM_ALLOWED_PRIVATE_CIDRS"
	deniedCIDRsEnv  = "RESTREAM_DENIED_CIDRS"
)

// ErrDestinationResolution marks a transient failure to resolve a syntactically
// valid destination. Callers should retry it; it is not a policy rejection.
var ErrDestinationResolution = errors.New("destination resolution unavailable")

// ErrDestinationNotFound marks a host the resolver reports as nonexistent, or
// that has no addresses. It also matches ErrDestinationResolution, because a
// caller about to dial may see the name published later; a save-time check
// refuses it as input the tenant must correct.
var ErrDestinationNotFound = errors.New("destination host does not resolve")

// DestinationPolicy is the network boundary for tenant-supplied outbound
// destinations: restream push targets, where operators may add CIDR
// exceptions, and outbound webhook endpoints, which use the zero policy with
// no exceptions. CIDR exceptions are explicit and apply to private,
// loopback, and link-local destinations; unspecified, multicast, and cloud
// metadata endpoints are never valid destinations.
type DestinationPolicy struct {
	AllowPrivate bool
	AllowedCIDRs []*net.IPNet
	DeniedCIDRs  []*net.IPNet
	LookupIP     func(context.Context, string) ([]net.IP, error)
	// PlatformAddress, when set, reports addresses that belong to the
	// platform itself. They are refused regardless of AllowPrivate and CIDR
	// exceptions.
	PlatformAddress func(net.IP) bool
	// BlockedHost, when set, reports hosts the platform refuses to send to. It
	// is asked for the host name and for every address it resolves to, before
	// each connection, so it must answer from memory.
	BlockedHost func(host string) bool
}

// ErrBlockedHost is the refusal of a host on the platform blocklist.
var ErrBlockedHost = errors.New("destination host is not allowed on this platform")

// DestinationPolicyFromValues builds the policy from the raw values of
// RESTREAM_ALLOW_PRIVATE_DESTINATIONS, RESTREAM_ALLOWED_PRIVATE_CIDRS, and
// RESTREAM_DENIED_CIDRS. allowPrivate is true only for "true" (any case) or "1".
func DestinationPolicyFromValues(allowPrivate, allowedCIDRs, deniedCIDRs string) (DestinationPolicy, error) {
	policy := DestinationPolicy{AllowPrivate: AllowPrivateValue(allowPrivate)}
	var err error
	policy.AllowedCIDRs, err = parseCIDRs(allowedCIDRs, allowedCIDRsEnv)
	if err != nil {
		return DestinationPolicy{}, err
	}
	policy.DeniedCIDRs, err = parseCIDRs(deniedCIDRs, deniedCIDRsEnv)
	if err != nil {
		return DestinationPolicy{}, err
	}
	policy.LookupIP = systemLookupIP
	return policy, nil
}

// AllowPrivateValue reads RESTREAM_ALLOW_PRIVATE_DESTINATIONS: true only for
// "true" (any case) or "1".
func AllowPrivateValue(raw string) bool {
	raw = strings.TrimSpace(raw)
	return strings.EqualFold(raw, "true") || raw == "1"
}

// PublicDestinationPolicy is the policy for tenant-supplied webhook endpoints:
// public destinations only, with no operator exceptions, and hostnames
// resolved by the system resolver.
func PublicDestinationPolicy() DestinationPolicy {
	return DestinationPolicy{LookupIP: systemLookupIP}
}

func systemLookupIP(ctx context.Context, host string) ([]net.IP, error) {
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]net.IP, 0, len(addresses))
	for _, address := range addresses {
		out = append(out, address.IP)
	}
	return out, nil
}

func parseCIDRs(raw, envName string) ([]*net.IPNet, error) {
	var networks []*net.IPNet
	for _, value := range strings.Split(raw, ",") {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if ip := net.ParseIP(value); ip != nil {
			bits := 128
			if ip.To4() != nil {
				bits = 32
				ip = ip.To4()
			}
			networks = append(networks, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			return nil, fmt.Errorf("invalid %s entry %q: %w", envName, value, err)
		}
		networks = append(networks, network)
	}
	return networks, nil
}

// ValidateHost applies checks that do not require DNS. It is suitable for the
// API boundary and rejects literal forbidden addresses, well-known metadata
// hostnames, and names no public resolver answers before configuration is
// stored. The policy's private exceptions admit private names, and loopback
// names only when a named range covers loopback. The host is judged in the form
// of hostname.Normalize, and refused when it has none.
func (p DestinationPolicy) ValidateHost(host string) error {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return errors.New("destination host is required")
	}
	// MistServer replaces $variables in a push target, so it would use another
	// host than the one judged here.
	if strings.Contains(host, "$") {
		return errors.New("destination hosts must not contain $")
	}
	host, err := hostname.Normalize(host)
	if err != nil {
		return errors.New("destination host is not a valid name")
	}
	if p.BlockedHost != nil && p.BlockedHost(host) {
		return ErrBlockedHost
	}
	if isMetadataHostname(host) {
		return errors.New("cloud metadata destinations are not allowed")
	}
	if ip, literal := hostAddress(host); literal {
		return p.validateIP(ip)
	}
	// Refused without a lookup, whose result would show the tenant whether the
	// name exists on the resolving host's network.
	if isLoopbackHostName(host) && !p.allowedByCIDR(net.IPv4(127, 0, 0, 1)) && !p.allowedByCIDR(net.IPv6loopback) {
		return errors.New("loopback host names are not allowed")
	}
	if IsPrivateHostName(host) && !p.AllowPrivate && len(p.AllowedCIDRs) == 0 {
		return errors.New("private host names require an explicit operator policy")
	}
	if NumericHostName(host) {
		return errors.New("destination host must be a complete IP address or a DNS name")
	}
	return nil
}

// IsPrivateHostName reports names reserved for a private network: mDNS
// (.local), private-use DNS (.internal), and home networks (.home.arpa).
func IsPrivateHostName(host string) bool {
	return inDomain(host, "local") || inDomain(host, "internal") || inDomain(host, "home.arpa")
}

// isLoopbackHostName reports localhost and the names under it, which name the
// resolving host itself.
func isLoopbackHostName(host string) bool {
	return inDomain(host, "localhost")
}

func inDomain(host, domain string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// hostAddress returns the address a host literal names, with any IPv6 zone
// dropped: the C resolver Mist uses connects a zoned literal to the address
// itself, so the zone does not change what is reached.
func hostAddress(host string) (net.IP, bool) {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil, false
	}
	return net.IP(addr.WithZone("").AsSlice()), true
}

// NumericHostName reports whether the last label of a host that is not an IP
// literal is a decimal or hexadecimal number. The C resolver (inet_aton) reads
// such a host as an IPv4 address (2130706433, 127.1, 0x7f000001 and 0177.0.0.1
// all reach 127.0.0.1) while Go's resolver sends it to DNS, so the address it
// reaches is never the one judged. No top-level domain is numeric.
func NumericHostName(host string) bool {
	label := strings.ToLower(host[strings.LastIndexByte(host, '.')+1:])
	if hex, ok := strings.CutPrefix(label, "0x"); ok {
		return strings.Trim(hex, "0123456789abcdef") == ""
	}
	return label != "" && strings.Trim(label, "0123456789") == ""
}

// ValidateURI resolves hostname destinations and checks every answer
// immediately before Mist is allowed to connect. Mist performs the final
// resolution, so this narrows SSRF exposure but cannot pin DNS by itself. A
// failed lookup is a ResolutionError.
func (p DestinationPolicy) ValidateURI(ctx context.Context, parsed *url.URL) error {
	if parsed == nil {
		return errors.New("destination URI is required")
	}
	host := parsed.Hostname()
	if err := p.ValidateHost(host); err != nil {
		return err
	}
	// Resolvers read a Unicode name differently or not at all.
	if !hostname.IsASCII(host) {
		host = hostname.Comparable(host)
	}
	if _, literal := hostAddress(host); literal {
		return nil
	}
	if p.LookupIP == nil {
		return NewResolutionError(unresolvedHostText, errors.New("no DNS resolver is configured"), ErrDestinationResolution)
	}
	addresses, err := p.LookupIP(ctx, host)
	if dnsErr := (*net.DNSError)(nil); errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return NewResolutionError(unresolvedHostText, err, ErrDestinationNotFound, ErrDestinationResolution)
	}
	if err != nil {
		return NewResolutionError(unresolvedHostText, err, ErrDestinationResolution)
	}
	if len(addresses) == 0 {
		return NewResolutionError(unresolvedHostText, errors.New("the resolver returned no addresses"), ErrDestinationNotFound, ErrDestinationResolution)
	}
	for _, address := range addresses {
		if err := p.validateIP(address); err != nil {
			return fmt.Errorf("destination host resolved to a forbidden address: %w", err)
		}
	}
	return nil
}

func (p DestinationPolicy) validateIP(ip net.IP) error {
	if ip == nil {
		return errors.New("invalid destination address")
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if p.BlockedHost != nil && p.BlockedHost(ip.String()) {
		return ErrBlockedHost
	}
	if ip.IsUnspecified() || ip.IsMulticast() {
		return errors.New("unspecified or multicast destinations are not allowed")
	}
	if IsMetadataIP(ip) {
		return errors.New("cloud metadata destinations are not allowed")
	}
	if containsIP(p.DeniedCIDRs, ip) {
		return errors.New("destination is denied by operator policy")
	}
	if p.PlatformAddress != nil && p.PlatformAddress(ip) {
		return errors.New("platform-internal destinations are not allowed")
	}
	// A NAT64 or 6to4 address reaches the IPv4 address it embeds, so that
	// address decides, unless the operator excepted the IPv6 form itself.
	if embedded := TranslatedIPv4(ip); embedded != nil && !p.allowedByCIDR(ip) {
		return p.validateIP(embedded)
	}
	if p.allowedByCIDR(ip) {
		return nil
	}
	if ip.IsPrivate() && p.AllowPrivate {
		return nil
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || !ip.IsGlobalUnicast() || inNonPublicRange(ip) {
		return errors.New("private or non-public destinations require an explicit operator policy")
	}
	return nil
}

// nonPublicRanges are ranges Go classifies as global unicast that are not
// reachable public destinations. IPv4: "this network", carrier-grade NAT
// shared address space (which overlay and VPN meshes use), IETF protocol
// assignments, documentation, 6to4 relay anycast, benchmarking, and the
// reserved 240.0.0.0/4. IPv6: IETF protocol assignments, which include Teredo,
// ORCHID and benchmarking, and documentation. An operator CIDR exception still
// applies to them.
var nonPublicRanges = func() []*net.IPNet {
	var out []*net.IPNet
	for _, cidr := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "3fff::/20",
	} {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		out = append(out, network)
	}
	return out
}()

// publicIPv6 is the only IPv6 space assigned for public unicast. Everything
// outside it is refused as a whole, because it holds further ways to write an
// IPv4 address (::a.b.c.d, the SIIT form ::ffff:0:a.b.c.d, the local-use NAT64
// prefix 64:ff9b:1::/48) that a translator in the network may honor.
var publicIPv6 = mustCIDR("2000::/3")

// inNonPublicRange reports an address outside public unicast space that Go's
// own classification does not catch.
func inNonPublicRange(ip net.IP) bool {
	return containsIP(nonPublicRanges, ip) || (ip.To4() == nil && !publicIPv6.Contains(ip))
}

var (
	nat64WellKnown = mustCIDR("64:ff9b::/96")
	sixToFour      = mustCIDR("2002::/16")
)

func mustCIDR(cidr string) *net.IPNet {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	return network
}

// TranslatedIPv4 returns the IPv4 address a NAT64 well-known-prefix
// (64:ff9b::/96, RFC 6052) or 6to4 (2002::/16, RFC 3056) address reaches, or
// nil for any other address.
func TranslatedIPv4(ip net.IP) net.IP {
	if len(ip) != net.IPv6len || ip.To4() != nil {
		return nil
	}
	switch {
	case nat64WellKnown.Contains(ip):
		return net.IPv4(ip[12], ip[13], ip[14], ip[15]).To4()
	case sixToFour.Contains(ip):
		return net.IPv4(ip[2], ip[3], ip[4], ip[5]).To4()
	}
	return nil
}

// ValidateIP applies the policy to one resolved address.
func (p DestinationPolicy) ValidateIP(ip net.IP) error {
	return p.validateIP(ip)
}

// ErrDialBlocked marks a connection refused at dial time because the address
// the name resolved to is forbidden by the policy.
var ErrDialBlocked = errors.New("dial blocked by destination policy")

// DialBlockedError is the error DialControl returns. It matches
// ErrDialBlocked, and Reason is the policy's refusal without the address, fit
// to show the tenant who owns the destination.
type DialBlockedError struct {
	Reason error
}

func (e *DialBlockedError) Error() string {
	return ErrDialBlocked.Error() + ": " + e.Reason.Error()
}

// Is reports whether target is ErrDialBlocked.
func (e *DialBlockedError) Is(target error) bool { return target == ErrDialBlocked }

// Unwrap returns the policy's reason.
func (e *DialBlockedError) Unwrap() error { return e.Reason }

// DialControl returns a net.Dialer Control hook that applies the policy to the
// address actually being connected, after DNS resolution. ValidateURI checks a
// resolution that may differ from the one the dialer makes, so a host that
// answers with a public address at validation and a forbidden one at connect
// time (DNS rebinding) is refused only here.
func (p DestinationPolicy) DialControl() func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return &DialBlockedError{Reason: err}
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return &DialBlockedError{Reason: fmt.Errorf("%q is not an address", host)}
		}
		if err := p.validateIP(ip); err != nil {
			return &DialBlockedError{Reason: err}
		}
		return nil
	}
}

func (p DestinationPolicy) allowedByCIDR(ip net.IP) bool {
	return containsIP(p.AllowedCIDRs, ip)
}

func containsIP(networks []*net.IPNet, ip net.IP) bool {
	for _, network := range networks {
		if network != nil && network.Contains(ip) {
			return true
		}
	}
	return false
}

func isMetadataHostname(host string) bool {
	switch host {
	case "metadata.google.internal", "metadata.google", "instance-data.ec2.internal", "metadata.azure.internal":
		return true
	default:
		return false
	}
}

// IsMetadataIP reports whether ip is a well-known cloud metadata endpoint.
func IsMetadataIP(ip net.IP) bool {
	for _, raw := range []string{
		"169.254.169.254", // AWS, Azure, Google Cloud, and OpenStack instance metadata.
		"169.254.170.2",   // AWS ECS task credentials.
		"100.100.100.200", // Alibaba Cloud instance metadata.
		"168.63.129.16",   // Azure host endpoint, reachable from Azure machines only.
		"fd00:ec2::254",   // AWS IPv6 instance metadata.
		"fd20:ce::254",    // Google Cloud IPv6 instance metadata.
	} {
		if ip.Equal(net.ParseIP(raw)) {
			return true
		}
	}
	return false
}
