package pullsource

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

// RelayTokenPrefix starts the token of every DTSC URL Foghorn gives one edge to
// pull from another. MistServer lets such a URL's hostname resolve to a private
// address (relay_token_prefix on the pull template), so no pull source may
// contain it.
const RelayTokenPrefix = "fwsrc."

// PrivateSourceNamesHeader approves, with the exact value
// PrivateSourceNamesApproved, the source in the same /source reply: MistServer
// then lets that source's hostname lead to a private address.
const (
	PrivateSourceNamesHeader   = "X-Private-Source-Names"
	PrivateSourceNamesApproved = "1"
)

// Class is the cluster-eligibility category of a pull-source URI.
//
//   - ClassBlocked: always-rejected regardless of cluster policy. Includes
//     any URI with a "$", unsupported schemes, loopback (127.0.0.0/8, ::1), link-local,
//     cloud-metadata addresses, 0.0.0.0/8, 240.0.0.0/4, numeric hosts that
//     are not a complete decimal IPv4 address, .internal,
//     frameworks.network, .localhost, .local, and (for non-tsudp schemes)
//     multicast literals, and RIST URLs with a path, fragment or user part.
//   - ClassPrivate: usable only on a media cluster where PrivateSourceAllowed
//     holds for the stream's tenant. Every other non-public literal (RFC1918,
//     ULA, shared address space, documentation and benchmarking ranges), plus
//     every other source that may open a port on the edge: all tsudp
//     (including wider-scope multicast), SRT that is not a plain caller, and
//     listening RIST.
//   - ClassPublic: usable on any media cluster. Other sources with a public IP
//     literal or a hostname. Hostnames are not resolved here; on the pull
//     template, MistServer lets a source hostname lead to a non-public address
//     only when the /source reply approves it (PrivateSourceNamesHeader).
//
// An IPv4-mapped, NAT64 or 6to4 address has the class of the IPv4 address it
// stands for.
type Class int

const (
	ClassBlocked Class = iota
	ClassPrivate
	ClassPublic
)

func (c Class) String() string {
	switch c {
	case ClassBlocked:
		return "blocked"
	case ClassPrivate:
		return "private"
	case ClassPublic:
		return "public"
	default:
		return "unknown"
	}
}

// Classify analyses a pull-source URI and returns its eligibility class. The
// returned error is non-nil only when Class == ClassBlocked and explains the
// rejection in human-readable form.
func Classify(raw string) (Class, error) {
	// MistServer replaces $variables in a source before it parses it, so the
	// URI judged here would not be the one it opens.
	if strings.Contains(raw, "$") {
		return ClassBlocked, errors.New("source_uri must not contain $")
	}
	parsed, parseErr := url.Parse(strings.TrimSpace(raw))
	if parseErr != nil {
		return ClassBlocked, fmt.Errorf("parse source_uri: %w", parseErr)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme == "" {
		return ClassBlocked, errors.New("source_uri scheme is required")
	}
	if schemeErr := validateSchemePath(scheme, parsed); schemeErr != nil {
		return ClassBlocked, schemeErr
	}
	if scheme == "dtsc" {
		// Undecodable input is refused, because readers differ on what it means.
		decoded, decodeErr := url.QueryUnescape(raw)
		if decodeErr != nil || strings.Contains(raw, RelayTokenPrefix) || strings.Contains(decoded, RelayTokenPrefix) {
			return ClassBlocked, errors.New("source_uri carries a reserved token or cannot be decoded")
		}
	}

	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "" {
		return ClassBlocked, errors.New("source_uri host is required")
	}

	// Always-blocked hostnames. These apply regardless of cluster policy.
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, "frameworks.network") {
		return ClassBlocked, fmt.Errorf("source_uri host %q is operator-internal or unreachable", host)
	}

	// netip.ParseAddr returns an error for hostnames; that is the signal we
	// use to distinguish "literal IP" from "DNS hostname". A hostname is
	// always classified as Public, because it is not resolved here.
	ip, ipErr := netip.ParseAddr(host)
	class := ClassPublic
	if ipErr != nil {
		if endsInNumber(host) {
			return ClassBlocked, fmt.Errorf("source_uri host %q is not a complete decimal IPv4 address", host)
		}
	} else {
		var literalErr error
		if class, literalErr = classifyLiteral(scheme, ip); literalErr != nil {
			return class, literalErr
		}
	}
	opensPort, portErr := opensEdgePort(scheme, strings.TrimSpace(raw), parsed)
	if portErr != nil {
		return ClassBlocked, portErr
	}
	if opensPort {
		return ClassPrivate, nil
	}
	return class, nil
}

// opensEdgePort reports whether the source may open a port on the edge instead
// of only connecting out. It follows MistServer's and librist's parsing where
// that differs from net/url, and reports true when the two could disagree.
func opensEdgePort(scheme, raw string, parsed *url.URL) (bool, error) {
	switch scheme {
	case "tsudp":
		return true, nil
	case "srt":
		return srtMayListen(raw, parsed), nil
	case "rist":
		return ristListens(raw)
	default:
		return false, nil
	}
}

