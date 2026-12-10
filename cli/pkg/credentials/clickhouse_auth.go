package credentials

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"
)

// ClickHouseClusterSecretKey is the shared secret a replicated ClickHouse
// cluster's internal credentials derive from: the interserver password its
// replicas present when they fetch parts from each other, and the Keeper
// identity the servers authenticate with. Only the CLI holds it.
const ClickHouseClusterSecretKey = "CLICKHOUSE_CLUSTER_SECRET"

// ClickHouse cluster credential purposes for DeriveClickHouseClusterCredential.
const (
	ClickHouseInterserverCredential = "interserver"
	ClickHouseKeeperCredential      = "keeper"
)

// DeriveClickHouseClusterCredential derives one internal ClickHouse cluster
// password from the cluster secret. Every node gets the same value for a
// purpose, and the purposes never share one.
func DeriveClickHouseClusterCredential(rootHex, purpose string) (string, error) {
	root, err := hex.DecodeString(strings.TrimSpace(rootHex))
	if err != nil || len(root) != 32 {
		return "", fmt.Errorf("%s must be 64 hex characters", ClickHouseClusterSecretKey)
	}
	switch purpose {
	case ClickHouseInterserverCredential, ClickHouseKeeperCredential:
	default:
		return "", fmt.Errorf("unknown ClickHouse cluster credential %q", purpose)
	}
	reader := hkdf.New(sha256.New, root, []byte("frameworks-clickhouse-cluster-v1"), []byte(purpose))
	derived := make([]byte, 32)
	if _, err := io.ReadFull(reader, derived); err != nil {
		return "", fmt.Errorf("derive ClickHouse %s credential: %w", purpose, err)
	}
	return hex.EncodeToString(derived), nil
}

// ValidateClickHouseClusterSecret rejects an absent or malformed cluster
// secret for a manifest that declares a replicated ClickHouse.
func ValidateClickHouseClusterSecret(value string) error {
	if isMissing(strings.TrimSpace(value)) {
		return fmt.Errorf("%s is required when the manifest declares replicated ClickHouse nodes; generate it with `frameworks cluster secrets generate-clickhouse-auth --out <file>` and import it into the SOPS-managed shared env", ClickHouseClusterSecretKey)
	}
	if _, err := DeriveClickHouseClusterCredential(value, ClickHouseKeeperCredential); err != nil {
		return err
	}
	return nil
}

// GenerateClickHouseAuthMaterial creates only the ClickHouse cluster secret,
// for securing a deployment whose platform secrets already exist.
func GenerateClickHouseAuthMaterial() (map[string]string, error) {
	value, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("generate %s: %w", ClickHouseClusterSecretKey, err)
	}
	return map[string]string{ClickHouseClusterSecretKey: value}, nil
}
