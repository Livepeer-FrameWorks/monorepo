-- name: ListSupersededCertificates :many
SELECT id, subject_kind, subject, tenant_id, domains, cert_pem, expires_at, issuer_ca, superseded_at, revoked_at
FROM navigator.superseded_certificates
ORDER BY subject_kind, subject, superseded_at DESC;

-- name: GetSupersededCertificateKey :one
SELECT key_pem
FROM navigator.superseded_certificates
WHERE id = $1;

-- name: MarkSupersededCertificateRevoked :execrows
UPDATE navigator.superseded_certificates
SET revoked_at = COALESCE(revoked_at, NOW()), key_pem = ''
WHERE id = $1;

-- name: DeleteExpiredSupersededCertificates :execrows
DELETE FROM navigator.superseded_certificates
WHERE expires_at <= NOW();
