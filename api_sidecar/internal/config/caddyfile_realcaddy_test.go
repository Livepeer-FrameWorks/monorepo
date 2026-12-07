//go:build caddy_verify

package config

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

const (
	realCaddyEdgeDomain = "edge-node-1.media-test.frameworks.test"
	realCaddyTenantHost = "acme.cdn.frameworks.test"
	realCaddyHealthBody = "helmsman-edge-health"
	// realCaddyMaintenanceBody is the maintenance.html every startRealCaddy
	// dir holds.
	realCaddyMaintenanceBody = "edge-maintenance-page"
)

// An origin-IP TLS client (Navigator's Cloudflare monitor) sends no SNI. The
// Caddyfile Helmsman renders must hand it the certificate that serves the edge
// domain, and its Host header must then reach Helmsman through @edge_health.
// Runs the release-pinned Caddy against the rendered file, for each way the
// edge domain's certificate can be configured.
func TestEdgeCaddyfile_NoSNIHandshake_RealCaddy(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	image := pinnedCaddyImage(t)
	helmsman := startFakeHelmsman(t)

	t.Run("loaded wildcard bundle among several", func(t *testing.T) {
		dir := t.TempDir()
		edgeCert := writeSelfSignedPair(t, dir, "cluster", "*.media-test.frameworks.test")
		tenantCert := writeSelfSignedPair(t, dir, "tenant", realCaddyTenantHost, "*."+realCaddyTenantHost)
		params := realCaddyParams(helmsman, []CaddyfileBundle{
			{SiteAddress: realCaddyTenantHost + " *." + realCaddyTenantHost, TLSCertPath: "/fw/tenant.crt", TLSKeyPath: "/fw/tenant.key"},
			{SiteAddress: "*.media-test.frameworks.test", TLSCertPath: "/fw/cluster.crt", TLSKeyPath: "/fw/cluster.key"},
		})
		addr, _ := startRealCaddy(t, image, dir, params, "")

		leaf, status, body := noSNIGet(t, addr, realCaddyEdgeDomain, "/health")
		if !bytes.Equal(leaf.Raw, edgeCert.Raw) {
			t.Fatalf("no-SNI handshake served %v, want the cluster bundle certificate", leaf.DNSNames)
		}
		if status != http.StatusOK || body != realCaddyHealthBody {
			t.Fatalf("no-SNI GET /health Host %s = %d %q, want 200 %q from Helmsman", realCaddyEdgeDomain, status, body, realCaddyHealthBody)
		}
		if got := sniLeaf(t, addr, realCaddyTenantHost); !bytes.Equal(got.Raw, tenantCert.Raw) {
			t.Fatalf("SNI %s served %v, want the tenant bundle certificate", realCaddyTenantHost, got.DNSNames)
		}
		if got := sniLeaf(t, addr, realCaddyEdgeDomain); !bytes.Equal(got.Raw, edgeCert.Raw) {
			t.Fatalf("SNI %s served %v, want the cluster bundle certificate", realCaddyEdgeDomain, got.DNSNames)
		}
		if _, status, _ := noSNIGet(t, addr, "unknown.example.test", "/health"); status != http.StatusMisdirectedRequest {
			t.Fatalf("no-SNI request for an unserved host = %d, want 421", status)
		}
		// MistServer is down (nothing listens on its upstream), so the
		// request falls through to the maintenance page in MaintenanceRoot.
		if _, status, body := noSNIGet(t, addr, realCaddyEdgeDomain, "/live+stream/index.m3u8"); body != realCaddyMaintenanceBody {
			t.Fatalf("GET with MistServer down = %d %q, want the maintenance page %q", status, body, realCaddyMaintenanceBody)
		}
	})

	// Caddy writes the request URI into both access logs and upstream-error
	// logs; neither may carry the stream key of a WHIP or Matroska publish.
	t.Run("logs redact publishing credentials", func(t *testing.T) {
		dir := t.TempDir()
		writeSelfSignedPair(t, dir, "cluster", "*.media-test.frameworks.test")
		params := realCaddyParams(helmsman, []CaddyfileBundle{
			{SiteAddress: "*.media-test.frameworks.test", TLSCertPath: "/fw/cluster.crt", TLSKeyPath: "/fw/cluster.key"},
		})
		addr, name := startRealCaddy(t, image, dir, params, "")

		const key = "sk_live_realcaddy"
		paths := map[string]string{
			"/webrtc/" + key:           "/webrtc/REDACTED",
			"/" + key + ".mkv":         "/REDACTED.mkv",
			"/view/" + key + ".mkv":    "/view/REDACTED.mkv",
			"/" + key + ".webm":        "/REDACTED.webm",
			"/" + key + "%2Emkv":       "/REDACTED%2Emkv",
			"/view/" + key + "%2Ewebm": "/view/REDACTED%2Ewebm",
			"/%77ebrtc/" + key:         "/%77ebrtc/REDACTED",
			"/webrtc%2F" + key:         "/webrtc%2FREDACTED",
		}
		for path := range paths {
			noSNIGet(t, addr, realCaddyEdgeDomain, path)
		}
		var logs string
		deadline := time.Now().Add(10 * time.Second)
		for {
			logs, _ = dockerpg.CLI("logs", name)
			missing := ""
			for _, want := range paths {
				if !strings.Contains(logs, `"uri":"`+want+`"`) {
					missing = want
				}
			}
			if missing == "" || time.Now().After(deadline) {
				if missing != "" {
					t.Fatalf("caddy logs never recorded %s:\n%s", missing, logs)
				}
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if strings.Contains(logs, key) {
			t.Fatalf("caddy logs carry the stream key:\n%s", logs)
		}
	})

	// The ACME issuer cannot be reached from a test, so the edge domain's
	// managed certificate comes from Caddy's internal issuer instead; both
	// store it under the site address it was obtained for.
	t.Run("managed certificate for the edge domain", func(t *testing.T) {
		dir := t.TempDir()
		tenantCert := writeSelfSignedPair(t, dir, "tenant", realCaddyTenantHost, "*."+realCaddyTenantHost)
		params := realCaddyParams(helmsman, []CaddyfileBundle{
			{SiteAddress: realCaddyTenantHost + " *." + realCaddyTenantHost, TLSCertPath: "/fw/tenant.crt", TLSKeyPath: "/fw/tenant.key"},
			{SiteAddress: realCaddyEdgeDomain},
		})
		addr, _ := startRealCaddy(t, image, dir, params, "local_certs")

		leaf, status, body := noSNIGet(t, addr, realCaddyEdgeDomain, "/health")
		if err := leaf.VerifyHostname(realCaddyEdgeDomain); err != nil {
			t.Fatalf("no-SNI handshake served %v: %v", leaf.DNSNames, err)
		}
		if status != http.StatusOK || body != realCaddyHealthBody {
			t.Fatalf("no-SNI GET /health Host %s = %d %q, want 200 %q from Helmsman", realCaddyEdgeDomain, status, body, realCaddyHealthBody)
		}
		if got := sniLeaf(t, addr, realCaddyTenantHost); !bytes.Equal(got.Raw, tenantCert.Raw) {
			t.Fatalf("SNI %s served %v, want the tenant bundle certificate", realCaddyTenantHost, got.DNSNames)
		}
	})

	t.Run("managed wildcard certificate", func(t *testing.T) {
		dir := t.TempDir()
		params := realCaddyParams(helmsman, []CaddyfileBundle{{SiteAddress: "*.media-test.frameworks.test"}})
		addr, _ := startRealCaddy(t, image, dir, params, "local_certs")

		leaf, status, body := noSNIGet(t, addr, realCaddyEdgeDomain, "/health")
		if err := leaf.VerifyHostname(realCaddyEdgeDomain); err != nil {
			t.Fatalf("no-SNI handshake served %v: %v", leaf.DNSNames, err)
		}
		if status != http.StatusOK || body != realCaddyHealthBody {
			t.Fatalf("no-SNI GET /health Host %s = %d %q, want 200 %q from Helmsman", realCaddyEdgeDomain, status, body, realCaddyHealthBody)
		}
	})
}

func realCaddyParams(helmsmanUpstream string, bundles []CaddyfileBundle) CaddyfileParams {
	return CaddyfileParams{
		Bundles:          bundles,
		CaddyAdminAddr:   "localhost:2019",
		HelmsmanUpstream: helmsmanUpstream,
		ChandlerUpstream: "127.0.0.1:9",
		MistUpstream:     "127.0.0.1:9",
		MaintenanceRoot:  "/fw",
		EdgeDomain:       realCaddyEdgeDomain,
	}
}

// pinnedCaddyImage returns the Caddy image and digest config/infrastructure.yaml
// pins for the release, the version edges install.
func pinnedCaddyImage(t *testing.T) string {
	t.Helper()
	if override := strings.TrimSpace(os.Getenv("FRAMEWORKS_CADDY_TEST_IMAGE")); override != "" {
		return override
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		raw, readErr := os.ReadFile(filepath.Join(dir, "config", "infrastructure.yaml"))
		if readErr == nil {
			image, digest, inCaddy := "", "", false
			for line := range strings.SplitSeq(string(raw), "\n") {
				field := strings.TrimSpace(line)
				if name, ok := strings.CutPrefix(field, "- name:"); ok {
					if inCaddy {
						break
					}
					inCaddy = strings.TrimSpace(name) == "caddy"
					continue
				}
				if !inCaddy {
					continue
				}
				if v, ok := strings.CutPrefix(field, "image:"); ok {
					image = strings.TrimSpace(v)
				}
				if v, ok := strings.CutPrefix(field, "digest:"); ok {
					digest = strings.TrimSpace(v)
				}
			}
			if image == "" || digest == "" {
				t.Fatalf("config/infrastructure.yaml: caddy must declare image and digest")
			}
			return image + "@" + digest
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("config/infrastructure.yaml not found from the test working directory")
		}
		dir = parent
	}
}

// startFakeHelmsman answers /health with a fixed body so a response proves the
// request was routed to the Helmsman upstream. It returns the upstream address
// as the Caddy container reaches it.
func startFakeHelmsman(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/health" || r.Host != realCaddyEdgeDomain {
				http.Error(w, "unexpected request "+r.Host+r.URL.Path, http.StatusTeapot)
				return
			}
			_, _ = io.WriteString(w, realCaddyHealthBody)
		}),
	}
	var wg sync.WaitGroup
	wg.Go(func() { _ = server.Serve(listener) })
	t.Cleanup(func() {
		_ = server.Close()
		wg.Wait()
	})
	return fmt.Sprintf("host.docker.internal:%d", listener.Addr().(*net.TCPAddr).Port)
}

