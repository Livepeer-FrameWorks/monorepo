package grpcutil

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type identityTestCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newIdentityTestCA(t *testing.T) identityTestCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test internal CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return identityTestCA{cert: cert, key: key}
}

func (ca identityTestCA) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return pool
}

func (ca identityTestCA) leaf(t *testing.T, uris []*url.URL, usages ...x509.ExtKeyUsage) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "foghorn"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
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

func mustIdentityURI(t *testing.T, node, service string) *url.URL {
	t.Helper()
	uri, err := ServiceIdentityURI(node, service)
	if err != nil {
		t.Fatal(err)
	}
	return uri
}

func TestServiceIdentityURIRoundTrips(t *testing.T) {
	uri := mustIdentityURI(t, "regional-eu-1", "foghorn")
	if got := uri.String(); got != "spiffe://frameworks.internal/node/regional-eu-1/service/foghorn" {
		t.Fatalf("identity URI = %q", got)
	}
	for _, bad := range [][2]string{{"", "foghorn"}, {"node", ""}, {"a/b", "foghorn"}, {"node", "fog?horn"}} {
		if _, err := ServiceIdentityURI(bad[0], bad[1]); err == nil {
			t.Fatalf("ServiceIdentityURI(%q, %q) accepted", bad[0], bad[1])
		}
	}
}

func TestVerifyServiceIdentity(t *testing.T) {
	ca := newIdentityTestCA(t)
	identity := []*url.URL{mustIdentityURI(t, "regional-eu-1", "foghorn")}
	now := time.Now()

	good, _ := ca.leaf(t, identity, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
	got, err := VerifyServiceIdentity([]*x509.Certificate{good}, ca.pool(), now)
	if err != nil || got != (ServiceIdentity{NodeID: "regional-eu-1", ServiceType: "foghorn"}) {
		t.Fatalf("verified identity = %+v, %v", got, err)
	}

	if _, err := VerifyServiceIdentity(nil, ca.pool(), now); !errors.Is(err, ErrNoServiceIdentity) {
		t.Fatalf("no certificate: err = %v, want ErrNoServiceIdentity", err)
	}
	legacy, _ := ca.leaf(t, nil, x509.ExtKeyUsageServerAuth)
	if _, err := VerifyServiceIdentity([]*x509.Certificate{legacy}, ca.pool(), now); !errors.Is(err, ErrNoServiceIdentity) {
		t.Fatalf("leaf without identity: err = %v, want ErrNoServiceIdentity", err)
	}

	foreign := newIdentityTestCA(t)
	forged, _ := foreign.leaf(t, identity, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
	if _, err := VerifyServiceIdentity([]*x509.Certificate{forged}, ca.pool(), now); err == nil || errors.Is(err, ErrNoServiceIdentity) {
		t.Fatalf("leaf from another CA: err = %v, want a verification failure", err)
	}
	serverOnly, _ := ca.leaf(t, identity, x509.ExtKeyUsageServerAuth)
	if _, err := VerifyServiceIdentity([]*x509.Certificate{serverOnly}, ca.pool(), now); err == nil || errors.Is(err, ErrNoServiceIdentity) {
		t.Fatalf("server-auth-only leaf: err = %v, want a verification failure", err)
	}
	if _, err := VerifyServiceIdentity([]*x509.Certificate{good}, ca.pool(), now.Add(2*time.Hour)); err == nil {
		t.Fatal("expired leaf verified")
	}
	twice, _ := ca.leaf(t, append(identity, mustIdentityURI(t, "other", "foghorn")), x509.ExtKeyUsageClientAuth)
	if _, err := VerifyServiceIdentity([]*x509.Certificate{twice}, ca.pool(), now); err == nil || errors.Is(err, ErrNoServiceIdentity) {
		t.Fatalf("two identities: err = %v, want refusal", err)
	}
}

func writeIdentityPair(t *testing.T, dir, name string, cert *x509.Certificate, key *ecdsa.PrivateKey) (string, string) {
	t.Helper()
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

// The server requests a certificate without requiring it, so an anonymous
// client and one presenting its leaf both complete the handshake, and the
// server sees the leaf only from the latter.
func TestRequestClientCertServesAnonymousAndIdentifiedClients(t *testing.T) {
	dir := t.TempDir()
	ca := newIdentityTestCA(t)
	serverCert, serverKey := ca.leaf(t, nil, x509.ExtKeyUsageServerAuth)
	serverCertFile, serverKeyFile := writeIdentityPair(t, dir, "server", serverCert, serverKey)
	clientCert, clientKey := ca.leaf(t, []*url.URL{mustIdentityURI(t, "node-a", "foghorn")}, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
	clientCertFile, clientKeyFile := writeIdentityPair(t, dir, "client", clientCert, clientKey)
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	serverTLS, err := buildServerTLSConfig(ServerTLSConfig{CertFile: serverCertFile, KeyFile: serverKeyFile, RequestClientCert: true})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	seen := make(chan []*x509.Certificate, 2)
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			tlsConn := conn.(*tls.Conn)
			if tlsConn.HandshakeContext(context.Background()) == nil {
				seen <- tlsConn.ConnectionState().PeerCertificates
			}
			_ = conn.Close()
		}
	}()

	pool, err := LoadInternalCAPool(caFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		cfg          ClientTLSConfig
		wantIdentity bool
	}{
		{name: "anonymous", cfg: ClientTLSConfig{CACertFile: caFile, ServerName: "foghorn.internal"}},
		{name: "identified", cfg: ClientTLSConfig{CACertFile: caFile, ServerName: "foghorn.internal", CertFile: clientCertFile, KeyFile: clientKeyFile}, wantIdentity: true},
	} {
		clientTLS, _, err := buildClientTLSConfig(tc.cfg)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		conn, err := (&tls.Dialer{Config: clientTLS}).DialContext(context.Background(), "tcp", listener.Addr().String())
		if err != nil {
			t.Fatalf("%s: dial: %v", tc.name, err)
		}
		_ = conn.Close()
		chain := <-seen
		identity, verifyErr := VerifyServiceIdentity(chain, pool, time.Now())
		if tc.wantIdentity && (verifyErr != nil || identity.NodeID != "node-a") {
			t.Fatalf("%s: identity = %+v, %v", tc.name, identity, verifyErr)
		}
		if !tc.wantIdentity && !errors.Is(verifyErr, ErrNoServiceIdentity) {
			t.Fatalf("%s: err = %v, want ErrNoServiceIdentity", tc.name, verifyErr)
		}
	}
}

func TestBuildClientTLSConfigRequiresClientPair(t *testing.T) {
	if _, _, err := buildClientTLSConfig(ClientTLSConfig{ServerName: "x", CertFile: "/a"}); err == nil {
		t.Fatal("client cert without key accepted")
	}
}
