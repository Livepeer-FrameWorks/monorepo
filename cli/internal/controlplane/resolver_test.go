package controlplane

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fwcfg "frameworks/cli/internal/config"
	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/sops/sopstest"
)

func TestResolveGRPCLocalUsesSavedEndpoint(t *testing.T) {
	t.Parallel()
	ctx := fwcfg.Context{
		Name:       "local",
		AccessMode: fwcfg.AccessModeLocal,
		Endpoints:  fwcfg.DefaultEndpoints(),
	}

	ep, err := ResolveGRPC(context.Background(), ctx, "quartermaster")
	if err != nil {
		t.Fatalf("ResolveGRPC: %v", err)
	}
	if ep.Address != "localhost:19002" {
		t.Fatalf("Address = %q, want localhost:19002", ep.Address)
	}
}

func TestResolveGRPCMeshUsesManifestWireGuardAddress(t *testing.T) {
	withEmptyConfig(t)
	manifestPath := writeManifest(t, `
version: v1
type: cluster
profile: development
root_domain: example.test
hosts:
  core-1:
    external_ip: 203.0.113.10
    user: root
    wireguard_ip: 10.88.0.10
services:
  quartermaster:
    enabled: true
    mode: native
    host: core-1
    grpc_port: 19902
`)
	ctx := fwcfg.Context{
		Name:       "platform",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeMesh,
		Gitops: &fwcfg.Gitops{
			Source:       fwcfg.GitopsManifest,
			ManifestPath: manifestPath,
		},
	}

	ep, err := ResolveGRPC(context.Background(), ctx, "quartermaster")
	if err != nil {
		t.Fatalf("ResolveGRPC: %v", err)
	}
	if ep.Address != "10.88.0.10:19902" {
		t.Fatalf("Address = %q, want 10.88.0.10:19902", ep.Address)
	}
}

func TestResolveGRPCMeshListsEveryControlPlaneReplica(t *testing.T) {
	withEmptyConfig(t)
	manifestPath := writeManifest(t, `
version: v1
type: cluster
profile: development
root_domain: example.test
hosts:
  core-1:
    external_ip: 203.0.113.10
    user: root
    wireguard_ip: 10.88.0.10
  core-2:
    external_ip: 203.0.113.11
    user: root
    wireguard_ip: 10.88.0.11
services:
  quartermaster:
    enabled: true
    mode: native
    hosts: [core-1, core-2]
  commodore:
    enabled: true
    mode: native
    hosts: [core-1, core-2]
  navigator:
    enabled: true
    mode: native
    hosts: [core-1, core-2]
`)
	ctx := fwcfg.Context{
		Name:       "platform",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeMesh,
		Gitops:     &fwcfg.Gitops{Source: fwcfg.GitopsManifest, ManifestPath: manifestPath},
	}
	resolver := NewResolver(ctx)
	t.Cleanup(resolver.Close)

	for service, want := range map[string]string{
		"quartermaster": "10.88.0.10:19002,10.88.0.11:19002",
		"commodore":     "10.88.0.10:19001,10.88.0.11:19001",
		// Navigator's client dials one address, so it gets the first host.
		"navigator": "10.88.0.10:18011",
	} {
		ep, err := resolver.ResolveGRPC(context.Background(), service)
		if err != nil {
			t.Fatalf("ResolveGRPC(%s): %v", service, err)
		}
		if ep.Address != want {
			t.Fatalf("ResolveGRPC(%s).Address = %q, want %q", service, ep.Address, want)
		}
	}
}