// writeSelfSignedPair writes <dir>/<name>.crt and .key for the given DNS names.
func writeSelfSignedPair(t *testing.T, dir, name string, dnsNames ...string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(30 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err = os.WriteFile(filepath.Join(dir, name+".crt"), certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, name+".key"), keyPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// startRealCaddy runs Caddy on the Caddyfile RenderCaddyfile produces for
// params, with dir mounted at /fw, and returns the published HTTPS address and
// the container name.
// globalOption, when set, is added to the rendered global options block.
func startRealCaddy(t *testing.T, image, dir string, params CaddyfileParams, globalOption string) (string, string) {
	t.Helper()
	rendered, err := RenderCaddyfile(params)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if globalOption != "" {
		rendered = strings.Replace(rendered, "{\n", "{\n\t"+globalOption+"\n", 1)
	}
	if err = os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte(rendered), 0o644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "maintenance.html"), []byte(realCaddyMaintenanceBody), 0o644); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("fw-edge-caddy-sni-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		if t.Failed() {
			logs, logErr := dockerpg.CLI("logs", "--tail", "40", name)
			if logErr != nil {
				logs += logErr.Error()
			}
			t.Logf("rendered Caddyfile:\n%s\ncaddy logs:\n%s", rendered, logs)
		}
		_, _ = dockerpg.CLI("rm", "-fv", name)
	})
	out, err := dockerpg.Run("run", "-d", "--name", name,
		"--add-host", "host.docker.internal:host-gateway",
		"-p", "127.0.0.1::443/tcp",
		"-v", dir+":/fw:ro",
		image, "caddy", "run", "--config", "/fw/Caddyfile", "--adapter", "caddyfile")
	if err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "443/tcp")
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", port)
	deadline := time.Now().Add(60 * time.Second)
	for {
		conn, dialErr := dialTLS(t, addr, realCaddyEdgeDomain)
		if dialErr == nil {
			_ = conn.Close()
			// Helmsman loads this file through Caddy's admin API, which warns on
			// every load when it differs from caddy fmt output.
			if logs, _ := dockerpg.CLI("logs", name); strings.Contains(logs, "input is not formatted") {
				t.Fatalf("rendered Caddyfile is not caddy fmt clean:\n%s", logs)
			}
			return addr, name
		}
		if time.Now().After(deadline) {
			t.Fatalf("caddy never completed a TLS handshake for %s: %v", realCaddyEdgeDomain, dialErr)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// sniLeaf returns the leaf certificate Caddy presents for serverName.
func sniLeaf(t *testing.T, addr, serverName string) *x509.Certificate {
	t.Helper()
	conn, err := dialTLS(t, addr, serverName)
	if err != nil {
		t.Fatalf("TLS handshake with SNI %s: %v", serverName, err)
	}
	defer func() { _ = conn.Close() }()
	return conn.ConnectionState().PeerCertificates[0]
}

// noSNIGet completes a TLS handshake without a server name, then sends one
// HTTP/1.1 GET with the given Host header over that connection. A managed
// certificate can still be in issuance right after start, so a failed
// handshake is retried for a short while.
func noSNIGet(t *testing.T, addr, host, path string) (*x509.Certificate, int, string) {
	t.Helper()
	var conn *tls.Conn
	var err error
	deadline := time.Now().Add(20 * time.Second)
	for {
		conn, err = dialTLS(t, addr, "")
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("TLS handshake without SNI: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if sni := conn.ConnectionState().ServerName; sni != "" {
		t.Fatalf("handshake carried SNI %q", sni)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", path, host); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return conn.ConnectionState().PeerCertificates[0], resp.StatusCode, strings.TrimSpace(string(body))
}

// dialTLS completes one HTTP/1.1 TLS handshake with addr. An empty serverName
// makes crypto/tls omit the server_name extension. The served certificate is
// not verified here; callers inspect it.
func dialTLS(t *testing.T, addr, serverName string) (*tls.Conn, error) {
	t.Helper()
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		Config:    &tls.Config{ServerName: serverName, NextProtos: []string{"http/1.1"}, InsecureSkipVerify: true}, //nolint:gosec // fixture certificates are self-signed
	}
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	return conn.(*tls.Conn), nil
}

// A Mist output whose session the controller stops closes its connection,
// even one idle in Caddy's upstream pool. A publish whose body the client
// streams cannot be replayed, so if Caddy sends it over such a pooled
// connection the publish fails with 502. Every publish route must reach Mist
// over a connection no earlier request used, and the 502 of a publish that
// still fails must record its transport error.
func TestEdgeCaddyfile_PublishAfterPooledReadSurvivesClosingOutput_RealCaddy(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	image := pinnedCaddyImage(t)
	mist := startClosingMist(t)
	dir := t.TempDir()
	writeSelfSignedPair(t, dir, "cluster", "*.media-test.frameworks.test")
	params := realCaddyParams("127.0.0.1:9", []CaddyfileBundle{
		{SiteAddress: "*.media-test.frameworks.test", TLSCertPath: "/fw/cluster.crt", TLSKeyPath: "/fw/cluster.key"},
	})
	params.MistUpstream = mist.upstream
	addr, name := startRealCaddy(t, image, dir, params, "")
	client := h2Client(addr)

	for _, tc := range []struct {
		name, read, method, publish string
	}{
		{"Matroska PUT under /view", "/view/hls/vod+old/index.m3u8", http.MethodPut, "/view/sk_live_rc.mkv"},
		{"Matroska POST on the site root", "/hls/vod+old/index.m3u8", http.MethodPost, "/sk_live_rc.mkv"},
		{"WHIP offer on the site root", "/hls/vod+old/index.m3u8", http.MethodPost, "/webrtc/sk_live_rc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, _ := h2Do(t, client, http.MethodGet, tc.read, nil); status != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", tc.read, status)
			}
			// Let the read's connection settle idle in Caddy's pool.
			time.Sleep(200 * time.Millisecond)
			status, body := h2Do(t, client, tc.method, tc.publish, streamedBody(64<<10))
			if status != http.StatusOK || body != closingMistAccepted {
				t.Fatalf("%s %s after a pooled read = %d %q, want 200 %q from Mist", tc.method, tc.publish, status, body, closingMistAccepted)
			}
		})
	}

	t.Run("a failed publish logs its transport error", func(t *testing.T) {
		if status, _ := h2Do(t, client, http.MethodPut, "/view/sk_live_rc_fail.mkv", streamedBody(64<<10)); status != http.StatusBadGateway {
			t.Fatalf("PUT that Mist drops = %d, want 502", status)
		}
		var logs string
		deadline := time.Now().Add(10 * time.Second)
		for {
			logs, _ = dockerpg.CLI("logs", name)
			if strings.Contains(logs, `"logger":"http.log.error`) || time.Now().After(deadline) {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		var found bool
		for line := range strings.SplitSeq(logs, "\n") {
			if strings.Contains(line, `"logger":"http.log.error`) && strings.Contains(line, `"status":502`) && strings.Contains(line, `"uri":"/view/REDACTED.mkv"`) {
				found = true
				t.Logf("handler error log: %s", line)
			}
		}
		if !found {
			t.Fatalf("caddy logged no handler error for the 502 publish:\n%s", logs)
		}
		if strings.Contains(logs, "sk_live_rc") {
			t.Fatalf("caddy logs carry the stream key:\n%s", logs)
		}
	})
}

const closingMistAccepted = "push-accepted"

type closingMist struct{ upstream string }

// startClosingMist answers reads with keep-alive and accepts a request with a
// body only on a connection that served nothing before it. On a connection an
// earlier request used, it reads part of the body and closes, the way a Mist
// output that its controller is shutting down drops the connection. A path
// containing "_fail" is dropped on any connection.
func startClosingMist(t *testing.T) closingMist {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			wg.Go(func() { serveClosingMistConn(conn) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	return closingMist{upstream: fmt.Sprintf("host.docker.internal:%d", listener.Addr().(*net.TCPAddr).Port)}
}

func serveClosingMistConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for served := 0; ; served++ {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		switch req.Method {
		case http.MethodGet, http.MethodHead:
			const playlist = "#EXTM3U\n"
			if _, err = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/vnd.apple.mpegurl\r\nContent-Length: %d\r\n\r\n%s", len(playlist), playlist); err != nil {
				return
			}
		default:
			if served > 0 || strings.Contains(req.URL.Path, "_fail") {
				_, _ = io.CopyN(io.Discard, req.Body, 4096)
				return
			}
			if _, err = io.Copy(io.Discard, req.Body); err != nil {
				return
			}
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(closingMistAccepted), closingMistAccepted)
			return
		}
	}
}

// h2Client speaks HTTP/2 to the Caddy at addr for any host, like the curl and
// browser publishers do.
func h2Client(addr string) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // fixture certificates are self-signed
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, addr)
			},
		},
	}
}