// srtMayListen reports whether an SRT source is anything but a plain caller.
// MistServer splits the query only at "&", decodes names and values, and keeps
// the last of a repeated name. A repeated mode, or one in another case, counts
// as listening unless every value is a caller's. An adapter binds the source to
// a local address. MistServer ends the user part at the first "@" and net/url at
// the last, so with more than one they can read different hosts, and MistServer
// listens when it reads none.
func srtMayListen(raw string, parsed *url.URL) bool {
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

// ristListens reports whether librist would listen. librist ends the URL at the
// first "?", takes the address after the last remaining slash, and listens when
// it starts with "@". It knows neither a path, a fragment nor a user part, so a
// URL with one can name a different address than net/url reads and is refused.
func ristListens(raw string) (bool, error) {
	_, address, _ := strings.Cut(raw, "://")
	address, _, _ = strings.Cut(address, "?")
	address, listens := strings.CutPrefix(address, "@")
	if strings.ContainsAny(address, "/#@") {
		return false, errors.New("rist source_uri must be rist://[@]host:port, optionally followed by ?parameters")
	}
	return listens, nil
}

// blockedRanges are never a pull source: "this network", which reaches the
// host itself, the reserved range with broadcast, and IPv4-compatible IPv6.
var blockedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
}

// publicIPv6 is the only IPv6 range assigned for public unicast.
var publicIPv6 = netip.MustParsePrefix("2000::/3")

// classifyLiteral classifies an IP address. MistServer may connect to an
// approved literal even when it is not public, so a non-public literal that is
// not blocked needs the cluster opt-in.
func classifyLiteral(scheme string, ip netip.Addr) (Class, error) {
	ip = ip.Unmap().WithZone("")
	raw := net.IP(ip.AsSlice())
	if embedded, ok := netip.AddrFromSlice(restream.TranslatedIPv4(raw)); ok {
		return classifyLiteral(scheme, embedded)
	}

	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsUnspecified() || restream.IsMetadataIP(raw) ||
		slices.ContainsFunc(blockedRanges, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		return ClassBlocked, fmt.Errorf("source_uri host %s is in the always-blocked range", ip)
	}

	// Multicast is only meaningful on tsudp; reject on every other scheme.
	if ip.IsMulticast() {
		if scheme != "tsudp" {
			return ClassBlocked, fmt.Errorf("multicast destinations are only supported on tsudp")
		}
		return ClassPrivate, nil
	}

	isPublic := restream.PublicDestinationPolicy().ValidateIP(raw) == nil && (!ip.Is6() || publicIPv6.Contains(ip))
	if !isPublic {
		return ClassPrivate, nil
	}
	return ClassPublic, nil
}

// endsInNumber reports whether the last label of host is a decimal or
// hexadecimal number. Resolvers read such a host as an IPv4 address
// (2130706433, 127.1 and 0x7f000001 are all 127.0.0.1), and no top-level domain
// is numeric.
func endsInNumber(host string) bool {
	label := host[strings.LastIndexByte(host, '.')+1:]
	if hex, ok := strings.CutPrefix(label, "0x"); ok {
		return strings.Trim(hex, "0123456789abcdef") == ""
	}
	return label != "" && strings.Trim(label, "0123456789") == ""
}

// Validate returns nil iff Classify yields a class other than ClassBlocked.
// Convenience for callers that don't need the eligibility class.
func Validate(raw string) error {
	class, err := Classify(raw)
	if class == ClassBlocked {
		if err == nil {
			err = errors.New("source_uri rejected")
		}
		return err
	}
	return nil
}

// IsValid is a bool helper; returns true iff the URI parses to a non-blocked
// class. Useful as a runtime predicate where the rejection reason is not
// needed (e.g. scoring functions). Errcheck N/A: the bool is the contract.
func IsValid(raw string) bool {
	class, _ := Classify(raw) //nolint:errcheck // class encodes the rejection
	return class != ClassBlocked
}

// Redact returns "scheme://host" with credentials stripped. Used for logs and
// telemetry that should not leak in-URI auth.
func Redact(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" {
		return "pull_upstream"
	}
	if parsed.Host == "" {
		return strings.ToLower(parsed.Scheme) + "://"
	}
	return strings.ToLower(parsed.Scheme) + "://" + parsed.Host
}

// ClusterCapability is what one cluster allows one stream's tenant.
// AllowPrivatePullSources is the result of PrivateSourceAllowed for that tenant,
// not the cluster's own flag; CapabilitiesFor builds it from cluster facts.
type ClusterCapability struct {
	ID                      string
	AllowPrivatePullSources bool
}

