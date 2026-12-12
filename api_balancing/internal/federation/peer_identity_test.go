package federation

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
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// staticPeerNodes is Quartermaster's node -> served clusters answer.
type staticPeerNodes map[string][]string

func (s staticPeerNodes) ClustersServedByNode(_ context.Context, nodeID string) ([]string, error) {
	clusters, ok := s[nodeID]
	if !ok {
		return nil, nil
	}
	return clusters, nil
}

type peerTestPKI struct {
	caFile string
	ca     *x509.Certificate
	key    *ecdsa.PrivateKey
}

func newPeerTestPKI(t *testing.T) peerTestPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "internal CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return peerTestPKI{caFile: caFile, ca: ca, key: key}
}

// leaf issues a Foghorn leaf as Navigator does; an empty node issues one
// without a service identity, as Navigator did before identities.
func (p peerTestPKI) leaf(t *testing.T, nodeID, service string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: service},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{service + ".internal"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if nodeID != "" {
		uri, uriErr := grpcutil.ServiceIdentityURI(nodeID, service)
		if uriErr != nil {
			t.Fatal(uriErr)
		}
		tmpl.URIs = []*url.URL{uri}
		tmpl.ExtKeyUsage = append(tmpl.ExtKeyUsage, x509.ExtKeyUsageClientAuth)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// peerContext is the stream context of a PeerChannel whose caller presented
// chain over TLS, with the shared service token.
func peerContext(chain ...*x509.Certificate) context.Context {
	return peer.NewContext(serviceAuthContext(), &peer.Peer{AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{PeerCertificates: chain}}})
}

func federationFixtureIdentity(t *testing.T, srv *FederationServer, cluster string) context.Context {
	t.Helper()
	pki := newPeerTestPKI(t)
	const node = "peer-fixture"
	srv.peerIdentity = PeerIdentityConfig{CAFile: pki.caFile, Nodes: staticPeerNodes{node: {cluster}}}
	return peerContext(pki.leaf(t, node, "foghorn"))
}

func lifecycleFrame(claimed, stream string) *foghornfederationpb.PeerMessage {
	return &foghornfederationpb.PeerMessage{ClusterId: claimed, Payload: &foghornfederationpb.PeerMessage_StreamLifecycle{
		StreamLifecycle: &foghornfederationpb.StreamLifecycleEvent{InternalName: stream, TenantId: "tenant-a", ClusterId: claimed, IsLive: true, SourceRevision: 1},
	}}
}

func identityServer(t *testing.T, pki peerTestPKI, nodes staticPeerNodes) (*FederationServer, *RemoteEdgeCache) {
	t.Helper()
	cache, _ := setupTestCache(t)
	srv := NewFederationServer(FederationServerConfig{
		Logger:                   testLogger(),
		ClusterID:                "cluster-a",
		Cache:                    cache,
		PeerManager:              knownPeers{"cluster-b": "", "cluster-x": ""},
		PeerIdentity:             PeerIdentityConfig{CAFile: pki.caFile, Nodes: nodes},
		AllowFederationMutations: true,
	})
	return srv, cache
}

func runPeerChannel(srv *FederationServer, ctx context.Context, frames ...*foghornfederationpb.PeerMessage) error {
	return srv.PeerChannel(&testPeerChannelServerStream{ctx: ctx, messages: frames})
}

// A token holder whose authenticated node serves cluster-x claims cluster-b.
// The channel ends before any frame is applied.
func TestPeerChannelRefusesClusterIDTheAuthenticatedNodeDoesNotServe(t *testing.T) {
	pki := newPeerTestPKI(t)
	srv, cache := identityServer(t, pki, staticPeerNodes{"node-x": {"cluster-x"}, "node-b": {"cluster-b"}})

	err := runPeerChannel(srv, peerContext(pki.leaf(t, "node-x", "foghorn")), lifecycleFrame("cluster-b", "forged"))
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("forged cluster_id: err = %v, want PermissionDenied", err)
	}
	if live, _ := cache.GetRemoteLiveStream(context.Background(), "tenant-a", "forged"); live != nil {
		t.Fatalf("frame from a forged cluster_id was applied: %+v", live)
	}

	// The node's own cluster is accepted and applied.
	if err := runPeerChannel(srv, peerContext(pki.leaf(t, "node-b", "foghorn")), lifecycleFrame("cluster-b", "genuine")); err != nil {
		t.Fatalf("authenticated channel for the node's own cluster refused: %v", err)
	}
	if live, _ := cache.GetRemoteLiveStream(context.Background(), "tenant-a", "genuine"); live == nil || live.ClusterID != "cluster-b" {
		t.Fatalf("authenticated frame was not applied: %+v", live)
	}
}

