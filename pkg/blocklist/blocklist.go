// Package blocklist defines the platform blocklist entry types, the canonical
// form each value is stored in, and the matching rules every enforcement
// point shares. Commodore owns the entries; Foghorn and Commodore match with
// the same functions so an entry means the same thing wherever it is checked.
package blocklist

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
)

// Type is a blocklist entry type.
type Type string

const (
	// PublisherCIDR refuses ingest from an address or network at Foghorn's
	// publish admission.
	PublisherCIDR Type = "publisher_cidr"
	// SignupCIDR refuses account creation from an address or network.
	SignupCIDR Type = "signup_cidr"
	// EmailDomain refuses sign-up with any address at the domain or a subdomain.
	EmailDomain Type = "email_domain"
	// Email refuses sign-up with an address that delivers to the same mailbox,
	// compared by Commodore's canonical_email.
	Email Type = "email"
	// WalletAddress refuses sign-up, sign-in, wallet linking and API tokens
	// of a user holding the wallet.
	WalletAddress Type = "wallet_address"
	// CardFingerprint is a Stripe card fingerprint. Purser asks Commodore
	// whether a card is blocked.
	CardFingerprint Type = "card_fingerprint"
	// TargetHost refuses push targets and pull sources whose host is the value
	// or a subdomain of it.
	TargetHost Type = "target_host"
	// ReferrerHost refuses playback to a viewer whose Referer or Origin host
	// is the value or a subdomain of it.
	ReferrerHost Type = "referrer_host"
)

// Types lists every entry type in display order.
var Types = []Type{PublisherCIDR, SignupCIDR, EmailDomain, Email, WalletAddress, CardFingerprint, TargetHost, ReferrerHost}

// ParseType returns the entry type named by s.
func ParseType(s string) (Type, error) {
	t := Type(strings.ToLower(strings.TrimSpace(s)))
	for _, known := range Types {
		if t == known {
			return t, nil
		}
	}
	return "", fmt.Errorf("unknown blocklist type %q", s)
}

// Normalize returns the canonical stored form of value for entry type t.
// Email values are only trimmed and lowercased here; Commodore stores them
// through canonical_email so that +tags and Gmail dots fold to one mailbox.
func Normalize(t Type, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("value is required")
	}
	switch t {
	case PublisherCIDR, SignupCIDR:
		prefix, err := ParsePrefix(value)
		if err != nil {
			return "", err
		}
		return prefix.String(), nil
	case EmailDomain, TargetHost, ReferrerHost:
		host, err := normalizeHost(value)
		if err != nil {
			return "", err
		}
		return host, nil
	case Email:
		value = strings.ToLower(value)
		at := strings.LastIndex(value, "@")
		if at <= 0 || at == len(value)-1 {
			return "", fmt.Errorf("email %q has no local part or domain", value)
		}
		return value, nil
	case WalletAddress:
		normalized, err := auth.NormalizeEthAddress(value)
		if err != nil {
			return "", fmt.Errorf("wallet address: %w", err)
		}
		return normalized, nil
	case CardFingerprint:
		if strings.ContainsAny(value, " \t\r\n") || len(value) > 64 {
			return "", fmt.Errorf("card fingerprint %q is not a Stripe fingerprint", value)
		}
		return value, nil
	default:
		return "", fmt.Errorf("unknown blocklist type %q", t)
	}
}

// ParsePrefix parses a CIDR or a single IPv4/IPv6 address into a masked
// prefix. A single address is a /32 or /128; an IPv4-mapped IPv6 address is
// its IPv4 form.
func ParsePrefix(value string) (netip.Prefix, error) {
	value = strings.TrimSpace(value)
	if strings.Contains(value, "/") {
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid CIDR %q: %w", value, err)
		}
		addr := prefix.Addr()
		bits := prefix.Bits()
		if addr.Is4In6() && bits >= 96 {
			addr, bits = addr.Unmap(), bits-96
		}
		return netip.PrefixFrom(addr, bits).Masked(), nil
	}
	addr, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid IP address %q: %w", value, err)
	}
	addr = addr.Unmap().WithZone("")
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

func normalizeHost(value string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(value))
	host = strings.TrimPrefix(host, "*.")
	host = strings.Trim(host, ".")
	if host == "" || strings.ContainsAny(host, "/:@ \t?#") {
		if addr, err := netip.ParseAddr(strings.Trim(value, "[]")); err == nil {
			return addr.Unmap().String(), nil
		}
		return "", fmt.Errorf("invalid host %q", value)
	}
	return host, nil
}

// HostMatches reports whether host is entry or a subdomain of entry. Both are
// compared case-insensitively without a trailing dot; an IP literal matches
// only itself.
func HostMatches(entry, host string) bool {
	entry = strings.Trim(strings.ToLower(strings.TrimSpace(entry)), ".")
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		host = addr.Unmap().String()
	}
	if entry == "" || host == "" {
		return false
	}
	return host == entry || strings.HasSuffix(host, "."+entry)
}

// EmailDomainMatches reports whether address is at domain or a subdomain.
func EmailDomainMatches(domain, address string) bool {
	at := strings.LastIndex(address, "@")
	if at < 0 {
		return false
	}
	return HostMatches(domain, address[at+1:])
}

// DomainSuffixes returns host and each parent domain, most specific first:
// "a.b.example.com" gives a.b.example.com, b.example.com, example.com, com.
func DomainSuffixes(host string) []string {
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return nil
	}
	out := []string{host}
	for {
		dot := strings.IndexByte(host, '.')
		if dot < 0 {
			return out
		}
		host = host[dot+1:]
		out = append(out, host)
	}
}

// URIHost returns the host of a push target or pull source URI, or "" when
// the URI names none (a file path or an exec source).
func URIHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return strings.ToLower(parsed.Hostname())
}

// AddressInPrefixes reports whether address lies in any of prefixes and
// returns the first match. An unparsable address matches nothing.
func AddressInPrefixes(prefixes []netip.Prefix, address string) (netip.Prefix, bool) {
	addr, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(address), "[]"))
	if err != nil {
		return netip.Prefix{}, false
	}
	addr = addr.Unmap().WithZone("")
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return prefix, true
		}
	}
	return netip.Prefix{}, false
}
