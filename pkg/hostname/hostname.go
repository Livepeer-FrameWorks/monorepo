// Package hostname gives a host name or mail address one stored and compared
// form. DNS and mail software read many spellings as one name: letter case,
// full-width letters, the ideographic full stops, invisible characters, a
// trailing dot, and the Unicode and punycode forms of an internationalized
// name. Every place that stores or compares a name uses this form, so two
// spellings of one name are never treated as two names.
package hostname

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// ErrInvalid marks a name or address that has no canonical form.
var ErrInvalid = errors.New("invalid name")

// The mapping folds case, width and dots and drops the characters IDNA ignores;
// anything still disallowed is an error. Underscores and hyphens in any
// position stay valid, because real host names use them.
var (
	hostProfile  = idna.New(idna.MapForLookup(), idna.StrictDomainName(false), idna.CheckHyphens(false), idna.BidiRule())
	localProfile = idna.New(idna.MapForLookup(), idna.StrictDomainName(false), idna.CheckHyphens(false))
)

// dots maps the full stops IDNA reads as a label separator to ".".
var dots = strings.NewReplacer("\u3002", ".", "\uff0e", ".", "\uff61", ".")

func ascii(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func parseAddr(host string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	if err != nil {
		return "", false
	}
	return addr.Unmap().WithZone("").String(), true
}

// Normalize returns the lower-case ASCII (punycode) form of a host name without
// a trailing dot, or the plain form of an IP address without brackets or zone.
// It makes no lookup.
func Normalize(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(raw))
	if addr, ok := parseAddr(host); ok {
		return addr, nil
	}
	mapped := !ascii(host)
	if mapped || strings.HasPrefix(host, "xn--") || strings.Contains(host, ".xn--") {
		if !utf8.ValidString(host) {
			return "", fmt.Errorf("%w: host %q is not UTF-8", ErrInvalid, raw)
		}
		converted, err := hostProfile.ToASCII(host)
		if err != nil {
			return "", fmt.Errorf("%w: host %q: %w", ErrInvalid, raw, err)
		}
		// The mapping replaces an unassigned character with U+FFFD without an error.
		if display, displayErr := hostProfile.ToUnicode(converted); displayErr != nil || strings.ContainsRune(display, utf8.RuneError) {
			return "", fmt.Errorf("%w: host %q has an unassigned character", ErrInvalid, raw)
		}
		host = converted
	}
	host = strings.TrimSuffix(host, ".")
	// Full-width digits can spell an address.
	if addr, ok := parseAddr(host); ok && mapped {
		return addr, nil
	}
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return "", fmt.Errorf("%w: host %q has an empty label", ErrInvalid, raw)
	}
	for i := range len(host) {
		c := host[i]
		if c <= ' ' || c == 0x7f || strings.IndexByte(`/\:@?#[]<>"`, c) >= 0 || (mapped && !hostByte(c)) {
			return "", fmt.Errorf("%w: host %q contains %q", ErrInvalid, raw, c)
		}
	}
	return host, nil
}

func hostByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
}

// Comparable returns the form a host is compared in: Normalize's, or for a name
// that has none, its labels each in the closest form, so that a parent domain
// still matches. A caller that enforces a rule must also refuse a name for
// which Normalize fails.
func Comparable(raw string) string {
	if host, err := Normalize(raw); err == nil {
		return host
	}
	labels := strings.Split(strings.Trim(dots.Replace(strings.ToLower(strings.TrimSpace(raw))), "."), ".")
	for i, label := range labels {
		if normalized, err := Normalize(label); err == nil {
			labels[i] = normalized
		}
	}
	return strings.Join(labels, ".")
}

// IsASCII reports whether raw has only ASCII characters. Resolvers look such a
// name up as it is written, so it has no second reading.
func IsASCII(raw string) bool { return ascii(raw) }

