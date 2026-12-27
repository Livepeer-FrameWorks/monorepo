package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestOperatorViewerGrantPlaysOnlyItsAsset(t *testing.T) {
	secret := []byte("platform-secret")
	token, exp, err := GenerateOperatorViewerGrant("chapterhash", "tenant-a", "operator-1", 0, secret)
	if err != nil || time.Until(exp) > MaxOperatorViewerGrantTTL+time.Second {
		t.Fatalf("grant: %v, expires %v", err, exp)
	}
	claims, err := ValidateOperatorViewerGrant(token, secret, "chapterhash")
	if err != nil || claims.OperatorID != "operator-1" || claims.ContentTenant != "tenant-a" {
		t.Fatalf("grant for its own asset: %+v, %v", claims, err)
	}
	for _, other := range []string{"otherhash", "", "live-stream-internal-name"} {
		if _, err = ValidateOperatorViewerGrant(token, secret, other); err == nil {
			t.Fatalf("grant for chapterhash admitted %q", other)
		}
	}
	if _, err = ValidateOperatorViewerGrant(token, secret, "otherhash"); !errors.Is(err, ErrWrongOperatorViewerArtifact) {
		t.Fatalf("grant for another asset: %v", err)
	}
	if _, err = ValidateOperatorViewerGrant(token, []byte("other-secret"), "chapterhash"); err == nil {
		t.Fatal("a grant signed with another secret was accepted")
	}
	expired, _, err := GenerateOperatorViewerGrant("chapterhash", "tenant-a", "operator-1", time.Millisecond, secret)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(JWTClockSkewLeeway + 50*time.Millisecond)
	if _, err = ValidateOperatorViewerGrant(expired, secret, "chapterhash"); err == nil {
		t.Fatal("an expired grant was accepted")
	}
}

func TestOperatorViewerGrantLivesAtMostTenMinutes(t *testing.T) {
	secret := []byte("platform-secret")
	_, exp, err := GenerateOperatorViewerGrant("chapterhash", "tenant-a", "operator-1", 24*time.Hour, secret)
	if err != nil || time.Until(exp) > MaxOperatorViewerGrantTTL+time.Second {
		t.Fatalf("a day-long grant was issued: expires %v (%v)", exp, err)
	}
	// A grant signed with the grant key but spanning more than ten minutes is refused.
	key, err := operatorViewerGrantKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	long, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &OperatorViewerGrantClaims{
		Purpose: OperatorViewerGrantPurpose, ArtifactHash: "chapterhash", OperatorID: "operator-1",
		RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{OperatorViewerGrantAudience},
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour))},
	}).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ValidateOperatorViewerGrant(long, secret, "chapterhash"); err == nil {
		t.Fatal("an hour-long grant was accepted")
	}
}

// Grants are signed with a key derived from the platform secret: no session,
// gRPC or HTTP authentication (ValidateJWT, ValidateInteractiveJWT) accepts a
// grant, and no token signed with the platform secret is a grant.
func TestOperatorViewerGrantIsNoSessionAndASessionIsNoGrant(t *testing.T) {
	secret := []byte("platform-secret")
	grant, _, err := GenerateOperatorViewerGrant("chapterhash", "tenant-a", "operator-1", 0, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ValidateJWT(grant, secret); err == nil {
		t.Fatal("gRPC authentication accepted an operator viewer grant")
	}
	if _, err = ValidateInteractiveJWT(grant, secret); err == nil {
		t.Fatal("HTTP session authentication accepted an operator viewer grant")
	}
	if _, err = ValidateMistAdminSessionJWT(grant, secret, "node-1"); err == nil {
		t.Fatal("Mist admin authentication accepted an operator viewer grant")
	}
	session, err := GenerateSessionJWT("operator-1", "tenant-a", "", "owner", []string{RolePlatformOperator}, time.Time{}, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ValidateOperatorViewerGrant(session, secret, "chapterhash"); err == nil {
		t.Fatal("an operator session was accepted as a viewer grant")
	}
	// Grant-shaped claims signed with the platform secret itself are no grant.
	now := time.Now()
	forged, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &OperatorViewerGrantClaims{
		Purpose: OperatorViewerGrantPurpose, ArtifactHash: "chapterhash", OperatorID: "operator-1",
		RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{OperatorViewerGrantAudience},
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute))},
	}).SignedString(secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ValidateOperatorViewerGrant(forged, secret, "chapterhash"); err == nil {
		t.Fatal("a grant signed with the platform session secret was accepted")
	}
}