func TestResolveGRPCEntryMeshDialsNamedCellEntry(t *testing.T) {
	withEmptyConfig(t)
	manifestPath := writeManifest(t, `
version: v1
type: cluster
profile: production
root_domain: example.test
hosts:
  regional-eu-1:
    external_ip: 203.0.113.10
    user: root
    wireguard_ip: 10.88.0.10
  regional-us-1:
    external_ip: 203.0.113.20
    user: root
    wireguard_ip: 10.88.0.20
services:
  foghorn-eu:
    enabled: true
    deploy: foghorn
    host: regional-eu-1
  foghorn-us:
    enabled: true
    deploy: foghorn
    host: regional-us-1
`)
	ctx := fwcfg.Context{
		Name:       "platform",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeMesh,
		Endpoints:  fwcfg.Endpoints{AllowInsecure: true},
		Gitops:     &fwcfg.Gitops{Source: fwcfg.GitopsManifest, ManifestPath: manifestPath},
	}
	resolver := NewResolver(ctx)
	t.Cleanup(resolver.Close)

	manifest, err := resolver.Manifest(context.Background())
	if err != nil || manifest == nil || manifest.Services["foghorn-us"].Deploy != "foghorn" {
		t.Fatalf("Manifest() = %v, %v; want the context manifest", manifest, err)
	}
	ep, err := resolver.ResolveGRPCEntry(context.Background(), "foghorn", "foghorn-us")
	if err != nil {
		t.Fatalf("ResolveGRPCEntry: %v", err)
	}
	if !strings.HasPrefix(ep.Address, "10.88.0.20:") {
		t.Fatalf("Address = %q, want the foghorn-us host", ep.Address)
	}
}

func TestResolveGRPCEntryRefusesSavedOverride(t *testing.T) {
	t.Parallel()
	ctx := fwcfg.Context{
		Name:       "platform",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeSSH,
		Endpoints:  fwcfg.Endpoints{FoghornGRPCAddr: "foghorn.example.test:18019", UseTLS: true},
	}
	resolver := NewResolver(ctx)
	t.Cleanup(resolver.Close)
	if _, err := resolver.ResolveGRPCEntry(context.Background(), "foghorn", "foghorn-eu"); err == nil || !strings.Contains(err.Error(), "foghorn-eu") {
		t.Fatalf("ResolveGRPCEntry err = %v, want refusal naming the entry", err)
	}
	if _, err := resolver.ResolveGRPC(context.Background(), "foghorn"); err != nil {
		t.Fatalf("ResolveGRPC with a saved override: %v", err)
	}
}

func TestResolverManifestIsNilForLocalAccess(t *testing.T) {
	t.Parallel()
	resolver := NewResolver(fwcfg.Context{Name: "local", AccessMode: fwcfg.AccessModeLocal, Endpoints: fwcfg.DefaultEndpoints()})
	manifest, err := resolver.Manifest(context.Background())
	if err != nil || manifest != nil {
		t.Fatalf("Manifest() = %v, %v; want nil for local access", manifest, err)
	}
}

func TestResolveGRPCMeshRequiresWireGuardAddress(t *testing.T) {
	withEmptyConfig(t)
	manifestPath := writeManifest(t, `
version: v1
type: cluster
profile: development
root_domain: example.test
hosts:
  core-1:
    external_ip: 203.0.113.10
    user: root
services:
  quartermaster:
    enabled: true
    mode: native
    host: core-1
    grpc_port: 19902
`)
	ctx := fwcfg.Context{
		Name:       "platform",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeMesh,
		Gitops: &fwcfg.Gitops{
			Source:       fwcfg.GitopsManifest,
			ManifestPath: manifestPath,
		},
	}

	_, err := ResolveGRPC(context.Background(), ctx, "quartermaster")
	if err == nil {
		t.Fatal("ResolveGRPC succeeded without wireguard_ip; want mesh address error")
	}
}

func TestResolveGRPCSSHRejectsNonPlatformPersona(t *testing.T) {
	t.Parallel()
	ctx := fwcfg.Context{
		Name:       "selfhosted",
		Persona:    fwcfg.PersonaSelfHosted,
		AccessMode: fwcfg.AccessModeSSH,
	}

	_, err := ResolveGRPC(context.Background(), ctx, "quartermaster")
	if err == nil {
		t.Fatal("ResolveGRPC succeeded; want persona error")
	}
}

