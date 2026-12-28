package logic

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_dns/internal/provider/bunny"
	"frameworks/api_dns/internal/store"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/go-acme/lego/v4/certcrypto"
)

type fakeTenantNames struct {
	accounts []store.ACMEAccount
	alias    *store.TenantAlias
	labels   []string
	domains  []store.TenantCustomDomain
}

func (f *fakeTenantNames) ListTenantACMEAccounts(context.Context, string) ([]store.ACMEAccount, error) {
	return slices.Clone(f.accounts), nil
}

func (f *fakeTenantNames) CountTenantACMEAccounts(context.Context, string) (int64, error) {
	return int64(len(f.accounts)), nil
}

func (f *fakeTenantNames) DeleteTenantACMEAccount(_ context.Context, _, id string) error {
	f.accounts = slices.DeleteFunc(f.accounts, func(a store.ACMEAccount) bool { return a.ID == id })
	return nil
}

func (f *fakeTenantNames) GetTenantAlias(context.Context, string) (*store.TenantAlias, error) {
	if f.alias == nil {
		return nil, store.ErrNotFound
	}
	return f.alias, nil
}

func (f *fakeTenantNames) SetTenantAliasStatus(_ context.Context, _, _ string, _ int64, status, _ string) (bool, error) {
	f.alias.Status = status
	return true, nil
}

func (f *fakeTenantNames) ListTenantAliasRetirementLabels(context.Context, string) ([]string, error) {
	return f.labels, nil
}

func (f *fakeTenantNames) ListTenantCustomDomains(context.Context, string) ([]store.TenantCustomDomain, error) {
	return slices.Clone(f.domains), nil
}

func (f *fakeTenantNames) SetTenantCustomDomainStatus(_ context.Context, _, domain, _, status, _ string) (bool, error) {
	for i := range f.domains {
		if f.domains[i].Domain == domain {
			f.domains[i].Status = status
		}
	}
	return true, nil
}

func newNameEraser(t *testing.T) (*TenantNameEraser, *fakeTenantNames, *acmeTestServer) {
	t.Helper()
	server := newACMETestServer(t)
	key, err := certcrypto.GeneratePrivateKey(certcrypto.EC256)
	if err != nil {
		t.Fatal(err)
	}
	manager := NewCertManager(newInventoryStore())
	manager.acmeHTTPClient = server.client
	manager.SetIssuanceSettings(func() IssuanceSettings {
		return IssuanceSettings{GoogleTrustDirectoryURL: server.url + "/directory"}
	})
	names := &fakeTenantNames{accounts: []store.ACMEAccount{{
		ID: "account", CA: "google-trust", Registration: `{"uri":"` + server.url + `/account/1"}`, PrivateKeyPEM: string(certcrypto.PEMEncode(key)),
	}}}
	return &TenantNameEraser{Certs: manager, Names: names, RootDomain: "example.com"}, names, server
}

func TestEraseCertificateAccountsDeactivatesThem(t *testing.T) {
	eraser, names, server := newNameEraser(t)
	recorded := slices.Clone(names.accounts)
	got, err := eraser.EraseCertificateAccounts(t.Context(), erasureserver.OutsideRequest{TenantID: "tenant"})
	if err != nil || got.Deleted != 1 || len(got.Waiting) != 0 || len(got.Kept) != 1 || !server.deactivated || len(names.accounts) != 0 {
		t.Fatalf("result = %+v, %v; deactivated %v, left %v", got, err, server.deactivated, names.accounts)
	}
	// The process stopped after the authority had answered.
	names.accounts = recorded
	if got, err = eraser.EraseCertificateAccounts(t.Context(), erasureserver.OutsideRequest{TenantID: "tenant"}); err != nil || len(names.accounts) != 0 {
		t.Fatalf("repeat = %+v, %v", got, err)
	}
	if got, err = eraser.EraseCertificateAccounts(t.Context(), erasureserver.OutsideRequest{TenantID: "tenant"}); err != nil || got.Deleted != 0 {
		t.Fatalf("no account = %+v, %v", got, err)
	}
}

