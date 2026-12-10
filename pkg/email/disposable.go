package email

import (
	_ "embed"
	"strings"
	"sync"
)

// disposableBlocklist is the vendored disposable-email-domains list; see
// disposable/SOURCE for its origin and license.
//
//go:embed disposable/disposable_email_blocklist.conf
var disposableBlocklist string

var disposableDomains = sync.OnceValue(func() map[string]struct{} {
	domains := make(map[string]struct{}, 12000)
	for _, line := range strings.Split(disposableBlocklist, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if line != "" && !strings.HasPrefix(line, "#") {
			domains[line] = struct{}{}
		}
	}
	return domains
})

// IsDisposableAddress reports whether the address's domain, or a parent of it,
// is a known disposable-mail domain. An address without a domain is not.
func IsDisposableAddress(address string) bool {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return false
	}
	domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(address[at+1:])), ".")
	domains := disposableDomains()
	for domain != "" {
		if _, listed := domains[domain]; listed {
			return true
		}
		dot := strings.IndexByte(domain, '.')
		if dot < 0 {
			return false
		}
		domain = domain[dot+1:]
	}
	return false
}
