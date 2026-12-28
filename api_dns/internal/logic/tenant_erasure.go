package logic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"frameworks/api_dns/internal/provider/bunny"
	"frameworks/api_dns/internal/store"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	"github.com/go-acme/lego/v4/acme"
	acmeapi "github.com/go-acme/lego/v4/acme/api"
	"github.com/go-acme/lego/v4/certcrypto"
)

type tenantNameStore interface {
	ListTenantACMEAccounts(ctx context.Context, tenantID string) ([]store.ACMEAccount, error)
	CountTenantACMEAccounts(ctx context.Context, tenantID string) (int64, error)
	DeleteTenantACMEAccount(ctx context.Context, tenantID, id string) error
	GetTenantAlias(ctx context.Context, tenantID string) (*store.TenantAlias, error)
	SetTenantAliasStatus(ctx context.Context, tenantID, expectedSubdomain string, expectedAuthorityVersion int64, status, errMsg string) (bool, error)
	ListTenantAliasRetirementLabels(ctx context.Context, tenantID string) ([]string, error)
	ListTenantCustomDomains(ctx context.Context, tenantID string) ([]store.TenantCustomDomain, error)
	SetTenantCustomDomainStatus(ctx context.Context, tenantID, domain, expectedStatus, status, errMsg string) (bool, error)
}

type recordSetProvider interface {
	FindZone(ctx context.Context, domain string) (*bunny.Zone, bool, error)
	ReconcileRecordSet(ctx context.Context, zoneID int64, name string, recordType int, desired []bunny.Record) error
}

// TenantNameEraser takes an erased account's names out of public DNS and ends
// its accounts at the certificate authorities.
type TenantNameEraser struct {
	Certs      *CertManager
	Names      tenantNameStore
	RootDomain string
	// Records is nil when Navigator publishes no DNS records.
	Records recordSetProvider
	// Wake makes the worker that clears the alias records look at the tenant.
	Wake func(tenantID string)
}

// EraseCertificateAccounts deactivates the account's ACME accounts. Their
// contact is the platform's own address, so the names in issued certificates
// are all that an authority holds about the customer.
func (e *TenantNameEraser) EraseCertificateAccounts(ctx context.Context, request erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
	result := erasureserver.OutsideResult{
		Kept: []string{"the names in certificates that were issued, which certificate authorities and public certificate logs keep"},
	}
	accounts, err := e.Names.ListTenantACMEAccounts(ctx, request.TenantID)
	if err != nil {
		return result, fmt.Errorf("list certificate accounts: %w", err)
	}
	for _, account := range accounts {
		if err = e.Certs.deactivateACMEAccount(account); err != nil {
			return result, err
		}
		if err = e.Names.DeleteTenantACMEAccount(ctx, request.TenantID, account.ID); err != nil {
			return result, fmt.Errorf("forget a deactivated certificate account: %w", err)
		}
		result.Deleted++
	}
	return result, nil
}

// deactivateACMEAccount ends an account as RFC 8555 section 7.3.6 describes. An
// authority refuses every request of an account that is already deactivated.
func (m *CertManager) deactivateACMEAccount(account store.ACMEAccount) error {
	var registration struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal([]byte(account.Registration), &registration); err != nil || registration.URI == "" {
		return fmt.Errorf("certificate account %s has no address at %s", account.ID, account.CA)
	}
	key, err := certcrypto.ParsePEMPrivateKey([]byte(account.PrivateKeyPEM))
	if err != nil {
		return fmt.Errorf("parse the key of certificate account %s: %w", account.ID, err)
	}
	directory, err := caDirectoryURL(CAProvider(account.CA), m.issuanceSettings())
	if err != nil {
		return err
	}
	core, err := acmeapi.New(m.acmeHTTPClient, "frameworks-navigator", directory, registration.URI, key)
	if err != nil {
		return fmt.Errorf("read ACME directory of %s: %w", account.CA, err)
	}
	err = core.Accounts.Deactivate(registration.URI)
	var problem *acme.ProblemDetails
	if errors.As(err, &problem) && (problem.Type == "urn:ietf:params:acme:error:unauthorized" || problem.Type == "urn:ietf:params:acme:error:accountDoesNotExist") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deactivate certificate account %s at %s: %w", account.ID, account.CA, err)
	}
	return nil
}