func TestResolveGRPCSSHOverrideRequiresExplicitTransport(t *testing.T) {
	t.Parallel()

	for _, addr := range []string{
		"quartermaster.internal:19002",
		"10.88.0.10:19002",
		"quartermaster:19002",
		"203.0.113.10:19002",
	} {
		addr := addr
		t.Run(addr, func(t *testing.T) {
			t.Parallel()
			ctx := fwcfg.Context{
				Name:       "platform",
				Persona:    fwcfg.PersonaPlatform,
				AccessMode: fwcfg.AccessModeSSH,
				Endpoints: fwcfg.Endpoints{
					QuartermasterGRPCAddr: addr,
				},
			}

			_, err := ResolveGRPC(context.Background(), ctx, "quartermaster")
			if err == nil {
				t.Fatal("ResolveGRPC succeeded without explicit transport; want error")
			}
			if !strings.Contains(err.Error(), "--tls") || !strings.Contains(err.Error(), "--allow-insecure") {
				t.Fatalf("error = %q, want transport guidance", err)
			}
		})
	}
}

func TestResolveGRPCSSHOverrideHonorsUseTLSForServiceName(t *testing.T) {
	t.Parallel()
	ctx := fwcfg.Context{
		Name:       "platform",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeSSH,
		Endpoints: fwcfg.Endpoints{
			QuartermasterGRPCAddr: "quartermaster:19002",
			UseTLS:                true,
		},
	}

	ep, err := ResolveGRPC(context.Background(), ctx, "quartermaster")
	if err != nil {
		t.Fatalf("ResolveGRPC: %v", err)
	}
	if ep.AllowInsecure {
		t.Fatal("AllowInsecure = true, want false when use_tls is explicit")
	}
}

func TestSavedEndpointTLSPropagatesCustomCA(t *testing.T) {
	t.Parallel()
	ctx := fwcfg.Context{
		Endpoints: fwcfg.Endpoints{
			UseTLS:    true,
			TLSCACert: "/tmp/frameworks-ca.crt",
		},
	}
	ep, err := savedEndpoint(ctx, "quartermaster.internal:19002")
	if err != nil {
		t.Fatalf("savedEndpoint: %v", err)
	}
	if ep.AllowInsecure {
		t.Fatal("AllowInsecure = true, want verified TLS")
	}
	if ep.CACertFile != "/tmp/frameworks-ca.crt" {
		t.Fatalf("CACertFile = %q", ep.CACertFile)
	}
}

func TestManifestTransportPolicy(t *testing.T) {
	t.Parallel()
	production := &inventory.Manifest{Profile: "production"}
	development := &inventory.Manifest{Profile: "development"}
	if manifestAllowsInsecureGRPC(fwcfg.Context{}, production) {
		t.Fatal("production manifest selected plaintext gRPC")
	}
	if !manifestAllowsInsecureGRPC(fwcfg.Context{}, development) {
		t.Fatal("development manifest did not select plaintext gRPC")
	}
	if manifestAllowsInsecureGRPC(fwcfg.Context{Endpoints: fwcfg.Endpoints{UseTLS: true}}, development) {
		t.Fatal("explicit TLS did not override development plaintext default")
	}
	if !manifestAllowsInsecureGRPC(fwcfg.Context{Endpoints: fwcfg.Endpoints{AllowInsecure: true}}, production) {
		t.Fatal("explicit plaintext did not override production TLS default")
	}
}

// internalCAEnv returns a generated internal CA's shared-env values and its
// public verify bundle.
func internalCAEnv(t *testing.T) (map[string]string, string) {
	t.Helper()
	values, err := credentials.GenerateInternalCADeploymentMaterial(time.Now())
	if err != nil {
		t.Fatalf("generate internal CA: %v", err)
	}
	decode := func(key string) string {
		raw, err := base64.StdEncoding.DecodeString(values[key])
		if err != nil {
			t.Fatalf("decode %s: %v", key, err)
		}
		return strings.TrimSpace(string(raw))
	}
	bundle := decode("NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64") + "\n" + decode("NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64") + "\n"
	return values, bundle
}

