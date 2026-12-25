-- v0.3.25: certificates that a newer one replaced. The certificate and its key
-- are kept until revocation or expiry, because revoking for keyCompromise is
-- signed with the certificate's own key.

CREATE TABLE IF NOT EXISTS navigator.superseded_certificates (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    subject_kind TEXT NOT NULL CHECK (subject_kind IN ('certificate', 'tls_bundle')),
    subject TEXT NOT NULL, -- domain of a certificate, bundle_id of a TLS bundle
    tenant_id UUID, -- set only for a tenant's certificate row; a tenant bundle is named by its subject
    domains JSONB NOT NULL DEFAULT '[]'::jsonb,
    cert_pem TEXT NOT NULL,
    key_pem TEXT NOT NULL, -- encrypted like tls_bundles.key_pem; emptied once the certificate is revoked
    expires_at TIMESTAMPTZ NOT NULL,
    issuer_ca TEXT NOT NULL,
    superseded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_superseded_certificates_subject
    ON navigator.superseded_certificates(subject_kind, subject);
