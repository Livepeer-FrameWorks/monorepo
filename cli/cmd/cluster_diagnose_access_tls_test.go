package cmd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fwcfg "frameworks/cli/internal/config"
	fwcredentials "frameworks/cli/internal/credentials"
	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/sops/sopstest"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpccreds "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const diagnosticTLSStop = "test commodore received the diagnostic read"

type diagnosticReadServer struct {
	commodorepb.UnimplementedUserServiceServer
	mu       sync.Mutex
	metadata metadata.MD
	request  *commodorepb.AdminRecordDiagnosticReadRequest
}

func (s *diagnosticReadServer) AdminRecordDiagnosticRead(ctx context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) (*emptypb.Empty, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	s.metadata, s.request = md, req
	s.mu.Unlock()
	return nil, status.Error(codes.FailedPrecondition, diagnosticTLSStop)
}

// internalLeafTLS issues a commodore.internal server certificate from the
// generated internal CA's intermediate, as Navigator does for a service.
func internalLeafTLS(t *testing.T, values map[string]string) *tls.Config {
	t.Helper()
	decode := func(key string) *pem.Block {
		raw, err := base64.StdEncoding.DecodeString(values[key])
		if err != nil {
			t.Fatalf("decode %s: %v", key, err)
		}
		block, _ := pem.Decode(raw)
		if block == nil {
			t.Fatalf("%s holds no PEM block", key)
		}
		return block
	}
	intermediateBlock := decode("NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64")
	intermediate, err := x509.ParseCertificate(intermediateBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	intermediateKey, err := x509.ParseECPrivateKey(decode("NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64").Bytes)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "commodore.internal"},
		DNSNames:     []string{"commodore.internal"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, template, intermediate, &leafKey.PublicKey, intermediateKey)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER, intermediateBlock.Bytes}, PrivateKey: leafKey}},
	}
}

// A released gated diagnose command run from an operator context saved the
// way production's is (internal TLS required, tls_ca_cert empty, a local
// gitops checkout with SOPS secrets and an age key) must verify Commodore's
// internal certificate against the CA in those secrets and send only the
// operator session.
func TestDiagnoseNodeVerifiesInternalTLSFromSOPSSecretsWithoutConfiguredCA(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv(fwcredentials.EnvUserToken, "operator-jwt")
	for _, k := range []string{"FRAMEWORKS_MANIFEST", "FRAMEWORKS_GITOPS_DIR", "FRAMEWORKS_GITHUB_REPO", "SOPS_AGE_KEY_FILE"} {
		t.Setenv(k, "")
	}
	fwcfg.SetRuntimeOverrides(fwcfg.RuntimeOverrides{})
	oldOutput := output
	t.Cleanup(func() { output = oldOutput })

	values, err := credentials.GenerateInternalCADeploymentMaterial(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	service := &diagnosticReadServer{}
	server := grpc.NewServer(grpc.Creds(grpccreds.NewTLS(internalLeafTLS(t, values))))
	commodorepb.RegisterUserServiceServer(server, service)
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		if serveErr := <-serveErrors; serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			t.Error(serveErr)
		}
	})

	clusterDir := filepath.Join(t.TempDir(), "clusters", "production")
	if err = os.MkdirAll(clusterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	secrets := strings.Join([]string{
		"SERVICE_TOKEN=deployment-service-token",
		"NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64=" + values["NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64"],
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64=" + values["NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64"],
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64=" + values["NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64"],
	}, "\n") + "\n"
	ageKey := sopstest.WriteEncryptedDotenv(t, filepath.Join(clusterDir, "production.env"), secrets)
	port := listener.Addr().(*net.TCPAddr).Port
	manifestPath := filepath.Join(clusterDir, "cluster.yaml")
	manifest := fmt.Sprintf(`version: "1"
type: cluster
profile: production
env_files: [production.env]
hosts:
  core-1:
    external_ip: 203.0.113.10
    user: root
    wireguard_ip: 127.0.0.1
services:
  commodore:
    enabled: true
    mode: native
    host: core-1
    grpc_port: %d
`, port)
	if err = os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = fwcfg.Save(fwcfg.Config{
		Current: "production",
		Contexts: map[string]fwcfg.Context{"production": {
			Name:       "production",
			Persona:    fwcfg.PersonaPlatform,
			AccessMode: fwcfg.AccessModeMesh,
			Endpoints:  fwcfg.Endpoints{UseTLS: false, TLSCACert: ""},
			Gitops:     &fwcfg.Gitops{Source: fwcfg.GitopsManifest, ManifestPath: manifestPath, AgeKeyPath: ageKey},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	command := NewRootCmd()
	command.SetArgs([]string{"cluster", "diagnose", "node", "node-1"})
	command.SetOut(&strings.Builder{})
	command.SetErr(&strings.Builder{})
	err = command.Execute()
	if err == nil || !strings.Contains(err.Error(), diagnosticTLSStop) {
		t.Fatalf("cluster diagnose node: err = %v; want the call to reach Commodore over verified internal TLS", err)
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.request.GetKind() != "node" || service.request.GetTargetId() != "node-1" {
		t.Fatalf("diagnostic read = %+v, want kind node for node-1", service.request)
	}
	if got := service.metadata.Get("authorization"); len(got) != 1 || got[0] != "Bearer operator-jwt" {
		t.Fatalf("authorization metadata = %q, want only the operator session", got)
	}
	for key, vals := range service.metadata {
		for _, v := range vals {
			if strings.Contains(v, "deployment-service-token") {
				t.Fatalf("metadata %s carries the deployment service token", key)
			}
		}
	}
}
