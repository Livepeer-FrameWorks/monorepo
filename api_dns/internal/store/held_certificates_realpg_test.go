//go:build schema_verify

package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
)

func TestNavigatorHeldCertificates_RealPG(t *testing.T) {
	verifyNavigatorHeldCertificates(t, startNavigatorStoreRealPG(t))
}

func TestNavigatorHeldCertificates_RealYugabyte(t *testing.T) {
	verifyNavigatorHeldCertificates(t, startNavigatorStoreRealYugabyte(t))
}

// verifyNavigatorHeldCertificates proves that every write which ends the life
// of a certificate keeps it, once, until it is revoked or expires.
func verifyNavigatorHeldCertificates(t *testing.T, db *sql.DB) {
	t.Helper()
	enc, err := fieldcrypt.DeriveFieldEncryptor([]byte("navigator-real-postgres-contract-secret"), "navigator-store")
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(db, enc)
	ctx := context.Background()
	expires := time.Now().UTC().Truncate(time.Second).Add(24 * time.Hour)
	superseded := func(subject string) []HeldCertificate {
		t.Helper()
		held, listErr := store.ListHeldCertificates(ctx)
		if listErr != nil {
			t.Fatal(listErr)
		}
		var out []HeldCertificate
		for _, certificate := range held {
			if certificate.Subject == subject && certificate.SupersededAt.Valid {
				out = append(out, certificate)
			}
		}
		return out
	}

	bundle := func(cert string) *TLSBundle {
		return &TLSBundle{BundleID: "cluster:media", Domains: []string{"media.example.test"}, CertPEM: cert, KeyPEM: cert + "-key", ExpiresAt: expires, IssuerCA: "google-trust"}
	}
	for _, cert := range []string{"one", "one", "two"} {
		if err = store.SaveTLSBundle(ctx, bundle(cert)); err != nil {
			t.Fatalf("save bundle %s: %v", cert, err)
		}
	}
	got := superseded("cluster:media")
	if len(got) != 1 || got[0].Kind != HeldTLSBundle || got[0].CertPEM != "one" || got[0].IssuerCA != "google-trust" || !got[0].ExpiresAt.Equal(expires) || len(got[0].Domains) != 1 {
		t.Fatalf("superseded bundle = %#v, want the first certificate once", got)
	}
	if key, keyErr := store.GetSupersededCertificateKey(ctx, got[0].ID); keyErr != nil || key != "one-key" {
		t.Fatalf("superseded key = %q, %v", key, keyErr)
	}
	if err = store.MarkSupersededCertificateRevoked(ctx, got[0].ID); err != nil {
		t.Fatal(err)
	}
	if got = superseded("cluster:media"); len(got) != 1 || !got[0].RevokedAt.Valid {
		t.Fatalf("revoked bundle = %#v", got)
	}
	if _, err = store.GetSupersededCertificateKey(ctx, got[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a revoked certificate still has its key: %v", err)
	}

	platform := func(cert string) *Certificate {
		return &Certificate{Domain: "node.example.test", CertPEM: cert, KeyPEM: cert + "-key", ExpiresAt: expires}
	}
	for _, cert := range []string{"one", "two"} {
		if err = store.SaveCertificate(ctx, "", platform(cert)); err != nil {
			t.Fatal(err)
		}
	}
	if err = store.DeleteCertificate(ctx, "", "node.example.test"); err != nil {
		t.Fatal(err)
	}
	if got = superseded("node.example.test"); len(got) != 2 || got[0].TenantID != "" || got[0].Kind != HeldSingleCertificate {
		t.Fatalf("superseded platform certificates = %#v, want the replaced and the deleted one", got)
	}

	domainTenantID := "20000000-0000-0000-0000-000000000002"
	if _, err = store.EnsureTenantAlias(ctx, domainTenantID, "domainkeeper"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, "INSERT INTO navigator.tenant_custom_domains (tenant_id, domain, status, acme_dns_subdomain) VALUES ($1, 'media.customer.test', 'verified', 'held-certificates')", domainTenantID); err != nil {
		t.Fatal(err)
	}
	for _, cert := range []string{"one", "two"} {
		if err = store.SaveCertificate(ctx, domainTenantID, &Certificate{Domain: "media.customer.test", CertPEM: cert, KeyPEM: cert + "-key", ExpiresAt: expires}); err != nil {
			t.Fatal(err)
		}
	}
	if got = superseded("media.customer.test"); len(got) != 1 || got[0].CertPEM != "one" || got[0].TenantID != domainTenantID {
		t.Fatalf("superseded tenant certificates = %#v, want the replaced one", got)
	}

	tenantID := "20000000-0000-0000-0000-000000000001"
	alias, err := store.EnsureTenantAlias(ctx, tenantID, "keeper")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SaveTLSBundle(ctx, &TLSBundle{BundleID: "tenant:" + tenantID, Domains: []string{"keeper.example.test", "*.keeper.example.test"}, CertPEM: "tenant", KeyPEM: "tenant-key", ExpiresAt: expires, AuthoritySubdomain: "keeper", AuthorityVersion: alias.AuthorityVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err = store.SetTenantAliasStatus(ctx, tenantID, "keeper", alias.AuthorityVersion, "tearing_down", ""); err != nil {
		t.Fatal(err)
	}
	if deleted, deleteErr := store.DeleteTenantAlias(ctx, tenantID); deleteErr != nil || !deleted {
		t.Fatalf("delete alias = %v, %v", deleted, deleteErr)
	}
	if got = superseded("tenant:" + tenantID); len(got) != 1 || got[0].CertPEM != "tenant" {
		t.Fatalf("superseded tenant bundle = %#v", got)
	}

	if _, err = db.ExecContext(ctx, "UPDATE navigator.superseded_certificates SET expires_at = NOW() - INTERVAL '1 second' WHERE subject = 'node.example.test'"); err != nil {
		t.Fatal(err)
	}
	if deleted, deleteErr := store.DeleteExpiredSupersededCertificates(ctx); deleteErr != nil || deleted != 2 {
		t.Fatalf("deleted %d expired certificates, err=%v, want 2", deleted, deleteErr)
	}
	if got = superseded("cluster:media"); len(got) != 1 {
		t.Fatalf("an unexpired certificate was deleted: %#v", got)
	}
}
