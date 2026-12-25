package logic

import (
	"context"
	"errors"
	"strings"
	"testing"

	"frameworks/api_dns/internal/store"

	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// The customer reads last_error of an alias and of a custom domain. The order's
// own error can name the CA account, its endpoints and other domains of the
// bundle, so it is only for the log.
func TestCertificateOrderFailureIsLoggedNotStored(t *testing.T) {
	const generic = "the certificate could not be issued and the order will be retried"
	for _, tc := range []struct{ name, detail, want string }{
		{"rejected", "acme: error: 403 :: POST :: https://ca.internal/acct/42 :: urn:ietf:params:acme:error:unauthorized", generic},
		{"CAA record", "acme: error: 403 :: urn:ietf:params:acme:error:caa :: CAA record for media.example.com prevents issuance, url: https://ca.internal/acct/42", "a CAA record of the domain does not allow the certificate to be issued"},
	} {
		check := func(t *testing.T, stored string, hook *logrustest.Hook) {
			t.Helper()
			require.Equal(t, tc.want, stored)
			logged := false
			for _, entry := range hook.AllEntries() {
				line, err := entry.String()
				logged = logged || (err == nil && strings.Contains(line, "ca.internal/acct/42") && entry.Data["tenant_id"] != nil)
			}
			require.True(t, logged, "the order's error was not logged with its tenant")
		}
		t.Run(tc.name+"/custom domain", func(t *testing.T) {
			h := newCustomDomainHarness(t, "cert_issued", store.TenantCustomDomain{Domain: "media.example.com", Status: "verified"})
			logger, hook := logrustest.NewNullLogger()
			h.manager.SetLogger(logger)
			h.acme.obtainErr = errors.New(tc.detail)
			require.Error(t, h.manager.IssueCustomDomainCertificate(context.Background(), *h.row("media.example.com"), customDomainTestRoot, customDomainTestEmail))
			check(t, h.row("media.example.com").LastError.String, hook)
		})
		t.Run(tc.name+"/alias", func(t *testing.T) {
			h := newCustomDomainHarness(t, "cert_issuing")
			logger, hook := logrustest.NewNullLogger()
			h.manager.SetLogger(logger)
			h.acme.obtainErr = errors.New(tc.detail)
			h.store.pendingAliases = []store.TenantAlias{*h.alias}
			_, err := h.manager.ProcessPendingTenantAliases(context.Background(), customDomainTestRoot, customDomainTestEmail)
			require.NoError(t, err)
			check(t, h.store.aliasError, hook)
		})
	}
}