func dotenv(values map[string]string, keys ...string) string {
	var b strings.Builder
	for _, key := range keys {
		b.WriteString(key + "=" + values[key] + "\n")
	}
	return b.String()
}

func TestManifestTLSRootsPrefersContextCAFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, bundle := internalCAEnv(t)
	if err := os.WriteFile(filepath.Join(dir, "internal-ca.pem"), []byte(bundle), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{
		ctxCfg:       fwcfg.Context{Auth: fwcfg.Auth{JWT: "operator-jwt"}, Endpoints: fwcfg.Endpoints{UseTLS: true, TLSCACert: "/public/internal-ca.pem"}},
		manifest:     &inventory.Manifest{Profile: "production", InternalCABundle: "internal-ca.pem", EnvFiles: []string{"missing-secrets.env"}},
		manifestPath: filepath.Join(dir, "cluster.yaml"),
	}
	caFile, caPEM, err := r.manifestTLSRoots()
	if err != nil || caFile != "/public/internal-ca.pem" || caPEM != "" {
		t.Fatalf("roots = file %q, inline %t, err %v; want the context's tls_ca_cert", caFile, caPEM != "", err)
	}
}

// The manifest's public bundle needs no shared env: the env file named here
// does not exist, so reading it would fail the resolution.
func TestManifestTLSRootsUsesManifestBundleWithoutSecrets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, bundle := internalCAEnv(t)
	if err := os.WriteFile(filepath.Join(dir, "internal-ca.pem"), []byte(bundle), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{
		ctxCfg:       fwcfg.Context{Name: "production", Auth: fwcfg.Auth{JWT: "operator-jwt"}},
		manifest:     &inventory.Manifest{Profile: "production", InternalCABundle: "internal-ca.pem", EnvFiles: []string{"missing-secrets.env"}},
		manifestPath: filepath.Join(dir, "cluster.yaml"),
	}
	caFile, caPEM, err := r.manifestTLSRoots()
	if err != nil || caFile != "" || caPEM != bundle {
		t.Fatalf("roots = file %q, inline %q, err %v; want the manifest bundle", caFile, caPEM, err)
	}
}

func TestManifestTLSRootsRejectsBundleWithPrivateKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	values, bundle := internalCAEnv(t)
	key, err := base64.StdEncoding.DecodeString(values["NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64"])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "internal-ca.pem"), []byte(bundle+string(key)), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{
		ctxCfg:       fwcfg.Context{Name: "production"},
		manifest:     &inventory.Manifest{Profile: "production", InternalCABundle: "internal-ca.pem"},
		manifestPath: filepath.Join(dir, "cluster.yaml"),
	}
	if _, _, err := r.manifestTLSRoots(); err == nil || !strings.Contains(err.Error(), "private key") {
		t.Fatalf("bundle carrying the intermediate key: err = %v, want a private key refusal", err)
	}
}

