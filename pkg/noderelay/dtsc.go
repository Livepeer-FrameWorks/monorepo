package noderelay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

var (
	// ErrRefused marks a URL that breaks the URL rules, or that does not lead
	// to an address the connection may use. Its text never contains the URL.
	ErrRefused = errors.New("relay destination refused")
	// ErrUnavailable marks a host name whose addresses are not known. Callers
	// may retry. Its text never contains the host name.
	ErrUnavailable = errors.New("relay destination address unavailable")
)

const (
	dtscScheme      = "dtsc://"
	dtscDefaultPort = "4200"
	dtscTokenQuery  = "token="
	maxURLLength    = 2048
)

// DTSCOptions says which addresses a DTSC source may use. The zero value
// allows public addresses only.
type DTSCOptions struct {
	// PrivateAllowed is the result of PrivateAddressesAllowed for the two
	// nodes' clusters. A host name then stays a name, because it may only
	// resolve in the network of the node that connects.
	PrivateAllowed bool
	// Literal replaces a host name with a checked address even when private
	// addresses are allowed. Without PrivateAllowed that always happens.
	Literal bool
}

// DTSC prepares the DTSC source URLs that nodes pull from each other. It
// caches host name lookups, so callers share one. The zero value resolves no
// host names.
type DTSC struct {
	hosts           *hostCache
	public, private restream.DestinationPolicy
}

// NewDTSC returns a DTSC that uses the system resolver.
func NewDTSC() *DTSC {
	resolver := &net.Resolver{}
	return NewDTSCWithLookup(func(ctx context.Context, host string) ([]netip.Addr, error) {
		return resolver.LookupNetIP(ctx, "ip", host)
	})
}

// NewDTSCWithLookup returns a DTSC that looks up host names with lookup. The
// addresses that it returns are checked like those of any other answer.
func NewDTSCWithLookup(lookup func(ctx context.Context, host string) ([]netip.Addr, error)) *DTSC {
	return newDTSC(lookup, time.Now)
}

func newDTSC(lookup lookupFunc, now func() time.Time) *DTSC {
	return &DTSC{hosts: newHostCache(lookup, now), public: publicPolicy(), private: privatePolicy()}
}

// SourceURL returns the URL to give MistServer for a DTSC source at raw, with
// its path and token unchanged. It must be the last step before the URL is
// sent, so that nothing changes the host that was checked. Unless private
// addresses are allowed, the host is a public IP address. MistServer connects
// to that address without a DNS lookup, so a later DNS change has no effect.
//
// The error is ErrRefused or ErrUnavailable, and the latter also wraps ctx's
// error when the caller gave up. Waiting for DNS takes at most half a second.
func (d *DTSC) SourceURL(ctx context.Context, raw string, options DTSCOptions) (string, error) {
	source, ok := parseDTSC(raw)
	if !ok {
		return "", fmt.Errorf("%w: unsupported DTSC URL", ErrRefused)
	}
	policy := d.public
	if options.PrivateAllowed {
		policy = d.private
	}
	if source.address.IsValid() {
		if d.hosts == nil || !addressAllowed(policy, source.address) {
			return "", fmt.Errorf("%w: address not allowed", ErrRefused)
		}
		return source.withAddress(source.address), nil
	}
	if d.hosts == nil {
		return "", ErrUnavailable
	}
	if policy.ValidateHost(source.name) != nil {
		return "", fmt.Errorf("%w: host name not allowed", ErrRefused)
	}
	if options.PrivateAllowed && !options.Literal {
		return raw, nil
	}
	addresses, turn, err := d.hosts.addresses(ctx, source.name)
	if err != nil {
		return "", err
	}
	// Cached answers are checked on every use. One answer can serve both policies.
	address, ok := chooseAddress(addresses, turn, policy)
	if !ok {
		return "", fmt.Errorf("%w: host name leads to no allowed address", ErrRefused)
	}
	return source.withAddress(address), nil
}

