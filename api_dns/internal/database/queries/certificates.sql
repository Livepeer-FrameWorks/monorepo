-- name: GetPlatformCertificate :one
SELECT id, tenant_id, domain, cert_pem, key_pem, expires_at, created_at, updated_at, issuer_ca
FROM navigator.certificates
WHERE tenant_id IS NULL AND domain = $1;

-- name: GetTenantCertificate :one
SELECT id, tenant_id, domain, cert_pem, key_pem, expires_at, created_at, updated_at, issuer_ca
FROM navigator.certificates
WHERE tenant_id = $1 AND domain = $2;

-- name: SavePlatformCertificate :one
-- The write waits for the saved copy: YugabyteDB shows a statement its own
-- writes, so a read after the write would find the new certificate.
WITH superseded_certificate AS (
    INSERT INTO navigator.superseded_certificates (
        subject_kind, subject, domains, cert_pem, key_pem, expires_at, issuer_ca
    )
    SELECT 'certificate', certificate.domain, jsonb_build_array(certificate.domain), certificate.cert_pem,
           certificate.key_pem, certificate.expires_at, certificate.issuer_ca
    FROM navigator.certificates AS certificate
    WHERE certificate.tenant_id IS NULL AND certificate.domain = $1 AND certificate.cert_pem <> $2
    RETURNING id
)
INSERT INTO navigator.certificates (tenant_id, domain, cert_pem, key_pem, expires_at, updated_at, issuer_ca)
SELECT NULL::uuid, $1, $2, $3, $4, NOW(), $5
WHERE (SELECT COUNT(*) FROM superseded_certificate) >= 0
ON CONFLICT (domain) WHERE tenant_id IS NULL DO UPDATE SET
    cert_pem = EXCLUDED.cert_pem,
    key_pem = EXCLUDED.key_pem,
    expires_at = EXCLUDED.expires_at,
    updated_at = NOW(),
    issuer_ca = EXCLUDED.issuer_ca
RETURNING id, tenant_id, created_at;

-- name: SaveTenantCertificate :one
-- The write waits for the saved copy: YugabyteDB shows a statement its own
-- writes, so a read after the write would find the new certificate.
WITH custom_domain_authority AS MATERIALIZED (
    SELECT custom_domain.tenant_id
    FROM navigator.tenant_custom_domains AS custom_domain
    WHERE custom_domain.tenant_id = sqlc.arg(tenant_id)::uuid
      AND custom_domain.domain = sqlc.arg(domain)
      AND custom_domain.status IN ('verified', 'pending_alias', 'cert_issuing', 'cert_issued', 'cert_failed')
    FOR UPDATE OF custom_domain
), superseded_certificate AS (
    INSERT INTO navigator.superseded_certificates (
        subject_kind, subject, tenant_id, domains, cert_pem, key_pem, expires_at, issuer_ca
    )
    SELECT 'certificate', certificate.domain, certificate.tenant_id, jsonb_build_array(certificate.domain),
           certificate.cert_pem, certificate.key_pem, certificate.expires_at, certificate.issuer_ca
    FROM navigator.certificates AS certificate
    JOIN custom_domain_authority ON custom_domain_authority.tenant_id = certificate.tenant_id
    WHERE certificate.domain = sqlc.arg(domain) AND certificate.cert_pem <> sqlc.arg(cert_pem)
    RETURNING id
)
INSERT INTO navigator.certificates (tenant_id, domain, cert_pem, key_pem, expires_at, updated_at, issuer_ca)
SELECT custom_domain_authority.tenant_id, sqlc.arg(domain), sqlc.arg(cert_pem), sqlc.arg(key_pem),
       sqlc.arg(expires_at), NOW(), sqlc.arg(issuer_ca)
FROM custom_domain_authority
WHERE (SELECT COUNT(*) FROM superseded_certificate) >= 0
ON CONFLICT (tenant_id, domain) DO UPDATE SET
    cert_pem = EXCLUDED.cert_pem,
    key_pem = EXCLUDED.key_pem,
    expires_at = EXCLUDED.expires_at,
    updated_at = NOW(),
    issuer_ca = EXCLUDED.issuer_ca
RETURNING id, tenant_id, created_at;

-- name: DeletePlatformCertificate :exec
WITH removed AS (
    DELETE FROM navigator.certificates AS certificate
    WHERE certificate.tenant_id IS NULL AND certificate.domain = $1
    RETURNING certificate.domain, certificate.tenant_id, certificate.cert_pem, certificate.key_pem,
              certificate.expires_at, certificate.issuer_ca
)
INSERT INTO navigator.superseded_certificates (
    subject_kind, subject, tenant_id, domains, cert_pem, key_pem, expires_at, issuer_ca
)
SELECT 'certificate', removed.domain, removed.tenant_id, jsonb_build_array(removed.domain), removed.cert_pem,
       removed.key_pem, removed.expires_at, removed.issuer_ca
FROM removed;

-- name: DeleteTenantCertificate :exec
WITH removed AS (
    DELETE FROM navigator.certificates AS certificate
    WHERE certificate.tenant_id = $1 AND certificate.domain = $2
    RETURNING certificate.domain, certificate.tenant_id, certificate.cert_pem, certificate.key_pem,
              certificate.expires_at, certificate.issuer_ca
)
INSERT INTO navigator.superseded_certificates (
    subject_kind, subject, tenant_id, domains, cert_pem, key_pem, expires_at, issuer_ca
)
SELECT 'certificate', removed.domain, removed.tenant_id, jsonb_build_array(removed.domain), removed.cert_pem,
       removed.key_pem, removed.expires_at, removed.issuer_ca
FROM removed;

-- name: ListPlatformCertificates :many
SELECT id, tenant_id, domain, cert_pem, key_pem, expires_at, created_at, updated_at, issuer_ca
FROM navigator.certificates
WHERE tenant_id IS NULL
ORDER BY domain;

-- name: ListTenantCertificates :many
SELECT id, tenant_id, domain, cert_pem, key_pem, expires_at, created_at, updated_at, issuer_ca
FROM navigator.certificates
WHERE tenant_id = $1
ORDER BY domain;

-- name: ListAllCertificates :many
SELECT tenant_id, domain, cert_pem, expires_at, issuer_ca
FROM navigator.certificates
ORDER BY domain, tenant_id;
