package cmd

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/internal/internalpki"
	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/sops/sopstest"
	fwssh "frameworks/cli/pkg/ssh"
)

func generatedInternalCA(t *testing.T) (values map[string]string, bundle, key string) {
	t.Helper()
	values, err := credentials.GenerateInternalCADeploymentMaterial(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	decode := func(k string) string {
		raw, err := base64.StdEncoding.DecodeString(values[k])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	bundle = strings.TrimSpace(decode("NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64")) + "\n" + strings.TrimSpace(decode("NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64")) + "\n"
	return values, bundle, decode("NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64")
}

// writeSOPSGitops writes a production cluster manifest whose shared env is a
// SOPS-encrypted file carrying the internal CA, and returns the manifest path
// and the age key file.
func writeSOPSGitops(t *testing.T, values map[string]string, extraManifest string) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "clusters", "production")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var env strings.Builder
	env.WriteString("SERVICE_TOKEN=deployment-service-token\n")
	for _, k := range []string{"NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64", "NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64", "NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64"} {
		env.WriteString(k + "=" + values[k] + "\n")
	}
	ageKey := sopstest.WriteEncryptedDotenv(t, filepath.Join(dir, "production.env"), env.String())
	manifestPath := filepath.Join(dir, "cluster.yaml")
	manifest := "version: \"1\"\ntype: cluster\nprofile: production\nenv_files: [production.env]\n" + extraManifest +
		"hosts:\n  core-1:\n    external_ip: 203.0.113.10\n    user: root\n"
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return manifestPath, ageKey
}

func runWriteInternalCABundle(t *testing.T, manifestPath, ageKey string) string {
	t.Helper()
	command := NewRootCmd()
	var out strings.Builder
	command.SetOut(&out)
	command.SetErr(&out)
	command.SetArgs([]string{"cluster", "secrets", "write-internal-ca-bundle", "--manifest", manifestPath, "--age-key", ageKey})
	if err := command.Execute(); err != nil {
		t.Fatalf("write-internal-ca-bundle: %v\n%s", err, out.String())
	}
	return out.String()
}

