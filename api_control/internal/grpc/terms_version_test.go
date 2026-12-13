package grpc

import (
	"os"
	"regexp"
	"testing"
)

// The register page sends TERMS_VERSION from the shared site config, and the
// marketing site prints it on the Terms and AUP pages. Registration refuses
// any other version, so the two must not drift.
func TestCurrentTermsVersionMatchesSiteConfig(t *testing.T) {
	source, err := os.ReadFile("../../../packages/site-config/index.ts")
	if err != nil {
		t.Fatalf("read site config: %v", err)
	}
	match := regexp.MustCompile(`(?m)^export const TERMS_VERSION = "([^"]+)";$`).FindSubmatch(source)
	if match == nil {
		t.Fatal("packages/site-config/index.ts has no TERMS_VERSION constant")
	}
	if got := string(match[1]); got != currentTermsVersion {
		t.Fatalf("site-config TERMS_VERSION = %q, Commodore currentTermsVersion = %q", got, currentTermsVersion)
	}
	if acceptedTermsVersion != currentTermsVersion {
		t.Fatalf("test acceptedTermsVersion = %q, want %q", acceptedTermsVersion, currentTermsVersion)
	}
}