// EligiblePullClusters returns the candidate subset that can run a pull of
// the given class. ClassBlocked yields the empty set unconditionally;
// ClassPrivate filters to AllowPrivatePullSources=true; ClassPublic returns
// every candidate.
//
// This is the single capability chokepoint. Per-pull-source placement (the
// allowed_cluster_ids list) belongs to FilterPlacementClusters instead.
func EligiblePullClusters(class Class, candidates []ClusterCapability) []ClusterCapability {
	if class == ClassBlocked {
		return nil
	}
	out := make([]ClusterCapability, 0, len(candidates))
	for _, c := range candidates {
		if class == ClassPrivate && !c.AllowPrivatePullSources {
			continue
		}
		out = append(out, c)
	}
	return out
}

// PlacementRejectReason categorises why an allowed_cluster_ids entry could
// not be honored. Callers convert these to context-appropriate errors at
// render/apply/runtime; nobody reconstructs reasons from an empty slice.
type PlacementRejectReason string

const (
	// PlacementRejectEmptyForPrivate is emitted once when class is Private
	// and the allowed list is empty. ClusterID is unset.
	PlacementRejectEmptyForPrivate PlacementRejectReason = "empty_for_private"
	// PlacementRejectUnknownCluster: the ID does not appear in candidates.
	// Either the cluster does not exist or it is not media-capable (edge);
	// callers cannot distinguish without the full cluster list, which is
	// outside this helper's scope.
	PlacementRejectUnknownCluster PlacementRejectReason = "unknown_or_not_media_capable"
	// PlacementRejectMissingPrivateCapability: the ID is known and
	// media-capable, but the cluster does not allow the stream's tenant
	// private sources. Only emitted for class=Private.
	PlacementRejectMissingPrivateCapability PlacementRejectReason = "missing_private_capability"
)

// PlacementReject explains why a cluster cannot host a given pull source.
type PlacementReject struct {
	ClusterID string
	Reason    PlacementRejectReason
}

// FilterPlacementClusters is the single placement chokepoint. It returns:
//
//   - eligible: the candidates that may host this pull source.
//   - rejects: an explicit per-ID reason for every allowed entry that could
//     not be honored, plus a single empty_for_private rejection when class
//     is Private and allowed is empty.
//
// Semantics:
//
//   - class=Blocked  ⇒ empty eligible, no rejects (Classify already failed).
//   - class=Public, allowed empty     ⇒ all candidates pass.
//   - class=Public, allowed non-empty ⇒ intersection (unknown IDs rejected).
//   - class=Private, allowed empty    ⇒ no candidates pass; one reject with
//     PlacementRejectEmptyForPrivate.
//   - class=Private, allowed non-empty ⇒ each ID must (a) exist in
//     candidates and (b) carry AllowPrivatePullSources=true; failures are
//     surfaced as rejects rather than silent drops.
//
// `candidates` is the media-capable (edge) cluster set: any input cluster
// that is not edge-typed must be excluded by the caller before passing it
// in. This keeps "is media-capable" a property of the input slice rather
// than a field on ClusterCapability.
func FilterPlacementClusters(
	class Class,
	allowed []string,
	candidates []ClusterCapability,
) (eligible []ClusterCapability, rejects []PlacementReject) {
	if class == ClassBlocked {
		return nil, nil
	}

	// Public + no pin: behaves like the existing capability gate.
	if len(allowed) == 0 {
		if class == ClassPrivate {
			return nil, []PlacementReject{{Reason: PlacementRejectEmptyForPrivate}}
		}
		return append([]ClusterCapability(nil), candidates...), nil
	}

	byID := make(map[string]ClusterCapability, len(candidates))
	for _, c := range candidates {
		byID[c.ID] = c
	}

	seen := make(map[string]bool, len(allowed))
	for _, id := range allowed {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		entry, ok := byID[id]
		if !ok {
			rejects = append(rejects, PlacementReject{ClusterID: id, Reason: PlacementRejectUnknownCluster})
			continue
		}
		if class == ClassPrivate && !entry.AllowPrivatePullSources {
			rejects = append(rejects, PlacementReject{ClusterID: id, Reason: PlacementRejectMissingPrivateCapability})
			continue
		}
		eligible = append(eligible, entry)
	}
	return eligible, rejects
}

// validateSchemePath enforces the supported MistServer pull-input scheme +
// path-suffix matrix. Centralised here so Classify keeps its host logic
// linear.
func validateSchemePath(scheme string, parsed *url.URL) error {
	switch scheme {
	case "rtsp", "srt", "rist", "dtsc":
		return nil
	case "http-ts", "https-ts", "tsudp":
		return nil
	case "http-hls", "https-hls":
		return nil
	case "http", "https":
		path := strings.ToLower(parsed.Path)
		switch {
		case strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u"):
			return nil
		case strings.HasSuffix(path, ".ts"):
			return nil
		case strings.HasSuffix(path, ".mkv") || strings.HasSuffix(path, ".webm"):
			return nil
		default:
			return errors.New("http(s) pull source must end in .m3u8, .m3u, .ts, .mkv, or .webm")
		}
	default:
		return fmt.Errorf("unsupported pull source scheme %q", scheme)
	}
}
