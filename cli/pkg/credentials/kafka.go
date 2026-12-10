package credentials

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"
)

// KafkaSCRAMRootSecretKey is the shared secret every Kafka SASL credential
// derives from: each service principal's SCRAM password, the inter-broker
// principal's and the controller principal's. Only the CLI holds it; a
// service receives the password of its own principal.
const KafkaSCRAMRootSecretKey = "KAFKA_SCRAM_ROOT_SECRET"

// DeriveKafkaPassword derives the SASL password of one Kafka principal from
// the root secret. Every broker, controller and client the CLI renders for
// that principal gets the same value, and two principals never share one.
func DeriveKafkaPassword(rootHex, principal string) (string, error) {
	root, err := hex.DecodeString(strings.TrimSpace(rootHex))
	if err != nil || len(root) != 32 {
		return "", fmt.Errorf("%s must be 64 hex characters", KafkaSCRAMRootSecretKey)
	}
	principal = strings.TrimSpace(principal)
	if principal == "" {
		return "", fmt.Errorf("kafka principal is empty")
	}
	reader := hkdf.New(sha256.New, root, []byte("frameworks-kafka-scram-v1"), []byte(principal))
	derived := make([]byte, 32)
	if _, err := io.ReadFull(reader, derived); err != nil {
		return "", fmt.Errorf("derive kafka password for %q: %w", principal, err)
	}
	return hex.EncodeToString(derived), nil
}

// ValidateKafkaSCRAMRootSecret rejects an absent or malformed root secret for
// a manifest that declares Kafka.
func ValidateKafkaSCRAMRootSecret(value string) error {
	if isMissing(strings.TrimSpace(value)) {
		return fmt.Errorf("%s is required when the manifest declares Kafka; generate it with `frameworks cluster secrets generate-kafka-auth --out <file>` and import it into the SOPS-managed shared env", KafkaSCRAMRootSecretKey)
	}
	if _, err := DeriveKafkaPassword(value, "validate"); err != nil {
		return err
	}
	return nil
}

// GenerateKafkaAuthMaterial creates only the Kafka SCRAM root secret, for
// enabling Kafka authentication on a deployment whose platform secrets already
// exist.
func GenerateKafkaAuthMaterial() (map[string]string, error) {
	value, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("generate %s: %w", KafkaSCRAMRootSecretKey, err)
	}
	return map[string]string{KafkaSCRAMRootSecretKey: value}, nil
}
