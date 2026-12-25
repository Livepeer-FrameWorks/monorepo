package logic

import (
	"context"
	"net"
	"strings"
	"testing"

	"frameworks/api_dns/internal/store"

	logrustest "github.com/sirupsen/logrus/hooks/test"
)

// The customer reads last_error. The resolver a failed lookup names is only
// for the log.
func TestCustomDomainLookupFailureNamesNoResolver(t *testing.T) {
	const resolver = "10.0.0.53:53"
	notFound := &net.DNSError{Err: "no such host", Server: resolver, IsNotFound: true}
	timeout := &net.DNSError{Err: "read udp 10.0.0.9:41000->10.0.0.53:53: i/o timeout", Server: resolver, IsTimeout: true}
	for _, tc := range []struct {
		name, failing string
		failure       error
		want          string
	}{
		{"no traffic record", "video.customer.example", notFound, "traffic CNAME: no record found for video.customer.example"},
		{"traffic lookup unanswered", "video.customer.example", timeout, "traffic CNAME: the lookup of video.customer.example failed and will be retried"},
		{"no challenge record", "_acme-challenge.video.customer.example", notFound, "acme-challenge CNAME: no record found for _acme-challenge.video.customer.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := store.TenantCustomDomain{TenantID: "t1", Domain: "video.customer.example", AcmeDNSSubdomain: "slug", Status: "pending_verification"}
			fake := &fakeStore{customDomains: map[string]*store.TenantCustomDomain{row.Domain: &row}}
			m := NewCertManager(fake)
			logger, hook := logrustest.NewNullLogger()
			m.SetLogger(logger)
			m.lookupCNAME = func(_ context.Context, host string) (string, error) {
				if host == tc.failing {
					return "", tc.failure
				}
				return "acme.cdn.frameworks.example.", nil
			}
			if err := m.VerifyCustomDomain(context.Background(), row, "acme", "frameworks.example"); err == nil {
				t.Fatal("a failed lookup must not verify the domain")
			}
			if got := fake.customDomains["video.customer.example"].LastError.String; got != tc.want {
				t.Errorf("last_error = %q, want %q", got, tc.want)
			}
			logged := false
			for _, entry := range hook.AllEntries() {
				line, err := entry.String()
				logged = logged || (err == nil && strings.Contains(line, resolver))
			}
			if !logged {
				t.Error("the resolver's answer was not logged")
			}
		})
	}
}
