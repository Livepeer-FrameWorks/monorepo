package email

import (
	"context"
	"net"
	"strings"
	"time"
)

const disposableMXTimeout = 2 * time.Second

// disposableMailServers are mail servers that serve only disposable-mail
// domains, so a domain minted today is recognized before any list has it.
// A provider that also hosts ordinary customers, such as Cloudflare Email
// Routing or ImprovMX, must never be added.
var disposableMailServers = map[string]struct{}{
	"email-fake.com":        {},
	"emailfake.com":         {},
	"generator.email":       {},
	"mail.mailinator.com":   {},
	"mail.wabblywabble.com": {},
	"mail.wallywatts.com":   {},
	"mail2.mailinator.com":  {},
	"mx.maildrop.cc":        {},
	"smtp.yopmail.com":      {},
	"tempm.com":             {},
}

// MXLookup is net.Resolver.LookupMX.
type MXLookup func(ctx context.Context, name string) ([]*net.MX, error)

// UsesDisposableMailServer reports whether mail for the address's domain is
// delivered to a known disposable-mail server. A failed or slow lookup reports
// false: DNS trouble must not refuse a customer.
func UsesDisposableMailServer(ctx context.Context, lookup MXLookup, address string) bool {
	domain := addressDomain(address)
	if domain == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, disposableMXTimeout)
	defer cancel()
	// The trailing dot keeps the resolver's search domains out of the lookup.
	// LookupMX can return valid records together with an error for others.
	records, _ := lookup(ctx, domain+".") //nolint:errcheck // see the function comment
	for _, record := range records {
		if _, listed := disposableMailServers[strings.TrimSuffix(strings.ToLower(record.Host), ".")]; listed {
			return true
		}
	}
	return false
}