// NormalizeAddress returns the stored form of a mail address: the domain as
// Normalize gives it and the local part lower-cased. A local part with other
// than ASCII characters goes through the same mapping, so invisible and
// full-width characters do not make a second address of one mailbox.
func NormalizeAddress(raw string) (string, error) {
	address := strings.TrimSpace(raw)
	at := strings.LastIndexByte(address, '@')
	if at <= 0 || at == len(address)-1 {
		return "", fmt.Errorf("%w: address has no local part or domain", ErrInvalid)
	}
	local, err := normalizeLocalPart(address[:at])
	if err != nil {
		return "", err
	}
	domain := address[at+1:]
	normalized, err := Normalize(domain)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(domain, "[") {
		// An address literal keeps its brackets: without them it is a host name.
		normalized = "[" + normalized + "]"
	}
	return local + "@" + normalized, nil
}

func normalizeLocalPart(raw string) (string, error) {
	local := strings.ToLower(raw)
	mapped := !ascii(local)
	if mapped {
		if !utf8.ValidString(local) {
			return "", fmt.Errorf("%w: local part is not UTF-8", ErrInvalid)
		}
		var err error
		if local, err = localProfile.ToUnicode(local); err != nil {
			return "", fmt.Errorf("%w: local part: %w", ErrInvalid, err)
		}
	}
	if local == "" || strings.ContainsRune(local, utf8.RuneError) {
		return "", fmt.Errorf("%w: local part", ErrInvalid)
	}
	for i := range len(local) {
		c := local[i]
		if c < ' ' || c == 0x7f || (mapped && strings.IndexByte(` "(),:;<>@[\]`, c) >= 0) {
			return "", fmt.Errorf("%w: local part contains %q", ErrInvalid, c)
		}
	}
	return local, nil
}

// AddressSpellings returns the forms an address may have been stored in before
// addresses were normalized, for finding that account: as typed, normalized,
// and with the domain in Unicode. The typed form comes first, so an account
// stored in another spelling is found by the spelling it was created with. An
// address that has no canonical form is looked up only as typed.
func AddressSpellings(raw string) []string {
	typed := strings.ToLower(strings.TrimSpace(raw))
	if typed == "" {
		return nil
	}
	out := []string{typed}
	normalized, err := NormalizeAddress(raw)
	if err != nil {
		return out
	}
	out = appendNew(out, normalized)
	at := strings.LastIndexByte(normalized, '@')
	return appendNew(out, normalized[:at+1]+displayName(normalized[at+1:]))
}

// AddressVariants adds to AddressSpellings the domain written with each of the
// ideographic full stops, for refusing a second account for one mailbox.
func AddressVariants(raw string) []string {
	out := AddressSpellings(raw)
	normalized, err := NormalizeAddress(raw)
	if err != nil {
		return out
	}
	at := strings.LastIndexByte(normalized, '@')
	local, domain := normalized[:at+1], normalized[at+1:]
	for _, name := range []string{domain, displayName(domain)} {
		for _, dot := range []string{"\u3002", "\uff0e", "\uff61"} {
			out = appendNew(out, local+strings.ReplaceAll(name, ".", dot))
		}
	}
	return out
}

func displayName(host string) string {
	display, err := hostProfile.ToUnicode(host)
	if err != nil {
		return host
	}
	return display
}

func appendNew(list []string, value string) []string {
	for _, existing := range list {
		if existing == value {
			return list
		}
	}
	return append(list, value)
}

// NormalizeURI returns raw with a host that has other than ASCII characters
// replaced by its ASCII form, so that the host checked is the host connected
// to. Every other byte is kept, because a path can hold a stream key. A URI
// without such a host, or that does not parse, is returned unchanged. Errors
// never quote the URI.
func NormalizeURI(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || ascii(parsed.Hostname()) {
		return raw, nil //nolint:nilerr // the caller's own validation reports a malformed URI
	}
	host, err := Normalize(parsed.Hostname())
	if err != nil {
		return "", err
	}
	start := strings.Index(raw, "//") + 2
	end := len(raw)
	if i := strings.IndexAny(raw[start:], "/?#"); i >= 0 {
		end = start + i
	}
	if at := strings.LastIndexByte(raw[start:end], '@'); at >= 0 {
		start += at + 1
	}
	if port := parsed.Port(); port != "" {
		host += ":" + port
	}
	return raw[:start] + host + raw[end:], nil
}