func TestWriteInternalCABundleFromSOPSSecrets(t *testing.T) {
	_, _, restore := withTempHomeAndCwd(t)
	defer restore()
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})
	values, bundle, _ := generatedInternalCA(t)
	manifestPath, ageKey := writeSOPSGitops(t, values, "")

	out := runWriteInternalCABundle(t, manifestPath, ageKey)
	written := filepath.Join(filepath.Dir(manifestPath), defaultInternalCABundlePath)
	data, err := os.ReadFile(written)
	if err != nil {
		t.Fatalf("bundle not written: %v\n%s", err, out)
	}
	if string(data) != bundle || strings.Contains(string(data), "PRIVATE KEY") {
		t.Fatalf("bundle content matches %t, carries a key %t", string(data) == bundle, strings.Contains(string(data), "PRIVATE KEY"))
	}
	for _, want := range []string{"internal_ca_bundle: " + defaultInternalCABundlePath, "Commit the bundle"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, []byte(strings.Replace(string(manifest), "env_files:", "internal_ca_bundle: "+defaultInternalCABundlePath+"\nenv_files:", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	out = runWriteInternalCABundle(t, manifestPath, ageKey)
	if !strings.Contains(out, "already holds the current certificates") || strings.Contains(out, "Add `internal_ca_bundle") {
		t.Fatalf("rerun with the bundle declared and current:\n%s", out)
	}
}

func TestRefreshInternalCABundleAfterProvision(t *testing.T) {
	t.Parallel()
	_, bundle, _ := generatedInternalCA(t)
	_, staleBundle, _ := generatedInternalCA(t)
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "cluster.yaml")
	bundlePath := filepath.Join(dir, "internal-ca.pem")
	if err := os.WriteFile(bundlePath, []byte(staleBundle), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := &inventory.Manifest{InternalCABundle: "internal-ca.pem"}
	runtimeData := map[string]any{"internal_pki_bootstrap": &internalPKIBootstrap{CABundlePEM: bundle}}

	var out strings.Builder
	if err := refreshInternalCABundle(&out, manifest, manifestPath, false, runtimeData); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(bundlePath); string(data) != staleBundle || !strings.Contains(out.String(), "does not hold the deployed internal CA") {
		t.Fatalf("GitHub-sourced manifest: file rewritten %t, output %q", string(data) != staleBundle, out.String())
	}

	out.Reset()
	if err := refreshInternalCABundle(&out, manifest, manifestPath, true, runtimeData); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(bundlePath); string(data) != bundle || !strings.Contains(out.String(), "Commit the bundle") {
		t.Fatalf("local manifest: bundle refreshed %t, output %q", string(data) == bundle, out.String())
	}

	out.Reset()
	if err := refreshInternalCABundle(&out, &inventory.Manifest{}, manifestPath, true, runtimeData); err != nil || out.Len() != 0 {
		t.Fatalf("undeclared bundle: err %v, output %q", err, out.String())
	}
}

func TestHostInternalCABundleCheck(t *testing.T) {
	t.Parallel()
	_, bundle, _ := generatedInternalCA(t)
	_, rotated, _ := generatedInternalCA(t)
	dir := t.TempDir()
	hostPath := filepath.Join(dir, "ca.crt")
	local := func() (fwssh.Runner, error) { return fwssh.NewLocalRunner(""), nil }

	if err := os.WriteFile(hostPath, []byte(bundle), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := checkHostInternalCABundle(context.Background(), local, "internal-ca.pem", bundle, hostPath); !r.OK {
		t.Fatalf("matching bundle: %s %s", r.Status, r.Error)
	}
	if err := os.WriteFile(hostPath, []byte(rotated), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := checkHostInternalCABundle(context.Background(), local, "internal-ca.pem", bundle, hostPath); r.OK || !strings.Contains(r.Error, "differs") {
		t.Fatalf("rotated host CA: %s %s", r.Status, r.Error)
	}
	if r := checkHostInternalCABundle(context.Background(), local, "internal-ca.pem", bundle, filepath.Join(dir, "absent.crt")); r.OK || !strings.Contains(r.Error, "missing") {
		t.Fatalf("missing host CA: %s %s", r.Status, r.Error)
	}
}

func TestDoctorInternalCABundleChecks(t *testing.T) {
	t.Parallel()
	_, bundle, key := generatedInternalCA(t)
	dir := t.TempDir()
	manifest := &inventory.Manifest{Profile: "production", Services: map[string]inventory.ServiceConfig{"navigator": {Enabled: true}}}
	targets := []diagnoseHost{{Name: "core-1"}, {Name: "edge-1", Edge: true}}

	checks := doctorInternalCABundleChecks(nil, manifest, dir, targets)
	if len(checks) != 1 {
		t.Fatalf("undeclared bundle: %d checks, want one advisory", len(checks))
	}
	if o := checks[0].run(context.Background()); !o.passed() || o.result.Status != yugabyteLayoutWarning || len(o.steps) == 0 {
		t.Fatalf("undeclared bundle outcome: passed %t status %s steps %d", o.passed(), o.result.Status, len(o.steps))
	}

	manifest.InternalCABundle = "internal-ca.pem"
	if err := os.WriteFile(filepath.Join(dir, "internal-ca.pem"), []byte(bundle+key), 0o644); err != nil {
		t.Fatal(err)
	}
	checks = doctorInternalCABundleChecks(nil, manifest, dir, targets)
	if len(checks) != 1 {
		t.Fatalf("bundle with key material: %d checks", len(checks))
	}
	if o := checks[0].run(context.Background()); o.passed() || !strings.Contains(o.result.Error, "private key") {
		t.Fatalf("bundle with key material: passed %t error %q", o.passed(), o.result.Error)
	}

	if err := os.WriteFile(filepath.Join(dir, "internal-ca.pem"), []byte(bundle), 0o644); err != nil {
		t.Fatal(err)
	}
	checks = doctorInternalCABundleChecks(nil, manifest, dir, targets)
	if len(checks) != 1 || checks[0].name != "Internal CA bundle on core-1" {
		t.Fatalf("valid bundle: checks %v, want one per platform host", checks)
	}

	if checks := doctorInternalCABundleChecks(nil, &inventory.Manifest{Profile: "dev"}, dir, targets); len(checks) != 0 {
		t.Fatalf("dev manifest: %d checks, want none", len(checks))
	}
	if _, err := internalpki.ReadPublicCABundle("internal-ca.pem", dir); err != nil {
		t.Fatal(err)
	}
}
