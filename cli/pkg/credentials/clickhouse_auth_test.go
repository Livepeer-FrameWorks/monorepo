package credentials

import (
	"strings"
	"testing"
)

func TestDeriveClickHouseClusterCredentialSeparatesPurposes(t *testing.T) {
	root := strings.Repeat("ab", 32)
	interserver, err := DeriveClickHouseClusterCredential(root, ClickHouseInterserverCredential)
	if err != nil {
		t.Fatal(err)
	}
	keeper, err := DeriveClickHouseClusterCredential(root, ClickHouseKeeperCredential)
	if err != nil {
		t.Fatal(err)
	}
	again, err := DeriveClickHouseClusterCredential(root, ClickHouseKeeperCredential)
	if err != nil {
		t.Fatal(err)
	}
	if keeper != again {
		t.Fatal("the same purpose derived two credentials")
	}
	if keeper == interserver {
		t.Fatal("the Keeper identity and the interserver password are the same")
	}
	kafka, err := DeriveKafkaPassword(root, ClickHouseKeeperCredential)
	if err != nil {
		t.Fatal(err)
	}
	if kafka == keeper {
		t.Fatal("a ClickHouse credential equals a Kafka password derived from the same root")
	}
	if _, err := DeriveClickHouseClusterCredential(root, "other"); err == nil {
		t.Fatal("unknown purpose accepted")
	}
}

func TestValidateClickHouseClusterSecretRefusesPlaceholders(t *testing.T) {
	for _, value := range []string{"", "change-me", "abcd", strings.Repeat("zz", 32)} {
		if err := ValidateClickHouseClusterSecret(value); err == nil {
			t.Fatalf("cluster secret %q accepted", value)
		}
	}
	if err := ValidateClickHouseClusterSecret(strings.Repeat("ab", 32)); err != nil {
		t.Fatal(err)
	}
}

func TestClickHouseClusterSecretIsInfraOnly(t *testing.T) {
	if !IsInfraOnlySecret(ClickHouseClusterSecretKey) {
		t.Fatalf("%s must never render into a service env", ClickHouseClusterSecretKey)
	}
	if IsInfraOnlySecret("CLICKHOUSE_PASSWORD") {
		t.Fatal("CLICKHOUSE_PASSWORD is read by services")
	}
}
