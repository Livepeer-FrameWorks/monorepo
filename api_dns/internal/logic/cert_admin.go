package logic

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"frameworks/api_dns/internal/store"

	"github.com/go-acme/lego/v4/acme"
	acmeapi "github.com/go-acme/lego/v4/acme/api"
	"github.com/go-acme/lego/v4/certcrypto"
)

var (
	// ErrCertificateNotRevocable carries the reason a revocation is refused.
	ErrCertificateNotRevocable = errors.New("certificate cannot be revoked")
	// ErrCertificateRateLimited means the CAs refuse new orders for now; the
	// current certificate stays in place.
	ErrCertificateRateLimited = errors.New("certificate authority rate limit reached")
)

// States of a certificate Navigator holds.
const (
	CertificateCurrent    = "current"
	CertificateSuperseded = "superseded"
	CertificateRevoked    = "revoked"
)

// revocationReasonKeyCompromise is the RFC 5280 reason code.
const revocationReasonKeyCompromise uint = 1

// CertificateRef names one certificate by its subject and public key.
type CertificateRef struct {
	Kind            string // store.HeldTLSBundle or store.HeldSingleCertificate
	Subject         string
	TenantID        string
	PublicKeySHA256 string
}

func (r CertificateRef) sameSubject(other CertificateRef) bool {
	return r.Kind == other.Kind && r.Subject == other.Subject && r.TenantID == other.TenantID
}

// CertificateInfo describes a held certificate without key material.
type CertificateInfo struct {
	Ref          CertificateRef
	State        string
	Domains      []string
	Serial       string
	IssuerCA     string
	Issuer       string
	NotBefore    time.Time
	ExpiresAt    time.Time
	SupersededAt time.Time
	RevokedAt    time.Time

	id      string
	certPEM string
}

type certificateInventory interface {
	ListHeldCertificates(ctx context.Context) ([]store.HeldCertificate, error)
	GetSupersededCertificateKey(ctx context.Context, id string) (string, error)
	MarkSupersededCertificateRevoked(ctx context.Context, id string) error
}

// CertificateAdmin lists, replaces and revokes certificates on an operator's
// request. It keeps no state of its own: every step reads what is stored, so
// a step can be repeated after an interruption.
type CertificateAdmin struct {
	certs      *CertManager
	inventory  certificateInventory
	topology   certificateTopology
	rootDomain string
	email      string
	probe      func(ctx context.Context, address, serverName string) (string, error)
}

// NewCertificateAdmin orders replacements through certs, for the ACME account
// of email.
func NewCertificateAdmin(certs *CertManager, inventory certificateInventory, topology certificateTopology, rootDomain, email string) *CertificateAdmin {
	return &CertificateAdmin{
		certs: certs, inventory: inventory, topology: topology,
		rootDomain: rootDomain, email: email, probe: probeServedKey,
	}
}

func describeCertificate(held store.HeldCertificate) CertificateInfo {
	info := CertificateInfo{
		Ref:     CertificateRef{Kind: held.Kind, Subject: held.Subject, TenantID: held.TenantID},
		State:   CertificateCurrent,
		Domains: held.Domains, IssuerCA: held.IssuerCA, ExpiresAt: held.ExpiresAt,
		id: held.ID, certPEM: held.CertPEM,
	}
	if held.SupersededAt.Valid {
		info.State, info.SupersededAt = CertificateSuperseded, held.SupersededAt.Time
	}
	if held.RevokedAt.Valid {
		info.State, info.RevokedAt = CertificateRevoked, held.RevokedAt.Time
	}
	if leaf := parseLeaf(held.CertPEM); leaf != nil {
		info.Ref.PublicKeySHA256 = leafKeySHA256(leaf)
		info.Serial = leaf.SerialNumber.Text(16)
		info.Issuer = leaf.Issuer.String()
		info.NotBefore = leaf.NotBefore
	}
	return info
}

// List returns every certificate Navigator holds.
func (a *CertificateAdmin) List(ctx context.Context) ([]CertificateInfo, error) {
	held, err := a.inventory.ListHeldCertificates(ctx)
	if err != nil {
		return nil, err
	}
	infos := make([]CertificateInfo, 0, len(held))
	for _, certificate := range held {
		infos = append(infos, describeCertificate(certificate))
	}
	return infos, nil
}

// subjectCertificates holds the current certificate of a reference's subject,
// nil when the subject was removed, and the referenced certificate itself.
type subjectCertificates struct {
	current *CertificateInfo
	target  *CertificateInfo
}

func (a *CertificateAdmin) lookup(ctx context.Context, ref CertificateRef) (subjectCertificates, error) {
	infos, err := a.List(ctx)
	if err != nil {
		return subjectCertificates{}, err
	}
	var found subjectCertificates
	for i := range infos {
		info := &infos[i]
		if !info.Ref.sameSubject(ref) {
			continue
		}
		if info.State == CertificateCurrent {
			found.current = info
		}
		if info.Ref.PublicKeySHA256 != ref.PublicKeySHA256 {
			continue
		}
		// The current certificate wins over a superseded one on the same key,
		// and one still to be revoked over one that is.
		if found.target == nil || info.State == CertificateCurrent ||
			(found.target.State == CertificateRevoked && info.State == CertificateSuperseded) {
			found.target = info
		}
	}
	return found, nil
}

