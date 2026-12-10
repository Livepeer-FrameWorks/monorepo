package credentials

import (
	"strings"
	"testing"
)

func TestDeriveKafkaPasswordIsStablePerPrincipalAndDistinctAcrossPrincipals(t *testing.T) {
	root := strings.Repeat("ab", 32)
	first, err := DeriveKafkaPassword(root, "decklog")
	if err != nil {
		t.Fatal(err)
	}
	again, err := DeriveKafkaPassword(root, "decklog")
	if err != nil {
		t.Fatal(err)
	}
	other, err := DeriveKafkaPassword(root, "signalman")
	if err != nil {
		t.Fatal(err)
	}
	if first != again {
		t.Fatal("the same principal derived two passwords")
	}
	if first == other {
		t.Fatal("two principals share a password")
	}
	if len(first) != 64 {
		t.Fatalf("password length = %d, want 64 hex characters", len(first))
	}
	otherRoot, err := DeriveKafkaPassword(strings.Repeat("cd", 32), "decklog")
	if err != nil {
		t.Fatal(err)
	}
	if otherRoot == first {
		t.Fatal("a different root derived the same password")
	}
}

func TestDeriveKafkaPasswordRefusesMalformedRoot(t *testing.T) {
	for _, root := range []string{"", "change-me", "abcd", strings.Repeat("zz", 32)} {
		if _, err := DeriveKafkaPassword(root, "decklog"); err == nil {
			t.Fatalf("root %q accepted", root)
		}
	}
	if err := ValidateKafkaSCRAMRootSecret("change-me"); err == nil {
		t.Fatal("placeholder root accepted")
	}
}

func TestKafkaSCRAMRootSecretIsInfraOnly(t *testing.T) {
	if !IsInfraOnlySecret(KafkaSCRAMRootSecretKey) {
		t.Fatalf("%s must never render into a service env", KafkaSCRAMRootSecretKey)
	}
	if IsInfraOnlySecret("SERVICE_TOKEN") {
		t.Fatal("SERVICE_TOKEN is read by services")
	}
}
