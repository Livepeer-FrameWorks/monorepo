package internalpki

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frameworks/cli/pkg/credentials"
)

func generatedCA(t *testing.T) (env map[string]string, root, intermediate, key string) {
	t.Helper()
	env, err := credentials.GenerateInternalCADeploymentMaterial(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	decode := func(k string) string {
		raw, err := base64.StdEncoding.DecodeString(env[k])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	return env, decode(rootCertB64Key), decode(intermediateCertB64Key), decode(intermediateKeyB64Key)
}

func TestLoadCABundleNeedsNoIntermediateKey(t *testing.T) {
	t.Parallel()
	env, root, intermediate, _ := generatedCA(t)
	delete(env, intermediateKeyB64Key)
	bundle, err := LoadCABundle(env, "")
	if err != nil {
		t.Fatalf("LoadCABundle without the intermediate key: %v", err)
	}
	if bundle != strings.TrimSpace(root)+"\n"+strings.TrimSpace(intermediate)+"\n" {
		t.Fatalf("bundle = %q", bundle)
	}
}

func TestLoadCABundleFromCertificateFiles(t *testing.T) {
	t.Parallel()
	_, root, intermediate, _ := generatedCA(t)
	dir := t.TempDir()
	for name, content := range map[string]string{"root.crt": root, "intermediate.crt": intermediate} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadCABundle(map[string]string{rootCertFileKey: "root.crt", intermediateCertFileKey: "intermediate.crt"}, dir); err != nil {
		t.Fatalf("LoadCABundle from files: %v", err)
	}
}

func TestLoadCABundleRefusesIncompleteOrMissingCertificates(t *testing.T) {
	t.Parallel()
	env, _, _, _ := generatedCA(t)
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no CA":             {map[string]string{"SERVICE_TOKEN": "x"}, "declares no internal CA certificates"},
		"root only":         {map[string]string{rootCertB64Key: env[rootCertB64Key]}, "both the root and the intermediate"},
		"not a certificate": {map[string]string{rootCertB64Key: base64.StdEncoding.EncodeToString([]byte("root")), intermediateCertB64Key: env[intermediateCertB64Key]}, "outside PEM certificate blocks"},
	} {
		if _, err := LoadCABundle(tc.env, ""); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestParsePublicCABundleRejectsKeyMaterialAndNonCertificates(t *testing.T) {
	t.Parallel()
	_, root, intermediate, key := generatedCA(t)
	bundle := root + intermediate
	if certs, err := ParsePublicCABundle([]byte(bundle)); err != nil || len(certs) != 2 {
		t.Fatalf("valid bundle: %d certs, err %v", len(certs), err)
	}
	for name, tc := range map[string]struct {
		data string
		want string
	}{
		"intermediate key appended": {bundle + key, "private key"},
		"PKCS8 key header":          {bundle + "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n", "private key"},
		"other PEM block":           {bundle + "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----\n", `"PUBLIC KEY" PEM block`},
		"trailing text":             {bundle + "SERVICE_TOKEN=x\n", "outside PEM certificate blocks"},
		"empty":                     {"", "no certificates"},
	} {
		if _, err := ParsePublicCABundle([]byte(tc.data)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestWritePublicCABundleWritesOnceAndRefreshesOnRotation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env, _, _, _ := generatedCA(t)
	bundle, err := LoadCABundle(env, "")
	if err != nil {
		t.Fatal(err)
	}
	path, changed, err := WritePublicCABundle("internal-ca.pem", dir, bundle)
	if err != nil || !changed || path != filepath.Join(dir, "internal-ca.pem") {
		t.Fatalf("first write: path %q changed %t err %v", path, changed, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("bundle file mode = %v, want 0644", info.Mode().Perm())
	}
	// The same certificates with different whitespace leave the file alone.
	if _, changed, err = WritePublicCABundle("internal-ca.pem", dir, "\n"+bundle+"\n"); err != nil || changed {
		t.Fatalf("rewrite with the same certificates: changed %t err %v", changed, err)
	}
	rotated, _, _, _ := generatedCA(t)
	rotatedBundle, err := LoadCABundle(rotated, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, changed, err = WritePublicCABundle("internal-ca.pem", dir, rotatedBundle); err != nil || !changed {
		t.Fatalf("write after rotation: changed %t err %v", changed, err)
	}
	got, err := ReadPublicCABundle("internal-ca.pem", dir)
	if err != nil || got != rotatedBundle {
		t.Fatalf("bundle after rotation matches %t, err %v", got == rotatedBundle, err)
	}
}

func TestWritePublicCABundleRefusesKeyMaterial(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, root, intermediate, key := generatedCA(t)
	if _, _, err := WritePublicCABundle("internal-ca.pem", dir, root+intermediate+key); err == nil || !strings.Contains(err.Error(), "private key") {
		t.Fatalf("write with the intermediate key: err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "internal-ca.pem")); !os.IsNotExist(err) {
		t.Fatalf("a refused bundle left a file behind: %v", err)
	}
}

func TestSameCABundleIgnoresOrder(t *testing.T) {
	t.Parallel()
	_, root, intermediate, _ := generatedCA(t)
	same, err := SameCABundle([]byte(root+intermediate), []byte(intermediate+"\n"+root))
	if err != nil || !same {
		t.Fatalf("reordered bundle: same %t err %v", same, err)
	}
	_, otherRoot, otherIntermediate, _ := generatedCA(t)
	if same, err := SameCABundle([]byte(root+intermediate), []byte(otherRoot+otherIntermediate)); err != nil || same {
		t.Fatalf("rotated bundle: same %t err %v", same, err)
	}
}