// Replace puts the subject on a new key when its current certificate is on
// ref's key. It reports false, and orders nothing, when the subject already
// has another key.
func (a *CertificateAdmin) Replace(ctx context.Context, ref CertificateRef) (CertificateInfo, bool, error) {
	if ref.PublicKeySHA256 == "" {
		return CertificateInfo{}, false, errors.New("the public key to replace is required")
	}
	before, err := a.lookup(ctx, ref)
	if err != nil {
		return CertificateInfo{}, false, err
	}
	if before.current == nil {
		return CertificateInfo{}, false, fmt.Errorf("%s %q: %w", ref.Kind, ref.Subject, store.ErrNotFound)
	}
	if before.current.Ref.PublicKeySHA256 != ref.PublicKeySHA256 {
		return *before.current, false, nil
	}
	if err = a.order(ctx, *before.current); err != nil {
		if isRateLimitError(err) {
			return CertificateInfo{}, false, fmt.Errorf("%w: %w", ErrCertificateRateLimited, err)
		}
		return CertificateInfo{}, false, err
	}
	after, err := a.lookup(ctx, ref)
	if err != nil {
		return CertificateInfo{}, false, err
	}
	if after.current == nil || after.current.Ref.PublicKeySHA256 == ref.PublicKeySHA256 {
		return CertificateInfo{}, false, fmt.Errorf("%s %q is not on a new key after the replacement", ref.Kind, ref.Subject)
	}
	return *after.current, true, nil
}

func (a *CertificateAdmin) order(ctx context.Context, current CertificateInfo) error {
	ref := current.Ref
	if ref.Kind == store.HeldSingleCertificate {
		_, _, _, err := a.certs.issueCertificate(ctx, ref.TenantID, ref.Subject, a.email, ref.PublicKeySHA256)
		return err
	}
	tenantID, tenantBundle := strings.CutPrefix(ref.Subject, "tenant:")
	if !tenantBundle {
		_, err := a.certs.ensureTLSBundleReplacing(ctx, ref.Subject, current.Domains, a.email, ref.PublicKeySHA256)
		return err
	}
	alias, err := a.certs.store.GetTenantAlias(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("read tenant alias: %w", err)
	}
	_, err = a.certs.ensureTenantWildcard(ctx, tenantID, alias.Subdomain, TenantAliasZoneLabel, a.rootDomain, a.email, ref.PublicKeySHA256)
	return err
}

// Revoke revokes a replaced certificate for key compromise. Without force it
// refuses while the replacement is not proven to be served. A current
// certificate is refused even with force, because every endpoint of its
// subject would keep serving it.
func (a *CertificateAdmin) Revoke(ctx context.Context, ref CertificateRef, force bool) (CertificateInfo, error) {
	found, err := a.lookup(ctx, ref)
	if err != nil {
		return CertificateInfo{}, err
	}
	switch {
	case found.target == nil:
		return CertificateInfo{}, fmt.Errorf("%s %q with public key %s: %w", ref.Kind, ref.Subject, ref.PublicKeySHA256, store.ErrNotFound)
	case found.target.State == CertificateRevoked:
		return *found.target, nil
	case found.target.State == CertificateCurrent:
		return CertificateInfo{}, fmt.Errorf("%w: it is the current certificate, replace it first", ErrCertificateNotRevocable)
	case !found.target.ExpiresAt.After(time.Now()):
		return CertificateInfo{}, fmt.Errorf("%w: it has expired", ErrCertificateNotRevocable)
	}
	if !force {
		report, reportErr := a.serving(ctx, found)
		if reportErr != nil {
			return CertificateInfo{}, reportErr
		}
		if report.Blocker != "" {
			return CertificateInfo{}, fmt.Errorf("%w: %s", ErrCertificateNotRevocable, report.Blocker)
		}
	}
	keyPEM, err := a.inventory.GetSupersededCertificateKey(ctx, found.target.id)
	if err != nil {
		return CertificateInfo{}, fmt.Errorf("read the key that signs the revocation: %w", err)
	}
	if err = a.certs.revokeForKeyCompromise(CAProvider(found.target.IssuerCA), found.target.certPEM, keyPEM); err != nil {
		return CertificateInfo{}, err
	}
	if err = a.inventory.MarkSupersededCertificateRevoked(ctx, found.target.id); err != nil {
		return CertificateInfo{}, fmt.Errorf("the certificate is revoked but recording it failed, run the command again: %w", err)
	}
	revoked := *found.target
	revoked.State, revoked.RevokedAt = CertificateRevoked, time.Now()
	return revoked, nil
}

// revokeForKeyCompromise signs the request with the certificate's own key,
// which proves possession of it and needs no ACME account. A certificate the
// CA has already revoked counts as revoked.
func (m *CertManager) revokeForKeyCompromise(ca CAProvider, certPEM, keyPEM string) error {
	leaf := parseLeaf(certPEM)
	if leaf == nil {
		return errors.New("stored certificate is unreadable")
	}
	key, err := certcrypto.ParsePEMPrivateKey([]byte(keyPEM))
	if err != nil {
		return fmt.Errorf("parse certificate key: %w", err)
	}
	directory, err := caDirectoryURL(ca, m.issuanceSettings())
	if err != nil {
		return err
	}
	core, err := acmeapi.New(m.acmeHTTPClient, "frameworks-navigator", directory, "", key)
	if err != nil {
		return fmt.Errorf("read ACME directory of %s: %w", ca, err)
	}
	reason := revocationReasonKeyCompromise
	err = core.Certificates.Revoke(acme.RevokeCertMessage{
		Certificate: base64.RawURLEncoding.EncodeToString(leaf.Raw),
		Reason:      &reason,
	})
	var problem *acme.ProblemDetails
	if errors.As(err, &problem) && problem.Type == "urn:ietf:params:acme:error:alreadyRevoked" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("revoke certificate at %s: %w", ca, err)
	}
	return nil
}

func coveredBy(domains []string, name string) bool {
	if slices.Contains(domains, name) {
		return true
	}
	_, parent, ok := strings.Cut(name, ".")
	return ok && slices.Contains(domains, "*."+parent)
}
