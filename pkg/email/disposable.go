package email

import (
	_ "embed"
	"strings"
	"sync"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/hostname"
)

// disposableBlocklist is the vendored disposable-email-domains list; see
// disposable/SOURCE for its origin and license.
//
//go:embed disposable/disposable_email_blocklist.conf
var disposableBlocklist string

var vendoredDisposableDomains = sync.OnceValue(func() map[string]struct{} {
	return parseDisposableDomains(disposableBlocklist)
})

func parseDisposableDomains(list string) map[string]struct{} {
	domains := make(map[string]struct{}, 12000)
	for line := range strings.Lines(list) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			domains[hostname.Comparable(line)] = struct{}{}
		}
	}
	return domains
}

// addressDomain returns the domain of an address in the form of
// hostname.Comparable, or "".
func addressDomain(address string) string {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return ""
	}
	return hostname.Comparable(address[at+1:])
}

func listsDomain(domains map[string]struct{}, domain string) bool {
	for domain != "" {
		if _, listed := domains[domain]; listed {
			return true
		}
		_, parent, found := strings.Cut(domain, ".")
		if !found {
			return false
		}
		domain = parent
	}
	return false
}

// IsDisposableAddress reports whether the address's domain, or a parent of it,
// is on the vendored disposable-mail list. An address without a domain is not.
// DisposableDomains adds the domains published since that copy.
func IsDisposableAddress(address string) bool {
	return listsDomain(vendoredDisposableDomains(), addressDomain(address))
}