func h2Do(t *testing.T, client *http.Client, method, path string, body io.Reader) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "https://"+realCaddyEdgeDomain+path, body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ProtoMajor != 2 {
		t.Fatalf("%s %s used %s, want HTTP/2", method, path, resp.Proto)
	}
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(raw))
}

// A site address names the host a site answers, not the interface Caddy
// listens on: the metrics site of an edge whose admin API is on a socket must
// listen on loopback alone, or every interface serves its metrics.
func TestEdgeCaddyfile_MetricsSiteListensOnLoopbackOnly_RealCaddy(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	image := pinnedCaddyImage(t)
	dir := t.TempDir()
	params := realCaddyParams("127.0.0.1:9", []CaddyfileBundle{{SiteAddress: realCaddyEdgeDomain}})
	params.CaddyAdminAddr = "unix//run/caddy/admin.sock|0660"
	params.MetricsListen = "127.0.0.1:2019"
	rendered, err := RenderCaddyfile(params)
	if err != nil {
		t.Fatalf("RenderCaddyfile: %v", err)
	}
	if err = os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte(rendered), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := dockerpg.Run("run", "--rm", "-v", dir+":/fw:ro", image,
		"caddy", "adapt", "--config", "/fw/Caddyfile", "--adapter", "caddyfile")
	if err != nil {
		t.Fatalf("caddy adapt: %v\n%s\nrendered Caddyfile:\n%s", err, out, rendered)
	}
	var adapted struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Listen []string `json:"listen"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err = json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &adapted); err != nil {
		t.Fatalf("caddy adapt output: %v\n%s", err, out)
	}
	found := false
	for name, server := range adapted.Apps.HTTP.Servers {
		for _, listen := range server.Listen {
			if !strings.HasSuffix(listen, ":2019") {
				continue
			}
			found = true
			if listen != "127.0.0.1:2019" {
				t.Errorf("server %s listens on %q, want 127.0.0.1:2019 only", name, listen)
			}
		}
	}
	if !found {
		t.Fatalf("no server listens on port 2019:\n%s", out)
	}
}

// streamedBody returns a body of size bytes with no known length, so it
// reaches Caddy as a stream it cannot replay.
func streamedBody(size int) io.Reader {
	reader, writer := io.Pipe()
	go func() {
		chunk := bytes.Repeat([]byte{0x1a}, 4096)
		for written := 0; written < size; written += len(chunk) {
			if _, err := writer.Write(chunk); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
		_ = writer.Close()
	}()
	return reader
}
