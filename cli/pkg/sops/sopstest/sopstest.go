// Package sopstest encrypts fixtures with a throwaway age identity so
// tests exercise the real SOPS decryption path without the sops binary.
package sopstest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/getsops/sops/v3"
	"github.com/getsops/sops/v3/aes"
	sopsage "github.com/getsops/sops/v3/age"
	"github.com/getsops/sops/v3/config"
	"github.com/getsops/sops/v3/keyservice"
	"github.com/getsops/sops/v3/stores/dotenv"
	"github.com/getsops/sops/v3/stores/yaml"
	"github.com/getsops/sops/v3/version"
)

// WriteEncryptedDotenv SOPS-encrypts plaintext (KEY=VALUE lines) to path for a
// new age identity and returns the path of that identity's key file.
func WriteEncryptedDotenv(t *testing.T, path, plaintext string) string {
	t.Helper()
	return writeEncrypted(t, path, plaintext, dotenv.NewStore(&config.DotenvStoreConfig{}))
}

// WriteEncryptedYAML writes a YAML fixture and returns the throwaway age key file.
func WriteEncryptedYAML(t *testing.T, path, plaintext string) string {
	t.Helper()
	return writeEncrypted(t, path, plaintext, yaml.NewStore(&config.YAMLStoreConfig{}))
}

func writeEncrypted(t *testing.T, path, plaintext string, store sops.Store) string {
	t.Helper()
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generate age identity: %v", err)
	}
	keyFile := filepath.Join(t.TempDir(), "age-keys.txt")
	if err = os.WriteFile(keyFile, []byte(identity.String()+"\n"), 0o600); err != nil {
		t.Fatalf("write age key: %v", err)
	}
	masterKey, err := sopsage.MasterKeyFromRecipient(identity.Recipient().String())
	if err != nil {
		t.Fatalf("age master key: %v", err)
	}
	branches, err := store.LoadPlainFile([]byte(plaintext))
	if err != nil {
		t.Fatalf("parse SOPS fixture: %v", err)
	}
	tree := sops.Tree{
		Branches: branches,
		Metadata: sops.Metadata{KeyGroups: []sops.KeyGroup{{masterKey}}, Version: version.Version},
	}
	dataKey, errs := tree.GenerateDataKeyWithKeyServices([]keyservice.KeyServiceClient{keyservice.NewLocalClient()})
	if len(errs) > 0 {
		t.Fatalf("generate SOPS data key: %v", errs)
	}
	cipher := aes.NewCipher()
	mac, err := tree.Encrypt(dataKey, cipher)
	if err != nil {
		t.Fatalf("encrypt SOPS fixture: %v", err)
	}
	tree.Metadata.LastModified = time.Now().UTC()
	tree.Metadata.MessageAuthenticationCode, err = cipher.Encrypt(mac, dataKey, tree.Metadata.LastModified.Format(time.RFC3339))
	if err != nil {
		t.Fatalf("encrypt SOPS MAC: %v", err)
	}
	encrypted, err := store.EmitEncryptedFile(tree)
	if err != nil {
		t.Fatalf("emit encrypted fixture: %v", err)
	}
	if err := os.WriteFile(path, encrypted, 0o600); err != nil {
		t.Fatalf("write encrypted fixture: %v", err)
	}
	return keyFile
}
