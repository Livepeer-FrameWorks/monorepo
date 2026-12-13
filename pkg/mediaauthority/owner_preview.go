package mediaauthority

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// OwnerPreviewValidity is how long an owner preview token admits playback.
// A player re-resolves its endpoint well within it.
const OwnerPreviewValidity = 15 * time.Minute

// ownerPreviewMaxValidity bounds the lifetime a verifier accepts, so a token
// signed with a skewed clock or a longer validity cannot outlive the design.
const ownerPreviewMaxValidity = time.Hour

const (
	ownerPreviewVersion = "v1"
	// ownerPreviewDomain separates owner preview signatures from authority
	// envelope signatures made with the same key.
	ownerPreviewDomain = "frameworks-owner-preview-v1\x00"
)

var (
	ErrOwnerPreviewMalformed = errors.New("owner preview token is malformed")
	ErrOwnerPreviewSigner    = errors.New("owner preview token signer is not trusted")
	ErrOwnerPreviewSignature = errors.New("owner preview token signature is invalid")
	ErrOwnerPreviewExpired   = errors.New("owner preview token has expired")
	ErrOwnerPreviewTenant    = errors.New("owner preview token belongs to another tenant")
)

type ownerPreviewClaims struct {
	TenantID  string `json:"tid"`
	KeyID     string `json:"kid"`
	ExpiresAt int64  `json:"exp"`
}

// SignOwnerPreview mints a token that lets the owner of an unverified tenant
// watch the tenant's own streams. Every Foghorn verifies it with the media
// authority trust set it already holds.
func SignOwnerPreview(privateKey ed25519.PrivateKey, keyID, tenantID string, now time.Time) (string, error) {
	if len(privateKey) != ed25519.PrivateKeySize || strings.TrimSpace(keyID) == "" || strings.TrimSpace(tenantID) == "" {
		return "", ErrOwnerPreviewMalformed
	}
	claims, err := json.Marshal(ownerPreviewClaims{TenantID: tenantID, KeyID: keyID, ExpiresAt: now.Add(OwnerPreviewValidity).Unix()})
	if err != nil {
		return "", err
	}
	signature := ed25519.Sign(privateKey, append([]byte(ownerPreviewDomain), claims...))
	enc := base64.RawURLEncoding
	return ownerPreviewVersion + "." + enc.EncodeToString(claims) + "." + enc.EncodeToString(signature), nil
}

// VerifyOwnerPreview checks that token was signed by a trusted media authority
// key, is unexpired, and belongs to tenantID.
func VerifyOwnerPreview(token string, trust TrustSet, tenantID string, now time.Time) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != ownerPreviewVersion {
		return ErrOwnerPreviewMalformed
	}
	enc := base64.RawURLEncoding
	claimsJSON, err := enc.DecodeString(parts[1])
	if err != nil {
		return ErrOwnerPreviewMalformed
	}
	signature, err := enc.DecodeString(parts[2])
	if err != nil || len(signature) != ed25519.SignatureSize {
		return ErrOwnerPreviewMalformed
	}
	var claims ownerPreviewClaims
	if err := json.Unmarshal(claimsJSON, &claims); err != nil || claims.TenantID == "" || claims.KeyID == "" {
		return ErrOwnerPreviewMalformed
	}
	publicKey, ok := trust[claims.KeyID]
	if !ok || len(publicKey) != ed25519.PublicKeySize {
		return ErrOwnerPreviewSigner
	}
	if !ed25519.Verify(publicKey, append([]byte(ownerPreviewDomain), claimsJSON...), signature) {
		return ErrOwnerPreviewSignature
	}
	expiresAt := time.Unix(claims.ExpiresAt, 0)
	if !expiresAt.After(now) || expiresAt.After(now.Add(ownerPreviewMaxValidity)) {
		return ErrOwnerPreviewExpired
	}
	if claims.TenantID != tenantID {
		return ErrOwnerPreviewTenant
	}
	return nil
}
