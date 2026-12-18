//go:build ingress_verify

package provisioner

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func writeSelfSignedCert(t *testing.T, dir, name string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The release-pinned Nginx with a TLS site and tenant-alias playback answers
// an origin-IP /health probe on :80 and refuses a handshake without SNI
// without trying to load the tenant-alias catch-all's empty certificate path.
func TestNginxUnknownHostsNeverReachTenantAliasCertificate(t *testing.T) {
	image := os.Getenv("FRAMEWORKS_NGINX_TEST_IMAGE")
	if image == "" {
		t.Fatal("run through make verify-hosted-alias-ingress for the pinned image")
	}
	metadata := nginxDefaultServerFixtureMetadata()
	var nativeVars map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, testRolesDir+"nginx/defaults/main.yml")), &nativeVars); err != nil {
		t.Fatal(err)
	}
	nativeVars["nginx_worker_user"] = "nginx"
	nativeVars["nginx_module_includes"] = []string{}
	nativeVars["nginx_effective_http_include_path"] = "/fixture/sites.conf"
	nativeSiteVars := map[string]any{}
	for k, v := range nativeVars {
		nativeSiteVars[k] = v
	}
	roleVars, err := nginxRoleVars(context.Background(), nilHost(), ServiceConfig{Port: 18090, Metadata: metadata}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("nginxRoleVars: %v", err)
	}
	for k, v := range roleVars {
		nativeSiteVars[k] = v
	}
	nativeSiteVars["nginx_effective_http2_directive_mode"] = "standalone"
	configs := map[string][2]string{
		"docker": {
			renderNginxRootConfig("/fixture/sites.conf"),
			renderNginxConfig(80, normalizeProxySites(metadata, "docker"), tenantAliasPlaybackFromMetadata(metadata)),
		},
		"native": {
			renderRoleTemplate(t, "nginx/templates/nginx.conf.j2", nativeVars),
			renderRoleTemplate(t, "nginx/templates/frameworks.conf.j2", nativeSiteVars),
		},
	}
	for name, config := range configs {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "nginx.conf")
			sites := filepath.Join(dir, "sites.conf")
			tlsRoot := filepath.Join(dir, "tls")
			if err := os.WriteFile(root, []byte(config[0]), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sites, []byte(config[1]), 0o644); err != nil {
				t.Fatal(err)
			}
			writeSelfSignedCert(t, filepath.Join(tlsRoot, "wildcard-example-com"), "bridge.example.com")
			if err := os.MkdirAll(filepath.Join(tlsRoot, "tenant-alias"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tlsRoot, "tenant-alias", "nginx.map"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			container := fmt.Sprintf("fw-nginx-default-%s-%d", name, time.Now().UnixNano())
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			t.Cleanup(func() { _ = exec.Command("docker", "rm", "-fv", container).Run() })
			if out, runErr := exec.CommandContext(ctx, "docker", "run", "-d", "--name", container,
				"--add-host", "host.docker.internal:127.0.0.1",
				"-p", "127.0.0.1::80/tcp", "-p", "127.0.0.1::443/tcp",
				"-v", root+":/etc/nginx/nginx.conf:ro", "-v", sites+":/fixture/sites.conf:ro",
				"-v", tlsRoot+":/etc/frameworks/ingress/tls:ro",
				image).CombinedOutput(); runErr != nil {
				t.Fatalf("docker run: %v\n%s", runErr, out)
			}
			port := func(p string) string {
				out, portErr := exec.CommandContext(ctx, "docker", "port", container, p).CombinedOutput()
				if portErr != nil {
					logs, _ := exec.Command("docker", "logs", container).CombinedOutput()
					t.Fatalf("docker port %s: %v\n%s\n%s", p, portErr, out, logs)
				}
				return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
			}
			plainAddr, tlsAddr := port("80/tcp"), port("443/tcp")

			client := &http.Client{
				Timeout:       2 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			var resp *http.Response
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(250 * time.Millisecond) {
				var getErr error
				resp, getErr = client.Get("http://" + plainAddr + "/health")
				if getErr == nil {
					break
				}
				if time.Now().After(deadline) {
					logs, _ := exec.Command("docker", "logs", container).CombinedOutput()
					t.Fatalf("nginx never answered: %v\n%s", getErr, logs)
				}
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Errorf("origin-IP GET /health = %d (Location %q), want 204", resp.StatusCode, resp.Header.Get("Location"))
			}

			dialer := &net.Dialer{Timeout: 2 * time.Second}
			if conn, dialErr := tls.DialWithDialer(dialer, "tcp", tlsAddr, &tls.Config{InsecureSkipVerify: true}); dialErr == nil {
				_ = conn.Close()
				t.Errorf("handshake without SNI succeeded, want it refused")
			} else if !strings.Contains(dialErr.Error(), "unrecognized name") {
				t.Errorf("handshake without SNI failed with %v, want an unrecognized_name alert", dialErr)
			}
			conn, dialErr := tls.DialWithDialer(dialer, "tcp", tlsAddr, &tls.Config{ServerName: "bridge.example.com", InsecureSkipVerify: true})
			if dialErr != nil {
				t.Fatalf("handshake for the configured site: %v", dialErr)
			}
			if got := conn.ConnectionState().PeerCertificates[0].Subject.CommonName; got != "bridge.example.com" {
				t.Errorf("configured site served certificate %q", got)
			}
			_ = conn.Close()

			time.Sleep(500 * time.Millisecond)
			logs, _ := exec.Command("docker", "logs", container).CombinedOutput()
			if strings.Contains(string(logs), "cannot load certificate") {
				t.Errorf("nginx tried to load a certificate for an unknown name:\n%s", logs)
			}
		})
	}
}