// chooseAddress rotates through the allowed IPv4 addresses, or through the
// allowed IPv6 addresses if there are no IPv4 ones.
func chooseAddress(addresses []netip.Addr, turn uint64, policy restream.DestinationPolicy) (netip.Addr, bool) {
	var v4, v6 []netip.Addr
	for _, address := range addresses {
		switch {
		case !addressAllowed(policy, address):
		case address.Is4():
			v4 = append(v4, address)
		default:
			v6 = append(v6, address)
		}
	}
	if len(v4) == 0 {
		v4 = v6
	}
	if len(v4) == 0 {
		return netip.Addr{}, false
	}
	return v4[turn%uint64(len(v4))], true
}

// dtscURL is a DTSC URL that Go and MistServer read the same way. Its host is
// either an address or a lowercase name, and tail is the path and token exactly
// as given.
type dtscURL struct {
	address netip.Addr
	name    string
	port    string
	tail    string
}

func (u dtscURL) withAddress(address netip.Addr) string {
	return dtscScheme + net.JoinHostPort(address.String(), u.port) + u.tail
}

// parseDTSC accepts only plain URLs. MistServer replaces $variables before it
// parses a source, ends the host at the first '/', '?' or '#', drops everything
// up to an '@', reads a host of only digits as a port and does not decode the
// host. Other parsers differ on each of those, so none of them is accepted.
// Escapes are refused in the whole URL, which leaves nothing to decode.
func parseDTSC(raw string) (dtscURL, bool) {
	rest, ok := strings.CutPrefix(raw, dtscScheme)
	if !ok || len(raw) > maxURLLength {
		return dtscURL{}, false
	}
	authority, tail := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		authority, tail = rest[:i], rest[i:]
	}
	host, port, bracketed, ok := splitAuthority(authority)
	if !ok || !validTail(tail) {
		return dtscURL{}, false
	}
	parsed := dtscURL{port: port, tail: tail}
	address, err := netip.ParseAddr(host)
	switch {
	case err == nil:
		if address.Is6() != bracketed || address.Zone() != "" {
			return dtscURL{}, false
		}
		parsed.address = address.Unmap()
	case bracketed || !validHostName(host):
		return dtscURL{}, false
	default:
		parsed.name = strings.ToLower(host)
	}
	return parsed, true
}

func splitAuthority(authority string) (host, port string, bracketed, ok bool) {
	var hasPort bool
	if inner, found := strings.CutPrefix(authority, "["); found {
		var after string
		if host, after, found = strings.Cut(inner, "]"); !found {
			return "", "", false, false
		}
		bracketed = true
		if port, hasPort = strings.CutPrefix(after, ":"); !hasPort && after != "" {
			return "", "", false, false
		}
	} else {
		host, port, hasPort = strings.Cut(authority, ":")
	}
	if !hasPort {
		return host, dtscDefaultPort, bracketed, host != ""
	}
	number, err := strconv.ParseUint(port, 10, 16)
	return host, port, bracketed, host != "" && err == nil && number > 0 && strconv.FormatUint(number, 10) == port
}

func validTail(tail string) bool {
	path, query, hasQuery := strings.Cut(tail, "?")
	if hasQuery {
		token, found := strings.CutPrefix(query, dtscTokenQuery)
		if !found || token == "" || !onlyPlain(token, "-._~") || path == "" {
			return false
		}
	}
	if path == "" || path == "/" {
		return true
	}
	for segment := range strings.SplitSeq(path[1:], "/") {
		if segment == "" || segment == "." || segment == ".." || !onlyPlain(segment, "-._~+") {
			return false
		}
	}
	return true
}

func validHostName(host string) bool {
	if len(host) > 253 {
		return false
	}
	labels := strings.Split(strings.ToLower(host), ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' || !onlyPlain(label, "-_") {
			return false
		}
	}
	last := labels[len(labels)-1]
	return last != "localhost" && !numericLabel(last)
}

// numericLabel reports whether resolvers may read a host that ends in this
// label as an IPv4 address, in decimal, octal or hexadecimal.
func numericLabel(label string) bool {
	if digits, isHex := strings.CutPrefix(label, "0x"); isHex {
		return strings.Trim(digits, "0123456789abcdef") == ""
	}
	return strings.Trim(label, "0123456789") == ""
}

// onlyPlain reports whether s has only ASCII letters, digits and the given
// characters.
func onlyPlain(s, others string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && strings.IndexByte(others, c) < 0 {
			return false
		}
	}
	return true
}