func TestEraseCertificateAccountsKeepsTheKeyUntilTheAuthorityAnswered(t *testing.T) {
	for name, spoil := range map[string]func(*TenantNameEraser, *acmeTestServer){
		"rate limit":   func(_ *TenantNameEraser, s *acmeTestServer) { s.accountStatus = http.StatusTooManyRequests },
		"server error": func(_ *TenantNameEraser, s *acmeTestServer) { s.accountStatus = http.StatusInternalServerError },
		"timeout": func(e *TenantNameEraser, s *acmeTestServer) {
			e.Certs.acmeHTTPClient = &http.Client{Transport: s.client.Transport, Timeout: time.Nanosecond}
		},
	} {
		t.Run(name, func(t *testing.T) {
			eraser, names, server := newNameEraser(t)
			spoil(eraser, server)
			if _, err := eraser.EraseCertificateAccounts(t.Context(), erasureserver.OutsideRequest{TenantID: "tenant"}); err == nil || len(names.accounts) != 1 || server.deactivated {
				t.Fatalf("err = %v, accounts = %d", err, len(names.accounts))
			}
		})
	}
}

type fakeRecordSets struct {
	cleared []string
	err     error
}

func (f *fakeRecordSets) FindZone(_ context.Context, domain string) (*bunny.Zone, bool, error) {
	return &bunny.Zone{ID: 7, Domain: domain}, domain == "acme-dns.example.com", nil
}

func (f *fakeRecordSets) ReconcileRecordSet(_ context.Context, _ int64, name string, recordType int, desired []bunny.Record) error {
	if f.err != nil {
		return f.err
	}
	if recordType == bunny.RecordTypeTXT && len(desired) == 0 {
		f.cleared = append(f.cleared, name)
	}
	return nil
}

func TestEraseDNSNamesWaitsUntilNoNameIsLeft(t *testing.T) {
	eraser, names, _ := newNameEraser(t)
	records := &fakeRecordSets{}
	woken := 0
	eraser.Records, eraser.Wake = records, func(string) { woken++ }
	names.alias = &store.TenantAlias{Subdomain: "acme", Status: "cert_issued"}
	names.labels = []string{"oldlabel"}
	names.domains = []store.TenantCustomDomain{{Domain: "video.example.org", Status: "cert_issued", AcmeDNSSubdomain: "slug"}}
	call := func() erasureserver.OutsideResult {
		t.Helper()
		got, err := eraser.EraseDNSNames(t.Context(), erasureserver.OutsideRequest{TenantID: "tenant"})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := call(); len(got.Waiting) != 1 || names.alias.Status != "cert_issued" || names.domains[0].Status != "cert_issued" {
		t.Fatalf("names were withdrawn before the certificate accounts ended: %+v", got)
	}
	names.accounts = nil
	got := call()
	if len(got.Waiting) != 3 || names.alias.Status != "tearing_down" || names.domains[0].Status != "tearing_down" || woken != 1 || !slices.Equal(records.cleared, []string{"slug"}) {
		t.Fatalf("result = %+v, alias %+v, domains %+v, cleared %v", got, names.alias, names.domains, records.cleared)
	}
	if text := strings.Join(got.Waiting, " "); strings.Contains(text, "acme") || strings.Contains(text, "example.org") || strings.Contains(text, "oldlabel") {
		t.Fatalf("the reasons name the customer: %s", text)
	}
	names.alias, names.labels, names.domains = nil, nil, nil
	if got = call(); len(got.Waiting) != 0 || got.NotApplicable {
		t.Fatalf("result = %+v, want done", got)
	}
}

func TestEraseDNSNamesDoesNotForgetAChallengeItCouldNotClear(t *testing.T) {
	eraser, names, _ := newNameEraser(t)
	names.accounts = nil
	names.domains = []store.TenantCustomDomain{{Domain: "video.example.org", Status: "cert_issued", AcmeDNSSubdomain: "slug"}}
	eraser.Records = &fakeRecordSets{err: errors.New("bunny API request failed: status=429")}
	if _, err := eraser.EraseDNSNames(t.Context(), erasureserver.OutsideRequest{TenantID: "tenant"}); err == nil || names.domains[0].Status != "cert_issued" {
		t.Fatalf("err = %v, status = %s", err, names.domains[0].Status)
	}
}

func TestEraseDNSNamesWithoutAProviderIsNotApplicable(t *testing.T) {
	eraser, names, _ := newNameEraser(t)
	names.accounts = nil
	if got, err := eraser.EraseDNSNames(t.Context(), erasureserver.OutsideRequest{TenantID: "tenant"}); err != nil || !got.NotApplicable || len(got.Waiting) != 0 {
		t.Fatalf("result = %+v, %v", got, err)
	}
}