// EraseDNSNames withdraws the account's subdomain and custom domains. Workers
// clear the records and then forget the names, so names that are left mean that
// records may be left.
func (e *TenantNameEraser) EraseDNSNames(ctx context.Context, request erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
	result := erasureserver.OutsideResult{NotApplicable: e.Records == nil}
	// Withdrawing a custom domain forgets the key that deactivates its account.
	accounts, err := e.Names.CountTenantACMEAccounts(ctx, request.TenantID)
	if err != nil {
		return result, fmt.Errorf("count certificate accounts: %w", err)
	}
	if accounts > 0 {
		result.Waiting = append(result.Waiting, "the certificate accounts of the custom domains must be deactivated first")
		return result, nil
	}
	domains, err := e.Names.ListTenantCustomDomains(ctx, request.TenantID)
	if err != nil {
		return result, fmt.Errorf("list custom domains: %w", err)
	}
	for _, domain := range domains {
		// The slug is known only as long as the domain is.
		if err = e.clearChallenge(ctx, domain.AcmeDNSSubdomain); err != nil {
			return result, err
		}
		if domain.Status != "tearing_down" {
			if _, err = e.Names.SetTenantCustomDomainStatus(ctx, request.TenantID, domain.Domain, "", "tearing_down", ""); err != nil {
				return result, fmt.Errorf("withdraw a custom domain: %w", err)
			}
		}
	}
	if len(domains) > 0 {
		result.Waiting = append(result.Waiting, fmt.Sprintf("custom domains that are being withdrawn: %d", len(domains)))
	}
	alias, err := e.Names.GetTenantAlias(ctx, request.TenantID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return result, fmt.Errorf("read the subdomain: %w", err)
	}
	labels, err := e.Names.ListTenantAliasRetirementLabels(ctx, request.TenantID)
	if err != nil {
		return result, fmt.Errorf("list former subdomains: %w", err)
	}
	if alias != nil {
		if alias.Status != "tearing_down" {
			if _, err = e.Names.SetTenantAliasStatus(ctx, request.TenantID, "", 0, "tearing_down", ""); err != nil {
				return result, fmt.Errorf("withdraw the subdomain: %w", err)
			}
		}
		if e.Wake != nil {
			e.Wake(request.TenantID)
		}
		result.Waiting = append(result.Waiting, "the DNS records of the subdomain are being withdrawn")
	}
	if len(labels) > 0 {
		result.Waiting = append(result.Waiting, fmt.Sprintf("former subdomains whose DNS records are being withdrawn: %d", len(labels)))
	}
	return result, nil
}

// clearChallenge removes a certificate challenge that an interrupted order left
// at the target of the customer's _acme-challenge name.
func (e *TenantNameEraser) clearChallenge(ctx context.Context, slug string) error {
	if e.Records == nil || slug == "" {
		return nil
	}
	for _, zone := range []struct{ domain, name string }{
		{AcmeDNSZoneLabel + "." + e.RootDomain, slug}, {e.RootDomain, slug + "." + AcmeDNSZoneLabel},
	} {
		found, ok, err := e.Records.FindZone(ctx, zone.domain)
		if err != nil {
			return fmt.Errorf("find the zone of certificate challenges: %w", err)
		}
		if !ok {
			continue
		}
		if err = e.Records.ReconcileRecordSet(ctx, found.ID, zone.name, bunny.RecordTypeTXT, nil); err != nil {
			return fmt.Errorf("clear certificate challenges: %w", err)
		}
		return nil
	}
	return nil
}
