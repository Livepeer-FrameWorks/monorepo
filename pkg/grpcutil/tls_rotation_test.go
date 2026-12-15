package grpcutil

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

func (ca identityTestCA) leafUntil(t *testing.T, notAfter time.Time, uris []*url.URL, usages ...x509.ExtKeyUsage) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "foghorn"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
		DNSNames: []string{"foghorn.internal", "localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, URIs: uris,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: usages,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// A client keeps one TLS connection open for as long as the peer answers, and
// a server that verifies the caller's leaf on every call (Foghorn federation)
// sees the leaf of that connection's handshake. Once the leaf file is renewed,
// a call made after the old leaf expired must present the renewed leaf.
func TestClientTLSPresentsRenewedLeafAfterOldLeafExpires(t *testing.T) {
	prev := clientCertRotationCheckInterval
	clientCertRotationCheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { clientCertRotationCheckInterval = prev })

	dir := t.TempDir()
	ca := newIdentityTestCA(t)
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	serverCert, serverKey := ca.leaf(t, nil, x509.ExtKeyUsageServerAuth)
	serverCertFile, serverKeyFile := writeIdentityPair(t, dir, "server", serverCert, serverKey)

	identity := []*url.URL{mustIdentityURI(t, "regional-us-1", "foghorn")}
	shortLived, shortKey := ca.leafUntil(t, time.Now().Add(2*time.Second), identity, x509.ExtKeyUsageClientAuth)
	clientCertFile, clientKeyFile := writeIdentityPair(t, dir, "client", shortLived, shortKey)

	var (
		mu   sync.Mutex
		seen []*big.Int
	)
	roots := ca.pool()
	verifyCaller := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		chain := PeerCertificates(ctx)
		if len(chain) > 0 {
			mu.Lock()
			seen = append(seen, chain[0].SerialNumber)
			mu.Unlock()
		}
		if _, err := VerifyServiceIdentity(chain, roots, time.Now()); err != nil {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		return handler(ctx, req)
	}
	serverCreds, err := ServerTLS(ServerTLSConfig{CertFile: serverCertFile, KeyFile: serverKeyFile, RequestClientCert: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(serverCreds, grpc.ChainUnaryInterceptor(verifyCaller))
	healthpb.RegisterHealthServer(srv, health.NewServer())
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	transport, err := ClientTLS(ClientTLSConfig{CACertFile: caFile, ServerName: "foghorn.internal", CertFile: clientCertFile, KeyFile: clientKeyFile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(lis.Addr().String(), transport, ReplicaClientKeepalive(), grpc.WithIdleTimeout(0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := healthpb.NewHealthClient(conn)

	call := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, callErr := client.Check(ctx, &healthpb.HealthCheckRequest{})
		return callErr
	}
	if err := call(); err != nil {
		t.Fatalf("call with the first leaf: %v", err)
	}

	renewed, renewedKey := ca.leafUntil(t, time.Now().Add(time.Hour), identity, x509.ExtKeyUsageClientAuth)
	writeIdentityPair(t, dir, "client", renewed, renewedKey)
	later := time.Now().Add(time.Second)
	for _, f := range []string{clientCertFile, clientKeyFile} {
		if err := os.Chtimes(f, later, later); err != nil {
			t.Fatal(err)
		}
	}

	time.Sleep(time.Until(shortLived.NotAfter) + 500*time.Millisecond)
	if err := call(); err != nil {
		t.Fatalf("call after the first leaf expired and its file was renewed: %v", err)
	}
	mu.Lock()
	last := seen[len(seen)-1]
	mu.Unlock()
	if last.Cmp(renewed.SerialNumber) != 0 {
		t.Fatalf("server saw leaf serial %s, want renewed serial %s", last, renewed.SerialNumber)
	}
}

// A leaf file can be rewritten with the leaf it already holds (a bootstrap
// reinstall, or a Privateer that writes on every sync). A rewrite that keeps
// the leaf must not retire the connections that presented it, or every
// internal client reconnects whenever the files are touched.
func TestLeafBoundConnSurvivesRewriteOfTheSameLeaf(t *testing.T) {
	dir := t.TempDir()
	ca := newIdentityTestCA(t)
	identity := []*url.URL{mustIdentityURI(t, "regional-us-1", "foghorn")}
	leaf, key := ca.leafUntil(t, time.Now().Add(time.Hour), identity, x509.ExtKeyUsageClientAuth)
	certFile, keyFile := writeIdentityPair(t, dir, "client", leaf, key)

	reloader := &serverCertificateReloader{certFile: certFile, keyFile: keyFile}
	presented, err := reloader.current()
	if err != nil {
		t.Fatal(err)
	}

	client, server := net.Pipe()
	t.Cleanup(func() { _ = server.Close() })
	conn := newLeafBoundConn(client, reloader, presented, 10*time.Millisecond)
	t.Cleanup(func() { _ = conn.Close() })

	writeIdentityPair(t, dir, "client", leaf, key)
	later := time.Now().Add(time.Second)
	for _, f := range []string{certFile, keyFile} {
		if chtimesErr := os.Chtimes(f, later, later); chtimesErr != nil {
			t.Fatal(chtimesErr)
		}
	}

	time.Sleep(200 * time.Millisecond)
	select {
	case <-conn.done:
		t.Fatal("connection closed after its leaf files were rewritten with the same leaf")
	default:
	}
}
