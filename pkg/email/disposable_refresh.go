package email

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sync/atomic"

	"golang.org/x/net/publicsuffix"
)

const (
	maxDisposableListBytes = 4 << 20
	maxDisposableDomains   = 100_000
)

// disposableSource is one published list with a domain per line. A download
// with fewer than minDomains is truncated or not the list.
type disposableSource struct {
	url        string
	minDomains int
}

var disposableSources = []disposableSource{
	{url: "https://raw.githubusercontent.com/disposable-email-domains/disposable-email-domains/main/disposable_email_blocklist.conf", minDomains: 5000},
	// Lists new domains days earlier, but omits long-lived ones.
	{url: "https://raw.githubusercontent.com/7c/fakefilter/main/txt/data.txt", minDomains: 1000},
}

var domainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// ordinaryMailDomains are mailbox and alias providers real customers use. A
// download that lists one is wrong about it.
var ordinaryMailDomains = parseDisposableDomains(`
gmail.com
googlemail.com
outlook.com
hotmail.com
live.com
msn.com
yahoo.com
ymail.com
icloud.com
me.com
mac.com
privaterelay.appleid.com
aol.com
gmx.com
gmx.de
gmx.net
web.de
mail.com
mail.ru
yandex.com
yandex.ru
qq.com
163.com
126.com
naver.com
zoho.com
comcast.net
fastmail.com
hey.com
proton.me
protonmail.com
pm.me
passmail.net
passmail.com
passinbox.com
tutanota.com
tuta.com
tuta.io
mailbox.org
posteo.de
simplelogin.com
simplelogin.co
simplelogin.io
slmail.me
slmails.com
aleeas.com
addy.io
anonaddy.com
anonaddy.me
mozmail.com
duck.com
`)

// DisposableDomains is the vendored disposable-mail list plus the latest good
// download of each source. The vendored list always applies, so a download can
// add domains but never remove one. The zero value is the vendored list, ready
// for Refresh.
type DisposableDomains struct {
	sources    []disposableSource // nil means disposableSources; tests replace it
	downloaded atomic.Pointer[map[string]map[string]struct{}]
}

// Contains reports whether the address's domain, or a parent of it, is listed.
func (d *DisposableDomains) Contains(address string) bool {
	if IsDisposableAddress(address) {
		return true
	}
	downloaded := d.downloaded.Load()
	if downloaded == nil {
		return false
	}
	domain := addressDomain(address)
	for _, domains := range *downloaded {
		if listsDomain(domains, domain) {
			return true
		}
	}
	return false
}

// Refresh downloads every source. A source that fails keeps its last good
// download, and the returned error names it. Only one Refresh may run at a time.
func (d *DisposableDomains) Refresh(ctx context.Context, client *http.Client) error {
	sources := d.sources
	if sources == nil {
		sources = disposableSources
	}
	next := make(map[string]map[string]struct{}, len(sources))
	if current := d.downloaded.Load(); current != nil {
		for url, domains := range *current {
			next[url] = domains
		}
	}
	var failures []error
	for _, source := range sources {
		domains, err := source.download(ctx, client)
		if err != nil {
			failures = append(failures, fmt.Errorf("disposable mail list %s: %w", source.url, err))
			continue
		}
		next[source.url] = domains
	}
	d.downloaded.Store(&next)
	return errors.Join(failures...)
}

func (source disposableSource) download(ctx context.Context, client *http.Client) (map[string]struct{}, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDisposableListBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxDisposableListBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxDisposableListBytes)
	}
	domains := parseDisposableDomains(string(body))
	for domain := range domains {
		_, ordinary := ordinaryMailDomains[domain]
		// Subdomains match, so a listed public suffix would refuse every
		// domain registered below it.
		suffix, _ := publicsuffix.PublicSuffix(domain)
		if ordinary || suffix == domain || !domainPattern.MatchString(domain) {
			delete(domains, domain)
		}
	}
	if len(domains) < source.minDomains || len(domains) > maxDisposableDomains {
		return nil, fmt.Errorf("%d domains, want %d to %d", len(domains), source.minDomains, maxDisposableDomains)
	}
	return domains, nil
}
