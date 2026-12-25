package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
)

// Kinds of a HeldCertificate.
const (
	HeldTLSBundle         = "tls_bundle"
	HeldSingleCertificate = "certificate"
)

// HeldCertificate is a certificate Navigator holds, without its key: the
// current one of a TLS bundle or domain, or one that a newer one replaced.
type HeldCertificate struct {
	ID       string // set only for a superseded certificate
	Kind     string
	Subject  string // bundle ID, or the domain of a single certificate
	TenantID string
	Domains  []string
	CertPEM  string
	IssuerCA string

	ExpiresAt    time.Time
	SupersededAt sql.NullTime
	RevokedAt    sql.NullTime
}

func retryQuery[T any](ctx context.Context, query func(context.Context) (T, error)) (T, error) {
	var out T
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var queryErr error
		out, queryErr = query(ctx)
		return queryErr
	})
	return out, err
}

// ListHeldCertificates returns the current certificates, then the superseded
// ones.
func (s *Store) ListHeldCertificates(ctx context.Context) ([]HeldCertificate, error) {
	bundles, err := retryQuery(ctx, s.q.ListAllTLSBundles)
	if err != nil {
		return nil, fmt.Errorf("list tls bundles: %w", err)
	}
	certificates, err := retryQuery(ctx, s.q.ListAllCertificates)
	if err != nil {
		return nil, fmt.Errorf("list certificates: %w", err)
	}
	superseded, err := retryQuery(ctx, s.q.ListSupersededCertificates)
	if err != nil {
		return nil, fmt.Errorf("list superseded certificates: %w", err)
	}
	held := make([]HeldCertificate, 0, len(bundles)+len(certificates)+len(superseded))
	for _, row := range bundles {
		domains, domainsErr := unmarshalDomains(row.Domains)
		if domainsErr != nil {
			return nil, fmt.Errorf("decode domains of tls bundle %s: %w", row.BundleID, domainsErr)
		}
		held = append(held, HeldCertificate{
			Kind: HeldTLSBundle, Subject: row.BundleID, Domains: domains,
			CertPEM: row.CertPem, IssuerCA: row.IssuerCa, ExpiresAt: row.ExpiresAt,
		})
	}
	for _, row := range certificates {
		held = append(held, HeldCertificate{
			Kind: HeldSingleCertificate, Subject: row.Domain, TenantID: row.TenantID.String, Domains: []string{row.Domain},
			CertPEM: row.CertPem, IssuerCA: row.IssuerCa, ExpiresAt: row.ExpiresAt,
		})
	}
	for _, row := range superseded {
		domains, domainsErr := unmarshalDomains(row.Domains)
		if domainsErr != nil {
			return nil, fmt.Errorf("decode domains of superseded certificate %s: %w", row.ID, domainsErr)
		}
		held = append(held, HeldCertificate{
			ID: row.ID, Kind: row.SubjectKind, Subject: row.Subject, TenantID: row.TenantID.String, Domains: domains,
			CertPEM: row.CertPem, IssuerCA: row.IssuerCa, ExpiresAt: row.ExpiresAt,
			SupersededAt: sql.NullTime{Time: row.SupersededAt, Valid: true}, RevokedAt: row.RevokedAt,
		})
	}
	return held, nil
}

// GetSupersededCertificateKey returns the private key of a superseded
// certificate that is not revoked yet.
func (s *Store) GetSupersededCertificateKey(ctx context.Context, id string) (string, error) {
	encrypted, err := retryQuery(ctx, func(ctx context.Context) (string, error) {
		return s.q.GetSupersededCertificateKey(ctx, id)
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && encrypted == "") {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	key, err := s.decryptField(encrypted)
	if err != nil {
		return "", fmt.Errorf("decrypt superseded certificate key: %w", err)
	}
	return key, nil
}

// MarkSupersededCertificateRevoked records the revocation and drops the key.
func (s *Store) MarkSupersededCertificateRevoked(ctx context.Context, id string) error {
	rows, err := retryQuery(ctx, func(ctx context.Context) (int64, error) {
		return s.q.MarkSupersededCertificateRevoked(ctx, id)
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteExpiredSupersededCertificates drops superseded certificates that
// expired: no client accepts them, so there is nothing left to revoke.
func (s *Store) DeleteExpiredSupersededCertificates(ctx context.Context) (int64, error) {
	return retryQuery(ctx, s.q.DeleteExpiredSupersededCertificates)
}
