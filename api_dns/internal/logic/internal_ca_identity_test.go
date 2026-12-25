package logic

import (
	"context"
	"crypto/x509"
	"testing"
	"time"

	"frameworks/api_dns/internal/store"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"google.golang.org/protobuf/types/known/structpb"
)

type leafStore struct {
	fakeInternalCAStore
	leaves map[string]*store.InternalCertificate
}

func (s *leafStore) GetInternalCertificate(_ context.Context, nodeID, serviceType string) (*store.InternalCertificate, error) {
	if leaf, ok := s.leaves[nodeID+"/"+serviceType]; ok {
		return leaf, nil
	}
	return nil, store.ErrNotFound
}

func (s *leafStore) SaveInternalCertificate(_ context.Context, cert *store.InternalCertificate) error {
	if s.leaves == nil {
		s.leaves = make(map[string]*store.InternalCertificate)
	}
	s.leaves[cert.NodeID+"/"+cert.ServiceType] = cert
	return nil
}

var testMachineAddress = "10.88.0.7"

type certSyncQuartermaster struct{ nodeID, clusterID, service string }

func (q certSyncQuartermaster) ValidateBootstrapTokenEx(context.Context, *quartermasterpb.ValidateBootstrapTokenRequest) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
	metadata, err := structpb.NewStruct(map[string]any{"purpose": "cert_sync", "node_id": q.nodeID})
	if err != nil {
		return nil, err
	}
	return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: true, Kind: "infrastructure_node", ClusterId: q.clusterID, Metadata: metadata}, nil
}

func (q certSyncQuartermaster) ListServiceInstances(context.Context, string, string, string, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServiceInstancesResponse, error) {
	return &quartermasterpb.ListServiceInstancesResponse{Instances: []*quartermasterpb.ServiceInstance{{ServiceId: q.service, Status: "running"}}}, nil
}

func (q certSyncQuartermaster) GetNode(context.Context, string) (*quartermasterpb.NodeResponse, error) {
	return &quartermasterpb.NodeResponse{Node: &quartermasterpb.InfrastructureNode{NodeId: q.nodeID, Status: "active", PlatformServices: []string{q.service}, WireguardIp: &testMachineAddress}}, nil
}

func newIdentityCAManager(t *testing.T) (*InternalCAManager, *leafStore, *x509.CertPool) {
	t.Helper()
	rootCertPEM, rootKeyPEM, err := generateSelfSignedCATestCert("root")
	if err != nil {
		t.Fatal(err)
	}
	intermediateCertPEM, intermediateKeyPEM, err := generateSignedCATestCert("intermediate", rootCertPEM, rootKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	leaves := &leafStore{fakeInternalCAStore: fakeInternalCAStore{internalCAs: map[string]*store.InternalCA{
		internalRootRole:         {Role: internalRootRole, CertPEM: rootCertPEM},
		internalIntermediateRole: {Role: internalIntermediateRole, CertPEM: intermediateCertPEM, KeyPEM: intermediateKeyPEM},
	}}}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(rootCertPEM + intermediateCertPEM)) {
		t.Fatal("ca pool")
	}
	qm := certSyncQuartermaster{nodeID: "regional-eu-1", clusterID: "regional-eu-primary", service: "foghorn"}
	return NewInternalCAManager(leaves, qm, nil, "frameworks.network"), leaves, pool
}

// A Foghorn's leaf names the node it was issued to and may authenticate as a
// client, so a peer cell can bind a federation caller to that node.
func TestIssueInternalCertCarriesVerifiableServiceIdentity(t *testing.T) {
	manager, _, pool := newIdentityCAManager(t)
	issued, err := manager.IssueInternalCert(fromMachine(testMachineAddress), "regional-eu-1", "foghorn", "token")
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := parseCertificatePEM(issued.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := grpcutil.VerifyServiceIdentity([]*x509.Certificate{leaf}, pool, time.Now())
	if err != nil {
		t.Fatalf("issued leaf does not carry a verifiable identity: %v", err)
	}
	if identity != (grpcutil.ServiceIdentity{NodeID: "regional-eu-1", ServiceType: "foghorn"}) {
		t.Fatalf("identity = %+v", identity)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "foghorn.internal", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Fatalf("leaf no longer serves as a server certificate: %v", err)
	}
}

// A leaf signed before identities existed is still valid for a day and a half,
// but the next cert sync replaces it so peers can authenticate this node
// without waiting for its renewal.
func TestIssueInternalCertReplacesStoredLeafWithoutIdentity(t *testing.T) {
	manager, leaves, _ := newIdentityCAManager(t)
	legacyPEM, legacyKey, notAfter, err := manager.signInternalLeaf(context.Background(), "foghorn", "regional-eu-primary", "")
	if err != nil {
		t.Fatal(err)
	}
	legacy := &store.InternalCertificate{NodeID: "regional-eu-1", ClusterID: "regional-eu-primary", ServiceType: "foghorn", CertPEM: legacyPEM, KeyPEM: legacyKey, ExpiresAt: notAfter}
	if saveErr := leaves.SaveInternalCertificate(context.Background(), legacy); saveErr != nil {
		t.Fatal(saveErr)
	}

	issued, err := manager.IssueInternalCert(fromMachine(testMachineAddress), "regional-eu-1", "foghorn", "token")
	if err != nil {
		t.Fatal(err)
	}
	if issued.CertPEM == legacyPEM {
		t.Fatal("stored leaf without a service identity was returned instead of re-issued")
	}
	again, err := manager.IssueInternalCert(fromMachine(testMachineAddress), "regional-eu-1", "foghorn", "token")
	if err != nil {
		t.Fatal(err)
	}
	if again.CertPEM != issued.CertPEM {
		t.Fatal("a current leaf with its identity was re-issued on every sync")
	}
}
