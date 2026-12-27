package auth

import (
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// operatorViewerGrantKeyLabel names the key derived from the platform JWT
// secret that signs operator viewer grants. Grants never use the session
// secret itself, so a grant never verifies as any other token signed with it
// and no such token verifies as a grant.
const operatorViewerGrantKeyLabel = "frameworks/operator-viewer-grant/v1"

func operatorViewerGrantKey(secret []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, secret, nil, operatorViewerGrantKeyLabel, 32)
}

// OperatorViewerGrantPurpose and OperatorViewerGrantAudience mark a token
// that lets a platform operator play one stored asset through its normal
// viewer path, whatever the asset's playback policy. The audience keeps every
// session ingress from accepting it: gRPC and HTTP authentication refuse a
// token with an audience it does not expect.
const (
	OperatorViewerGrantPurpose  = "operator_viewer"
	OperatorViewerGrantAudience = "frameworks-operator-viewer"
)

// MaxOperatorViewerGrantTTL covers one probe of an asset; no grant lives longer.
const MaxOperatorViewerGrantTTL = 10 * time.Minute

// OperatorViewerGrantClaims binds the grant to one artifact. It carries no
// user_id, tenant_id or roles claim, so it never reads as a session.
type OperatorViewerGrantClaims struct {
	Purpose       string `json:"purpose"`
	ArtifactHash  string `json:"artifact_hash"`
	ContentTenant string `json:"content_tenant_id"`
	OperatorID    string `json:"operator_user_id"`
	jwt.RegisteredClaims
}

var (
	ErrInvalidOperatorViewerGrant  = errors.New("invalid operator viewer grant")
	ErrWrongOperatorViewerArtifact = errors.New("operator viewer grant is for another asset")
)

// GenerateOperatorViewerGrant signs a grant for artifactHash. A ttl of 0 or
// above MaxOperatorViewerGrantTTL is MaxOperatorViewerGrantTTL.
func GenerateOperatorViewerGrant(artifactHash, contentTenantID, operatorUserID string, ttl time.Duration, secret []byte) (string, time.Time, error) {
	if artifactHash == "" || operatorUserID == "" {
		return "", time.Time{}, fmt.Errorf("artifact hash and operator are required")
	}
	if len(secret) == 0 {
		return "", time.Time{}, fmt.Errorf("jwt secret is required")
	}
	if ttl <= 0 || ttl > MaxOperatorViewerGrantTTL {
		ttl = MaxOperatorViewerGrantTTL
	}
	key, err := operatorViewerGrantKey(secret)
	if err != nil {
		return "", time.Time{}, err
	}
	jti, err := randomJTI()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("jti: %w", err)
	}
	now := time.Now()
	exp := now.Add(ttl)
	claims := &OperatorViewerGrantClaims{
		Purpose:       OperatorViewerGrantPurpose,
		ArtifactHash:  artifactHash,
		ContentTenant: contentTenantID,
		OperatorID:    operatorUserID,
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{OperatorViewerGrantAudience},
			Subject:   operatorUserID,
			ID:        jti,
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		return "", time.Time{}, err
	}
	return signed, exp, nil
}

// ValidateOperatorViewerGrant verifies signature, expiry, purpose and
// audience, then that the grant names artifactHash. An empty artifactHash
// never matches.
func ValidateOperatorViewerGrant(token string, secret []byte, artifactHash string) (*OperatorViewerGrantClaims, error) {
	if token == "" || len(secret) == 0 || artifactHash == "" {
		return nil, ErrInvalidOperatorViewerGrant
	}
	key, err := operatorViewerGrantKey(secret)
	if err != nil {
		return nil, ErrInvalidOperatorViewerGrant
	}
	parsed, err := jwt.ParseWithClaims(token, &OperatorViewerGrantClaims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return key, nil
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuedAt(),
		jwt.WithExpirationRequired(),
		jwt.WithAudience(OperatorViewerGrantAudience),
		jwt.WithLeeway(JWTClockSkewLeeway),
	)
	if err != nil {
		return nil, ErrInvalidOperatorViewerGrant
	}
	claims, ok := parsed.Claims.(*OperatorViewerGrantClaims)
	if !ok || !parsed.Valid || claims.Purpose != OperatorViewerGrantPurpose ||
		!slices.Contains([]string(claims.Audience), OperatorViewerGrantAudience) || claims.OperatorID == "" ||
		claims.IssuedAt == nil || claims.ExpiresAt.Sub(claims.IssuedAt.Time) > MaxOperatorViewerGrantTTL {
		return nil, ErrInvalidOperatorViewerGrant
	}
	if claims.ArtifactHash != artifactHash {
		return nil, ErrWrongOperatorViewerArtifact
	}
	return claims, nil
}