// A presented identity that does not verify is a refusal, never a fall back
// to the unauthenticated path: another CA, another service, or a node
// Quartermaster cannot place.
func TestPeerChannelRefusesUnverifiableIdentity(t *testing.T) {
	pki := newPeerTestPKI(t)
	foreign := newPeerTestPKI(t)
	srv, cache := identityServer(t, pki, staticPeerNodes{"node-b": {"cluster-b"}})

	for name, leaf := range map[string]*x509.Certificate{
		"foreign CA":    foreign.leaf(t, "node-b", "foghorn"),
		"other service": pki.leaf(t, "node-b", "commodore"),
		"unknown node":  pki.leaf(t, "node-z", "foghorn"),
	} {
		err := runPeerChannel(srv, peerContext(leaf), lifecycleFrame("cluster-b", "s-"+strings.ReplaceAll(name, " ", "-")))
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s: err = %v, want PermissionDenied", name, err)
		}
	}
	for _, stream := range []string{"s-foreign-CA", "s-other-service", "s-unknown-node"} {
		if live, _ := cache.GetRemoteLiveStream(context.Background(), "tenant-a", stream); live != nil {
			t.Fatalf("%s: frame applied from an unverifiable identity", stream)
		}
	}
}

func TestPeerChannelRequiresServiceIdentity(t *testing.T) {
	pki := newPeerTestPKI(t)
	srv, cache := identityServer(t, pki, staticPeerNodes{"node-b": {"cluster-b"}})
	for name, ctx := range map[string]context.Context{
		"missing-leaf": serviceAuthContext(),
		"legacy-leaf":  peerContext(pki.leaf(t, "", "foghorn")),
	} {
		err := runPeerChannel(srv, ctx, lifecycleFrame("cluster-b", name))
		if status.Code(err) != codes.Unauthenticated {
			t.Fatalf("%s: got %v, want Unauthenticated", name, err)
		}
		if live, _ := cache.GetRemoteLiveStream(t.Context(), "tenant-a", name); live != nil {
			t.Fatalf("%s: frame accepted without an authenticated peer", name)
		}
	}
	if err := runPeerChannel(srv, peerContext(pki.leaf(t, "node-b", "foghorn")), lifecycleFrame("cluster-b", "verified")); err != nil {
		t.Fatalf("authenticated channel refused: %v", err)
	}
}

type quartermasterNodesStub struct {
	instances   []*quartermasterpb.ServiceInstance
	assignments map[string][]string
	err         error
	calls       int
}

func (q *quartermasterNodesStub) ListServiceInstances(_ context.Context, clusterID, serviceID, nodeID string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServiceInstancesResponse, error) {
	q.calls++
	if q.err != nil {
		return nil, q.err
	}
	var out []*quartermasterpb.ServiceInstance
	for _, inst := range q.instances {
		if inst.GetServiceId() == serviceID && inst.GetNodeId() == nodeID && (clusterID == "" || inst.GetClusterId() == clusterID) {
			out = append(out, inst)
		}
	}
	return &quartermasterpb.ListServiceInstancesResponse{Instances: out}, nil
}

func (q *quartermasterNodesStub) ListServiceClusterAssignments(_ context.Context, instanceID, _ string) (*quartermasterpb.ListServiceClusterAssignmentsResponse, error) {
	return &quartermasterpb.ListServiceClusterAssignmentsResponse{ClusterIds: q.assignments[instanceID]}, nil
}

// A Foghorn instance registers under its host's infrastructure cluster and is
// assigned to the media clusters it serves; the binding reads the assignments.
func TestQuartermasterPeerNodesReadsAssignmentsNotRegistration(t *testing.T) {
	node := "regional-eu-1"
	qm := &quartermasterNodesStub{
		instances: []*quartermasterpb.ServiceInstance{
			{InstanceId: "inst-running", ServiceId: "foghorn", ClusterId: "regional-eu-primary", NodeId: &node, Status: "running"},
			{InstanceId: "inst-stopped", ServiceId: "foghorn", ClusterId: "regional-eu-primary", NodeId: &node, Status: "stopped"},
		},
		assignments: map[string][]string{"inst-running": {"media-eu-1", "private-1"}, "inst-stopped": {"media-us-1"}},
	}
	nodes := NewQuartermasterPeerNodes(qm)
	now := time.Now()
	nodes.now = func() time.Time { return now }

	clusters, err := nodes.ClustersServedByNode(context.Background(), node)
	if err != nil || strings.Join(clusters, ",") != "media-eu-1,private-1" {
		t.Fatalf("clusters = %v, %v", clusters, err)
	}

	// Quartermaster outage: the last answer stands within the stale window.
	qm.err = errors.New("unavailable")
	now = now.Add(2 * peerNodeClustersFresh)
	if clusters, err := nodes.ClustersServedByNode(context.Background(), node); err != nil || len(clusters) != 2 {
		t.Fatalf("cached answer not served during outage: %v, %v", clusters, err)
	}
	now = now.Add(peerNodeClustersStale)
	if _, err := nodes.ClustersServedByNode(context.Background(), node); err == nil {
		t.Fatal("answer older than the stale window served during an outage")
	}
	if _, err := nodes.ClustersServedByNode(context.Background(), "never-seen"); err == nil {
		t.Fatal("a node never seen was answered during an outage")
	}
}
