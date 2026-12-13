// Navigator double for the stack: the cluster TLS authority Foghorn seeds edges
// from. Production's Navigator obtains each media cluster's wildcard
// certificate from ACME; this one signs it with the slot's stack CA, so every
// edge's Helmsman renders and activates its production Caddyfile exactly as it
// does with an issued certificate.
//
// GetTLSBundle answers a "cluster:<slug>" bundle with a certificate for
// *.<slug>.<STACK_ROOT_DOMAIN>, issued once per slug for the life of the
// process, and every other bundle (platform and tenant certificates) as
// authoritatively absent. ReportConfigSeedApplyResult accepts every ACK. All
// other Navigator RPCs answer Unimplemented: DNS, custom domains and tenant
// aliases have no stack counterpart.
//
// Environment: STACK_NAVIGATOR_LISTEN (default :18011), STACK_CA_CERT and
// STACK_CA_KEY (PEM files), STACK_ROOT_DOMAIN (default frameworks.network).
// With GRPC_TLS_CERT_PATH and GRPC_TLS_KEY_PATH the gRPC listener serves that
// internal-CA leaf, as Navigator's does.
package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	dnspb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/dns"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

type issued struct {
	certPEM, keyPEM string
	expires         time.Time
	version         string
}

type navigator struct {
	dnspb.UnimplementedNavigatorServiceServer
	ca     *x509.Certificate
	caKey  crypto.Signer
	root   string
	mu     sync.Mutex
	issued map[string]issued
}

func (n *navigator) GetTLSBundle(_ context.Context, req *dnspb.GetTLSBundleRequest) (*dnspb.GetTLSBundleResponse, error) {
	id := strings.TrimSpace(req.GetBundleId())
	slug, ok := strings.CutPrefix(id, "cluster:")
	if !ok || !slugPattern.MatchString(slug) {
		log.Printf("GetTLSBundle %q: not found", id)
		return &dnspb.GetTLSBundleResponse{Found: false}, nil
	}
	domain := "*." + slug + "." + n.root
	b, err := n.bundle(domain)
	if err != nil {
		log.Printf("GetTLSBundle %q: %v", id, err)
		return &dnspb.GetTLSBundleResponse{Found: false, Error: err.Error()}, nil
	}
	return &dnspb.GetTLSBundleResponse{
		Found:     true,
		BundleId:  id,
		Domains:   []string{domain},
		CertPem:   b.certPEM,
		KeyPem:    b.keyPEM,
		ExpiresAt: b.expires.Unix(),
		Version:   b.version,
	}, nil
}

func (n *navigator) ReportConfigSeedApplyResult(_ context.Context, req *dnspb.ReportConfigSeedApplyResultRequest) (*dnspb.ReportConfigSeedApplyResultResponse, error) {
	log.Printf("ConfigSeed apply result: node=%s cluster=%s seed=%d success=%t applied=%v failed=%v",
		req.GetNodeId(), req.GetClusterId(), req.GetSeedVersion(), req.GetSuccess(), req.GetAppliedBundleIds(), req.GetFailedBundleIds())
	return &dnspb.ReportConfigSeedApplyResultResponse{Accepted: true}, nil
}

func (n *navigator) bundle(domain string) (issued, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if b, ok := n.issued[domain]; ok {
		return b, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return issued{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return issued{}, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(30 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, n.ca, &key.PublicKey, n.caKey)
	if err != nil {
		return issued{}, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return issued{}, err
	}
	sum := sha256.Sum256(der)
	// The chain carries the CA after the leaf, as an ACME full chain carries
	// its issuer, so a client that pins the stack CA's key (the runner's
	// Chromium) finds it in what Caddy presents.
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: n.ca.Raw})...)
	b := issued{
		certPEM: string(chain),
		keyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		expires: tmpl.NotAfter,
		version: hex.EncodeToString(sum[:8]),
	}
	n.issued[domain] = b
	log.Printf("issued %s (version %s)", domain, b.version)
	return b, nil
}

func loadCA(certFile, keyFile string) (*x509.Certificate, crypto.Signer, error) {
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, nil, err
	}
	ca, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, nil, errors.New("CA key cannot sign")
	}
	return ca, signer, nil
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func main() {
	ca, caKey, err := loadCA(os.Getenv("STACK_CA_CERT"), os.Getenv("STACK_CA_KEY"))
	if err != nil {
		log.Fatalf("load stack CA: %v", err)
	}
	addr := envOr("STACK_NAVIGATOR_LISTEN", ":18011")
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		log.Fatalf("listen %s: %v", addr, err)
	}
	var opts []grpc.ServerOption
	if certFile, keyFile := os.Getenv("GRPC_TLS_CERT_PATH"), os.Getenv("GRPC_TLS_KEY_PATH"); certFile != "" || keyFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			log.Fatalf("load gRPC TLS leaf: %v", err)
		}
		opts = append(opts, grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{pair},
			MinVersion:   tls.VersionTLS12,
		})))
	}
	server := grpc.NewServer(opts...)
	dnspb.RegisterNavigatorServiceServer(server, &navigator{
		ca: ca, caKey: caKey,
		root:   strings.Trim(envOr("STACK_ROOT_DOMAIN", "frameworks.network"), "."),
		issued: map[string]issued{},
	})
	fmt.Printf("stack navigator listening on %s\n", addr)
	log.Fatal(server.Serve(listener))
}
