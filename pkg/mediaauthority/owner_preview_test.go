package mediaauthority

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"
)

func TestOwnerPreviewToken(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trust := TrustSet{"key-1": public}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	token, err := SignOwnerPreview(private, "key-1", "tenant-a", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyOwnerPreview(token, trust, "tenant-a", now.Add(time.Minute)); err != nil {
		t.Fatalf("own token refused: %v", err)
	}
	cases := []struct {
		name   string
		token  string
		trust  TrustSet
		tenant string
		at     time.Time
		want   error
	}{
		{"another tenant", token, trust, "tenant-b", now, ErrOwnerPreviewTenant},
		{"expired", token, trust, "tenant-a", now.Add(OwnerPreviewValidity), ErrOwnerPreviewExpired},
		{"untrusted signer", token, TrustSet{}, "tenant-a", now, ErrOwnerPreviewSigner},
		{"tampered", token[:len(token)-2] + "AA", trust, "tenant-a", now, ErrOwnerPreviewSignature},
		{"garbage", "v1.x", trust, "tenant-a", now, ErrOwnerPreviewMalformed},
	}
	for _, tc := range cases {
		if err := VerifyOwnerPreview(tc.token, tc.trust, tc.tenant, tc.at); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}