// An operator JWT context with neither tls_ca_cert nor internal_ca_bundle
// verifies against the CA certificates in the SOPS-encrypted shared env. The
// env carries no intermediate key: verification must not need it.
func TestOperatorTLSRootsFromSOPSSharedEnvWithoutIntermediateKey(t *testing.T) {
	withEmptyConfig(t)
	values, bundle := internalCAEnv(t)
	values["SERVICE_TOKEN"] = "deployment-service-token"
	dir := t.TempDir()
	ageKey := sopstest.WriteEncryptedDotenv(t, filepath.Join(dir, "production.env"),
		dotenv(values, "SERVICE_TOKEN", "NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64", "NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64"))
	manifestPath := filepath.Join(dir, "cluster.yaml")
	if err := os.WriteFile(manifestPath, []byte(`
version: v1
type: cluster
profile: production
env_files: [production.env]
hosts:
  core-1:
    external_ip: 203.0.113.10
    user: root
    wireguard_ip: 10.88.0.10
services:
  commodore:
    enabled: true
    mode: native
    host: core-1
    grpc_port: 19001
`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := fwcfg.Context{
		Name:       "production",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeMesh,
		Auth:       fwcfg.Auth{JWT: "operator-jwt"},
		Gitops:     &fwcfg.Gitops{Source: fwcfg.GitopsManifest, ManifestPath: manifestPath, AgeKeyPath: ageKey},
	}
	ep, err := ResolveGRPC(context.Background(), ctx, "commodore")
	if err != nil {
		t.Fatalf("ResolveGRPC for an operator context without a configured CA: %v", err)
	}
	defer ep.Cleanup()
	if ep.AllowInsecure || ep.ServerName != "commodore.internal" || ep.CACertFile != "" || ep.CACertPEM != bundle {
		t.Fatalf("endpoint = insecure %t, server name %q, CA file %q, CA bundle matches %t; want TLS against the shared env's CA", ep.AllowInsecure, ep.ServerName, ep.CACertFile, ep.CACertPEM == bundle)
	}
}

func TestManifestTLSRootsNamesEverySourceWhenNoneIsSet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shared.env"), []byte("SERVICE_TOKEN=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{
		ctxCfg:       fwcfg.Context{Name: "production"},
		manifest:     &inventory.Manifest{Profile: "production", EnvFiles: []string{"shared.env"}},
		manifestPath: filepath.Join(dir, "cluster.yaml"),
	}
	_, _, err := r.manifestTLSRoots()
	for _, want := range []string{"tls_ca_cert", "internal_ca_bundle", "shared env"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to name %s", err, want)
		}
	}
}

func TestResolveGRPCSSHOverrideHonorsUseTLSForFQDN(t *testing.T) {
	t.Parallel()
	ctx := fwcfg.Context{
		Name:       "platform",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeSSH,
		Endpoints: fwcfg.Endpoints{
			QuartermasterGRPCAddr: "quartermaster.internal:19002",
			UseTLS:                true,
		},
	}

	ep, err := ResolveGRPC(context.Background(), ctx, "quartermaster")
	if err != nil {
		t.Fatalf("ResolveGRPC: %v", err)
	}
	if ep.AllowInsecure {
		t.Fatal("AllowInsecure = true, want false when use_tls is explicit")
	}
}

func TestResolveGRPCSSHOverrideHonorsAllowInsecureForFQDN(t *testing.T) {
	t.Parallel()
	ctx := fwcfg.Context{
		Name:       "platform",
		Persona:    fwcfg.PersonaPlatform,
		AccessMode: fwcfg.AccessModeSSH,
		Endpoints: fwcfg.Endpoints{
			QuartermasterGRPCAddr: "quartermaster.internal:19002",
			AllowInsecure:         true,
		},
	}

	ep, err := ResolveGRPC(context.Background(), ctx, "quartermaster")
	if err != nil {
		t.Fatalf("ResolveGRPC: %v", err)
	}
	if ep.Address != "quartermaster.internal:19002" {
		t.Fatalf("Address = %q, want override", ep.Address)
	}
	if !ep.AllowInsecure {
		t.Fatal("AllowInsecure = false, want true when allow_insecure is explicit")
	}
}

func withEmptyConfig(t *testing.T) {
	t.Helper()
	prev := fwcfg.GetRuntimeOverrides()
	path := filepath.Join(t.TempDir(), "config.yaml")
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{ConfigPath: path, ConfigPathExplicit: true})
	t.Cleanup(func() { fwcfg.SetRuntimeOverrides(prev) })
}

func writeManifest(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return path
}
