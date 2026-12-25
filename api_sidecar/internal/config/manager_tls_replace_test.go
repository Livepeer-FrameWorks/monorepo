package config

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// fakeCaddy loads certificate files only when it applies a config. Like Caddy,
// it answers 200 without applying one that equals the running config, unless
// the request says must-revalidate.
type fakeCaddy struct {
	certPath string
	fail     bool
	running  []byte
	serving  string
	applied  int
}

func (f *fakeCaddy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil || f.fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if bytes.Equal(body, f.running) && r.Header.Get("Cache-Control") != "must-revalidate" {
		return
	}
	cert, err := os.ReadFile(f.certPath)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.running, f.serving = body, string(cert)
	f.applied++
}

func startFakeCaddy(t *testing.T) *fakeCaddy {
	t.Helper()
	dir := t.TempDir()
	appconfigtest.Setenv(t, "CADDY_CONFIG_PATH", filepath.Join(t.TempDir(), "Caddyfile"))
	appconfigtest.Setenv(t, "HELMSMAN_TLS_BUNDLE_DIR", dir)
	appconfigtest.Setenv(t, "HELMSMAN_STATE_DIR", t.TempDir())
	appconfigtest.Setenv(t, "CADDY_TLS_GROUP", strconv.Itoa(os.Getgid()))
	caddy := &fakeCaddy{certPath: filepath.Join(dir, "cluster_media-eu-1.crt")}
	srv := httptest.NewServer(caddy)
	t.Cleanup(srv.Close)
	appconfigtest.Setenv(t, "CADDY_ADMIN_URL", srv.URL)
	return caddy
}

func seedWithCert(cert, key string) *ipcpb.ConfigSeed {
	return &ipcpb.ConfigSeed{
		Site: &ipcpb.SiteConfig{EdgeDomain: "edge-eu-1.media-eu-1.frameworks.network"},
		TlsBundles: []*ipcpb.TLSCertBundle{{
			BundleId: "cluster:media-eu-1", CertPem: cert, KeyPem: key,
			SiteAddresses: []string{"*.media-eu-1.frameworks.network"},
		}},
	}
}

func applySeedToCaddy(t *testing.T, m *Manager, seed *ipcpb.ConfigSeed) bool {
	t.Helper()
	changed, results := m.applyTLSBundles(seed.GetTlsBundles())
	if len(results) != 1 || !results[0].Success {
		t.Fatalf("applyTLSBundles results = %#v", results)
	}
	return m.activateCaddy(seed, changed)
}

func TestActivateCaddyServesReplacedCertificate(t *testing.T) {
	caddy := startFakeCaddy(t)
	m := &Manager{logger: logging.NewLogger()}
	if !applySeedToCaddy(t, m, seedWithCert("cert-a", "key-a")) || caddy.serving != "cert-a" {
		t.Fatalf("first activation serves %q, want cert-a", caddy.serving)
	}
	if !applySeedToCaddy(t, m, seedWithCert("cert-b", "key-b")) {
		t.Fatal("activation of the replaced certificate failed")
	}
	if caddy.serving != "cert-b" {
		t.Fatalf("caddy serves %q after a successful activation, want cert-b", caddy.serving)
	}

	// A forced load restarts Caddy's proxies and closes their WebSockets, so
	// the same material is not loaded twice, also not by a restarted Helmsman.
	applied := caddy.applied
	for _, manager := range []*Manager{m, {logger: logging.NewLogger()}} {
		if !applySeedToCaddy(t, manager, seedWithCert("cert-b", "key-b")) {
			t.Fatal("repeated activation failed")
		}
	}
	if caddy.applied != applied {
		t.Fatalf("unchanged certificates were loaded %d more times", caddy.applied-applied)
	}
}

func TestActivateCaddyLoadsCertificateWrittenBeforeRestart(t *testing.T) {
	caddy := startFakeCaddy(t)
	if !applySeedToCaddy(t, &Manager{logger: logging.NewLogger()}, seedWithCert("cert-a", "key-a")) {
		t.Fatal("first activation failed")
	}
	// The files are replaced, but Caddy does not load them before Helmsman ends.
	caddy.fail = true
	if applySeedToCaddy(t, &Manager{logger: logging.NewLogger()}, seedWithCert("cert-b", "key-b")) {
		t.Fatal("a refused load was reported as activated")
	}
	caddy.fail = false
	if !applySeedToCaddy(t, &Manager{logger: logging.NewLogger()}, seedWithCert("cert-b", "key-b")) {
		t.Fatal("activation after the restart failed")
	}
	if caddy.serving != "cert-b" {
		t.Fatalf("caddy serves %q after the restart, want cert-b", caddy.serving)
	}
}
