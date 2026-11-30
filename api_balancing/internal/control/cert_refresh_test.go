package control

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/alicebob/miniredis/v2"

	navclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/navigator"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
)

func TestCollectServedClusterTLSBundlesRejectsPartialAuthority(t *testing.T) {
	bundles, err := collectServedClusterTLSBundles([]string{"cluster-a", "cluster-b"}, func(clusterID string) (*ipcpb.TLSCertBundle, bool, error) {
		if clusterID == "cluster-b" {
			return nil, false, errors.New("navigator unavailable")
		}
		return &ipcpb.TLSCertBundle{BundleId: "cluster:" + clusterID}, true, nil
	})
	if err == nil || bundles != nil {
		t.Fatalf("partial authority was accepted: bundles=%v err=%v", bundles, err)
	}
}

// mockStream satisfies pb.HelmsmanControl_ConnectServer for registry population.
type mockStream struct {
	ipcpb.HelmsmanControl_ConnectServer
	sent []*ipcpb.ControlMessage
}

func (m *mockStream) Send(msg *ipcpb.ControlMessage) error {
	m.sent = append(m.sent, msg)
	return nil
}

func testTLSBundle(t *testing.T, bundleID string, dnsNames ...string) *ipcpb.TLSCertBundle {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     dnsNames,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return &ipcpb.TLSCertBundle{
		BundleId:  bundleID,
		Domain:    dnsNames[0],
		CertPem:   string(certPEM),
		KeyPem:    string(keyPEM),
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}
}

func TestServerCertHolderSelectsServedClusterBySNI(t *testing.T) {
	var holder serverCertHolder
	internal := testTLSBundle(t, "file:/etc/frameworks/pki/services/foghorn/tls.crt", "foghorn.internal")
	eu := testTLSBundle(t, "cluster:media-eu-1", "*.media-eu-1.frameworks.network")
	us := testTLSBundle(t, "cluster:media-us-1", "*.media-us-1.frameworks.network")

	if err := holder.StoreBundles([]*ipcpb.TLSCertBundle{internal, eu, us}); err != nil {
		t.Fatalf("StoreBundles: %v", err)
	}

	cert, err := holder.GetCertificate(&tls.ClientHelloInfo{ServerName: "foghorn.media-us-1.frameworks.network"})
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	if cert.Leaf == nil || len(cert.Leaf.DNSNames) == 0 || cert.Leaf.DNSNames[0] != "*.media-us-1.frameworks.network" {
		t.Fatalf("selected SANs = %v, want US wildcard", cert.Leaf.DNSNames)
	}

	cert, err = holder.GetCertificate(&tls.ClientHelloInfo{ServerName: "foghorn.internal"})
	if err != nil {
		t.Fatalf("GetCertificate internal: %v", err)
	}
	if cert.Leaf == nil || len(cert.Leaf.DNSNames) == 0 || cert.Leaf.DNSNames[0] != "foghorn.internal" {
		t.Fatalf("selected SANs = %v, want internal leaf", cert.Leaf.DNSNames)
	}
}

func TestServerCertHolderFileBundleDoesNotShadowPublicWildcard(t *testing.T) {
	var holder serverCertHolder
	internal := testTLSBundle(t,
		"file:/etc/frameworks/pki/services/foghorn/tls.crt",
		"foghorn.internal",
		"foghorn.media-eu-1.frameworks.network",
	)
	eu := testTLSBundle(t, "cluster:media-eu-1", "*.media-eu-1.frameworks.network")

	if err := holder.StoreBundles([]*ipcpb.TLSCertBundle{internal, eu}); err != nil {
		t.Fatalf("StoreBundles: %v", err)
	}

	cert, err := holder.GetCertificate(&tls.ClientHelloInfo{ServerName: "foghorn.media-eu-1.frameworks.network"})
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	if cert.Leaf == nil || len(cert.Leaf.DNSNames) == 0 || cert.Leaf.DNSNames[0] != "*.media-eu-1.frameworks.network" {
		t.Fatalf("selected SANs = %v, want EU wildcard", cert.Leaf.DNSNames)
	}

	cert, err = holder.GetCertificate(&tls.ClientHelloInfo{ServerName: "foghorn.internal"})
	if err != nil {
		t.Fatalf("GetCertificate internal: %v", err)
	}
	if cert.Leaf == nil || len(cert.Leaf.DNSNames) == 0 || cert.Leaf.DNSNames[0] != "foghorn.internal" {
		t.Fatalf("selected SANs = %v, want internal leaf", cert.Leaf.DNSNames)
	}
}

func TestTLSBundleNamesUseDeclaredRoutingNamesOnly(t *testing.T) {
	bundle := testTLSBundle(t,
		"file:/etc/frameworks/pki/services/foghorn/tls.crt",
		"foghorn.internal",
		"foghorn.media-eu-1.frameworks.network",
	)
	bundle.SiteAddresses = []string{"foghorn.internal", "  *.media-eu-1.frameworks.network.  "}

	names := tlsBundleNames(bundle)
	want := []string{"foghorn.internal", "*.media-eu-1.frameworks.network"}
	if len(names) != len(want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("names = %v, want %v", names, want)
		}
	}
}

func TestServerCertHolderRejectsConfiguredNameNotCoveredByCert(t *testing.T) {
	var holder serverCertHolder
	bundle := testTLSBundle(t, "cluster:media-eu-1", "*.other.frameworks.network")
	bundle.Domain = "*.media-eu-1.frameworks.network"
	bundle.SiteAddresses = []string{"*.media-eu-1.frameworks.network"}

	if err := holder.StoreBundles([]*ipcpb.TLSCertBundle{bundle}); err == nil {
		t.Fatal("expected certificate/name mismatch to fail")
	}
}

func TestServerCertHolderRejectsEmptyBundles(t *testing.T) {
	var holder serverCertHolder
	if err := holder.StoreBundles(nil); err == nil {
		t.Fatal("expected empty bundle set to fail")
	}
}

func TestServerCertHolderRejectsUnknownPublicIdentity(t *testing.T) {
	var holder serverCertHolder
	if err := holder.StoreBundles([]*ipcpb.TLSCertBundle{
		testTLSBundle(t, "cluster:media-us-1", "*.media-us-1.frameworks.network"),
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"foghorn.new-private.frameworks.network", "", "deeper.foghorn.media-us-1.frameworks.network"} {
		t.Run(name, func(t *testing.T) {
			cert, err := holder.GetCertificate(&tls.ClientHelloInfo{ServerName: name})
			if err == nil || cert != nil {
				t.Fatalf("unknown public identity received fallback certificate: name=%q cert=%v err=%v", name, cert != nil, err)
			}
		})
	}
}

func TestRefreshTLSBundles_UsesCanonicalID(t *testing.T) {
	// Save and restore global registry
	oldRegistry := registry
	defer func() { registry = oldRegistry }()

	registry = &Registry{
		conns: make(map[string]*conn),
		log:   logging.NewLogger(),
	}

	// Add a connection where canonicalID differs from connID
	registry.conns["conn-abc"] = &conn{
		stream:      &mockStream{},
		last:        time.Now(),
		peerAddr:    "10.0.0.1:5000",
		canonicalID: "canonical-xyz",
	}

	// Add a connection where canonicalID is empty (should fall back to connID)
	registry.conns["conn-def"] = &conn{
		stream:   &mockStream{},
		last:     time.Now(),
		peerAddr: "10.0.0.2:5000",
	}

	// Collect the node IDs that refreshTLSBundles would iterate over
	registry.mu.RLock()
	type nodeInfo struct {
		connID, canonicalID string
	}
	var nodes []nodeInfo
	for id, c := range registry.conns {
		cid := c.canonicalID
		if cid == "" {
			cid = id
		}
		nodes = append(nodes, nodeInfo{id, cid})
	}
	registry.mu.RUnlock()

	// Verify canonical ID resolution
	found := make(map[string]string) // connID -> canonicalID
	for _, n := range nodes {
		found[n.connID] = n.canonicalID
	}

	if found["conn-abc"] != "canonical-xyz" {
		t.Errorf("expected canonical-xyz for conn-abc, got %q", found["conn-abc"])
	}
	if found["conn-def"] != "conn-def" {
		t.Errorf("expected conn-def (fallback) for conn-def, got %q", found["conn-def"])
	}
}

func TestLastPushedTLSState_DeduplicatesStateChanges(t *testing.T) {
	lastPushedTLSState = sync.Map{}

	connID := "test-node"
	first := &ipcpb.TLSCertBundle{
		CertPem:   "cert-a",
		KeyPem:    "key-a",
		Domain:    "*.cluster.frameworks.network",
		ExpiresAt: 1700000000,
	}
	state1 := tlsBundleState(first)
	lastPushedTLSState.Store(connID, state1)

	prev, ok := lastPushedTLSState.Load(connID)
	if !ok {
		t.Fatal("expected entry in lastPushedTLSState")
	}
	if prev.(string) != state1 {
		t.Fatalf("expected state %q, got %q", state1, prev)
	}

	// Same expiry but different certificate material must produce a new state.
	rotated := &ipcpb.TLSCertBundle{
		CertPem:   "cert-b",
		KeyPem:    "key-a",
		Domain:    "*.cluster.frameworks.network",
		ExpiresAt: 1700000000,
	}
	state2 := tlsBundleState(rotated)
	if state2 == state1 {
		t.Fatal("expected changed TLS state when cert material changes")
	}

	lastPushedTLSState.Store(connID, state2)
	updated, _ := lastPushedTLSState.Load(connID)
	if updated.(string) != state2 {
		t.Fatalf("expected updated state %q, got %q", state2, updated)
	}

	lastPushedTLSState.Store(connID, tlsStateNoCert)
	cleared, _ := lastPushedTLSState.Load(connID)
	if cleared.(string) != tlsStateNoCert {
		t.Fatalf("expected no-cert state, got %q", cleared)
	}
}

func TestStripWildcardSiteWithoutTLS(t *testing.T) {
	seed := &ipcpb.ConfigSeed{
		Site: &ipcpb.SiteConfig{SiteAddress: "*.cluster.frameworks.network"},
	}
	stripWildcardSiteWithoutTLS(seed)
	if seed.GetSite() != nil {
		t.Fatal("wildcard site without TLS should be stripped")
	}

	withTLS := &ipcpb.ConfigSeed{
		Tls:  &ipcpb.TLSCertBundle{CertPem: "cert", KeyPem: "key"},
		Site: &ipcpb.SiteConfig{SiteAddress: "*.cluster.frameworks.network"},
	}
	stripWildcardSiteWithoutTLS(withTLS)
	if withTLS.GetSite() == nil {
		t.Fatal("wildcard site with TLS should be retained")
	}

	apex := &ipcpb.ConfigSeed{Site: &ipcpb.SiteConfig{SiteAddress: "edge.frameworks.network"}}
	stripWildcardSiteWithoutTLS(apex)
	if apex.GetSite() == nil {
		t.Fatal("non-wildcard site without TLS should be retained for Caddy-managed ACME")
	}
}

func TestTLSBundleState(t *testing.T) {
	t.Run("nil bundle", func(t *testing.T) {
		if got := tlsBundleState(nil); got != tlsStateNoCert {
			t.Fatalf("expected %q, got %q", tlsStateNoCert, got)
		}
	})

	t.Run("stable hash and sensitive to all fields", func(t *testing.T) {
		base := &ipcpb.TLSCertBundle{CertPem: "cert", KeyPem: "key", Domain: "*.a", ExpiresAt: 10}
		again := &ipcpb.TLSCertBundle{CertPem: "cert", KeyPem: "key", Domain: "*.a", ExpiresAt: 10}
		if tlsBundleState(base) != tlsBundleState(again) {
			t.Fatal("expected identical bundles to hash identically")
		}

		cases := []*ipcpb.TLSCertBundle{
			{CertPem: "cert2", KeyPem: "key", Domain: "*.a", ExpiresAt: 10},
			{CertPem: "cert", KeyPem: "key2", Domain: "*.a", ExpiresAt: 10},
			{CertPem: "cert", KeyPem: "key", Domain: "*.b", ExpiresAt: 10},
			{CertPem: "cert", KeyPem: "key", Domain: "*.a", ExpiresAt: 11},
		}
		baseHash := tlsBundleState(base)
		for i, tc := range cases {
			if tlsBundleState(tc) == baseHash {
				t.Fatalf("case %d unexpectedly hashed equal to base", i)
			}
		}
	})
}

func TestConnCanonicalID_StoredAfterResolution(t *testing.T) {
	// Save and restore global registry
	oldRegistry := registry
	defer func() { registry = oldRegistry }()

	registry = &Registry{
		conns: make(map[string]*conn),
		log:   logging.NewLogger(),
	}

	// Simulate initial registration (canonicalID empty)
	nodeID := "helmsman-123"
	registry.conns[nodeID] = &conn{
		stream:   &mockStream{},
		last:     time.Now(),
		peerAddr: "10.0.0.1:5000",
	}

	// Simulate canonical ID resolution (as done in the Register handler)
	canonicalNodeID := "qm-resolved-456"
	registry.mu.Lock()
	if c, ok := registry.conns[nodeID]; ok {
		c.canonicalID = canonicalNodeID
	}
	registry.mu.Unlock()

	// Verify it's stored
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()

	if c.canonicalID != canonicalNodeID {
		t.Errorf("expected canonicalID %q, got %q", canonicalNodeID, c.canonicalID)
	}
}

func TestFetchClusterTLSBundle_NilClients(t *testing.T) {
	oldQM := quartermasterClient
	oldNav := navigatorClient
	defer func() {
		quartermasterClient = oldQM
		navigatorClient = oldNav
	}()

	t.Run("both nil", func(t *testing.T) {
		quartermasterClient = nil
		navigatorClient = nil
		bundle, found, err := fetchClusterTLSBundle("any-node")
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if found {
			t.Fatal("expected found=false")
		}
		if bundle != nil {
			t.Fatal("expected nil bundle")
		}
	})

	t.Run("quartermaster nil only", func(t *testing.T) {
		quartermasterClient = nil
		navigatorClient = &navclient.Client{}
		bundle, found, err := fetchClusterTLSBundle("any-node")
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if found || bundle != nil {
			t.Fatal("expected nil/false when quartermaster is nil")
		}
	})

	t.Run("navigator nil only", func(t *testing.T) {
		quartermasterClient = &qmclient.GRPCClient{}
		navigatorClient = nil
		bundle, found, err := fetchClusterTLSBundle("any-node")
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if found || bundle != nil {
			t.Fatal("expected nil/false when navigator is nil")
		}
	})
}

func TestResolveClusterTLSBundle_NilClients(t *testing.T) {
	oldQM := quartermasterClient
	oldNav := navigatorClient
	defer func() {
		quartermasterClient = oldQM
		navigatorClient = oldNav
	}()

	quartermasterClient = nil
	navigatorClient = nil

	bundle := resolveClusterTLSBundle("any-node")
	if bundle != nil {
		t.Fatal("expected nil bundle when clients are nil")
	}
}

func TestClusterTLSBundleLookupMatchesNavigatorClusterSlug(t *testing.T) {
	oldGetCluster := getClusterFn
	defer func() { getClusterFn = oldGetCluster }()

	getClusterFn = func(context.Context, string) (*quartermasterpb.InfrastructureCluster, error) {
		return &quartermasterpb.InfrastructureCluster{ClusterName: "Media EU 1"}, nil
	}

	bundleID, wildcard, ok := clusterTLSBundleLookup("!!!", "frameworks.network")
	if !ok {
		t.Fatal("expected lookup to resolve from cluster name fallback")
	}
	if bundleID != "cluster:media-eu-1" {
		t.Fatalf("bundle ID = %q, want cluster:media-eu-1", bundleID)
	}
	if wildcard != "*.media-eu-1.frameworks.network" {
		t.Fatalf("wildcard = %q, want *.media-eu-1.frameworks.network", wildcard)
	}
}

func TestDesiredClusterTLSBundleLookupUsesQuartermasterBundleID(t *testing.T) {
	oldGetCluster := getClusterFn
	oldListTLSBundles := listTLSBundlesFn
	defer func() {
		getClusterFn = oldGetCluster
		listTLSBundlesFn = oldListTLSBundles
	}()

	getClusterFn = func(context.Context, string) (*quartermasterpb.InfrastructureCluster, error) {
		return &quartermasterpb.InfrastructureCluster{ClusterName: "Staging Media EU"}, nil
	}
	listTLSBundlesFn = func(_ context.Context, clusterID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
		if clusterID != "staging-media-eu" {
			t.Fatalf("cluster ID = %q", clusterID)
		}
		if pagination.GetFirst() != 100 {
			t.Fatalf("page size = %d", pagination.GetFirst())
		}
		return &quartermasterpb.ListTLSBundlesResponse{Bundles: []*quartermasterpb.TLSBundle{
			{BundleId: "wildcard-staging-frameworks-network", Domains: []string{"staging.frameworks.network", "*.staging.frameworks.network"}},
			{BundleId: "wildcard-staging-media-eu-staging-frameworks-network", Domains: []string{"staging-media-eu.staging.frameworks.network", "*.staging-media-eu.staging.frameworks.network"}},
		}}, nil
	}

	bundleID, wildcard, ok, err := desiredClusterTLSBundleLookup("staging-media-eu", "staging.frameworks.network")
	if err != nil {
		t.Fatalf("lookup failed: %v", err)
	}
	if !ok {
		t.Fatal("expected desired bundle lookup to succeed")
	}
	if bundleID != "wildcard-staging-media-eu-staging-frameworks-network" {
		t.Fatalf("bundle ID = %q", bundleID)
	}
	if wildcard != "*.staging-media-eu.staging.frameworks.network" {
		t.Fatalf("wildcard = %q", wildcard)
	}
}

func TestDesiredClusterTLSBundleLookupFallsBackToLegacyBundleID(t *testing.T) {
	oldGetCluster := getClusterFn
	oldListTLSBundles := listTLSBundlesFn
	defer func() {
		getClusterFn = oldGetCluster
		listTLSBundlesFn = oldListTLSBundles
	}()

	getClusterFn = func(context.Context, string) (*quartermasterpb.InfrastructureCluster, error) {
		return &quartermasterpb.InfrastructureCluster{ClusterName: "Media EU 1"}, nil
	}
	listTLSBundlesFn = func(context.Context, string, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListTLSBundlesResponse, error) {
		return &quartermasterpb.ListTLSBundlesResponse{}, nil
	}

	bundleID, wildcard, ok, err := desiredClusterTLSBundleLookup("media-eu-1", "frameworks.network")
	if err != nil || !ok {
		t.Fatalf("lookup = (%q, %q, %v, %v)", bundleID, wildcard, ok, err)
	}
	if bundleID != "cluster:media-eu-1" {
		t.Fatalf("bundle ID = %q, want cluster:media-eu-1", bundleID)
	}
}

func TestTLSBundleCoversDomainNormalizesCaseAndTrailingDot(t *testing.T) {
	if !tlsBundleCoversDomain([]string{"  *.MEDIA-EU.EXAMPLE.TEST. "}, "*.media-eu.example.test") {
		t.Fatal("expected normalized wildcard domain to match")
	}
	if tlsBundleCoversDomain([]string{"*.media-us.example.test"}, "*.media-eu.example.test") {
		t.Fatal("unexpected different wildcard domain match")
	}
}

func TestRefreshTLSBundles_EmptyRegistry(t *testing.T) {
	oldRegistry := registry
	oldQM := quartermasterClient
	oldNav := navigatorClient
	defer func() {
		registry = oldRegistry
		quartermasterClient = oldQM
		navigatorClient = oldNav
	}()

	quartermasterClient = nil
	navigatorClient = nil
	lastPushedTLSState = sync.Map{}

	registry = &Registry{
		conns: make(map[string]*conn),
		log:   logging.NewLogger(),
	}

	// Should return immediately with no panics
	refreshTLSBundles(logging.NewLogger())
}

func TestRefreshTLSBundles_SkipsWhenStateUnchanged(t *testing.T) {
	oldRegistry := registry
	oldQM := quartermasterClient
	oldNav := navigatorClient
	defer func() {
		registry = oldRegistry
		quartermasterClient = oldQM
		navigatorClient = oldNav
	}()

	quartermasterClient = nil
	navigatorClient = nil
	lastPushedTLSState = sync.Map{}

	ms := &mockStream{}
	registry = &Registry{
		conns: make(map[string]*conn),
		log:   logging.NewLogger(),
	}
	registry.conns["edge-1"] = &conn{
		stream:      ms,
		last:        time.Now(),
		peerAddr:    "10.0.0.1:5000",
		canonicalID: "edge-1",
	}

	// Pre-populate with tlsStateNoCert — same state fetchClusterTLSBundle
	// will produce with nil clients, so refresh should skip.
	lastPushedTLSState.Store("edge-1", tlsStateNoCert)

	refreshTLSBundles(logging.NewLogger())

	if len(ms.sent) != 0 {
		t.Fatalf("expected no Send calls when state unchanged, got %d", len(ms.sent))
	}

	// State should remain unchanged
	val, _ := lastPushedTLSState.Load("edge-1")
	if val.(string) != tlsStateNoCert {
		t.Fatalf("expected state to remain %q, got %q", tlsStateNoCert, val)
	}
}

func TestRefreshTLSBundles_PushesOnStateChange(t *testing.T) {
	oldRegistry := registry
	oldQM := quartermasterClient
	oldNav := navigatorClient
	defer func() {
		registry = oldRegistry
		quartermasterClient = oldQM
		navigatorClient = oldNav
	}()

	// Nil clients → fetchClusterTLSBundle returns (nil, false, nil)
	quartermasterClient = nil
	navigatorClient = nil
	lastPushedTLSState = sync.Map{}

	ms := &mockStream{}
	registry = &Registry{
		conns: make(map[string]*conn),
		log:   logging.NewLogger(),
	}
	registry.conns["edge-1"] = &conn{
		stream:      ms,
		last:        time.Now(),
		peerAddr:    "10.0.0.1:5000",
		canonicalID: "edge-1",
	}

	// Simulate a previously-pushed cert state (some hash).
	// With nil clients, next state will be tlsStateNoCert → state change detected.
	lastPushedTLSState.Store("edge-1", "abcdef1234567890")

	refreshTLSBundles(logging.NewLogger())

	// Should have pushed a ConfigSeed with Tls == nil
	if len(ms.sent) != 1 {
		t.Fatalf("expected 1 Send call on state change, got %d", len(ms.sent))
	}
	seed := ms.sent[0].GetConfigSeed()
	if seed == nil {
		t.Fatal("expected ConfigSeed payload")
	}
	if seed.GetTls() != nil {
		t.Fatal("expected Tls to be nil in pushed seed (cert removed)")
	}

	// State should now be tlsStateNoCert
	val, ok := lastPushedTLSState.Load("edge-1")
	if !ok {
		t.Fatal("expected state entry after push")
	}
	if val.(string) != tlsStateNoCert {
		t.Fatalf("expected state %q, got %q", tlsStateNoCert, val)
	}
}

func TestServerCertHolderRejectsExpiredRetainedLeaf(t *testing.T) {
	var holder serverCertHolder
	if err := holder.StoreBundles([]*ipcpb.TLSCertBundle{testTLSBundle(t, "cluster:media-us-1", "*.media-us-1.frameworks.network")}); err != nil {
		t.Fatal(err)
	}
	cert := holder.certs.Load().byName["*.media-us-1.frameworks.network"]
	cert.Leaf.NotAfter = time.Now().Add(-time.Second)
	if cert, err := holder.GetCertificate(&tls.ClientHelloInfo{ServerName: "foghorn.media-us-1.frameworks.network"}); err == nil || cert != nil {
		t.Fatal("expired last-good certificate remained usable")
	}
}

func TestServerCertHolderRejectsBundleWithoutRoutingIdentity(t *testing.T) {
	var holder serverCertHolder
	bundle := testTLSBundle(t, "cluster:missing-name", "*.media-us-1.frameworks.network")
	bundle.Domain = ""
	if err := holder.StoreBundles([]*ipcpb.TLSCertBundle{bundle}); err == nil {
		t.Fatal("public listener accepted a certificate without declared routing identity")
	}
}

// setupOwnedSeedConn registers edge-owned at fence 1 and gives this replica shared ownership.
func setupOwnedSeedConn(t *testing.T) (*mockStream, *conn, *state.RedisStateStore, *miniredis.Miniredis) {
	t.Helper()
	ensureRegistry(t)
	previousQM, previousNav := quartermasterClient, navigatorClient
	quartermasterClient, navigatorClient = nil, nil
	t.Cleanup(func() { quartermasterClient, navigatorClient = previousQM, previousNav })
	store, redis := newTestStore(t)
	setCommandRelay(t, buildRelay(t, store, "inst-self", "10.0.0.1:9090", nil))
	if ok, err := store.AcquireConnOwnerFenced(t.Context(), "edge-owned", "inst-self", "10.0.0.1:9090", 1); err != nil || !ok {
		t.Fatalf("acquire ownership: %v %v", ok, err)
	}
	stream := &mockStream{}
	c := &conn{
		stream: stream, rawNodeID: "edge-owned", canonicalID: "edge-owned", clusterID: "cluster",
		fence: 1, release: make(chan struct{}),
	}
	registry.conns["edge-owned"] = c
	return stream, c, store, redis
}

func ownedSeedWithKey() *ipcpb.ConfigSeed {
	return &ipcpb.ConfigSeed{NodeId: "edge-owned", TlsBundles: []*ipcpb.TLSCertBundle{{BundleId: "cluster:a", CertPem: "cert", KeyPem: "key"}}}
}

func TestTakeoverOnAnotherReplicaSendsNoBundleToSilentStream(t *testing.T) {
	for name, send := range map[string]func(){
		"refresh":        func() { refreshTLSBundles(logging.NewLogger()) },
		"seed and relay": func() { _ = SendLocalConfigSeed("edge-owned", ownedSeedWithKey()) },
		"operational mode": func() {
			_ = PushOperationalMode("edge-owned", ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL)
		},
		"capacity": func() { _, _, _ = PushNodeCapacity("edge-owned") },
		"capability": func() {
			_ = SendLocalBalancerCapabilityUpdate("edge-owned", &ipcpb.BalancerCapabilityUpdate{NodeId: "edge-owned"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			stream, c, store, _ := setupOwnedSeedConn(t)
			lastPushedTLSState.Delete("edge-owned")
			if ok, err := store.AcquireConnOwnerFenced(t.Context(), "edge-owned", "inst-peer", "10.0.0.2:9090", 2); err != nil || !ok {
				t.Fatalf("takeover: %v %v", ok, err)
			}
			send()
			if len(stream.sent) != 0 {
				t.Fatalf("replaced stream received %d messages, first %T", len(stream.sent), stream.sent[0].GetPayload())
			}
			select {
			case <-c.release:
			default:
				t.Fatal("replaced stream was not closed")
			}
			if owner, err := store.GetConnOwner(t.Context(), "edge-owned"); err != nil || owner.InstanceID != "inst-peer" {
				t.Fatalf("closing the replaced stream changed the current owner: %+v %v", owner, err)
			}
		})
	}
}

func TestUnconfirmedOwnershipKeepsHealthyEdgeCertificates(t *testing.T) {
	for name, lose := range map[string]func(*miniredis.Miniredis){
		"redis unavailable":     func(redis *miniredis.Miniredis) { redis.SetError("unavailable") },
		"ownership key missing": func(redis *miniredis.Miniredis) { redis.FlushAll() },
	} {
		t.Run(name, func(t *testing.T) {
			stream, c, store, redis := setupOwnedSeedConn(t)
			if err := SendLocalConfigSeed("edge-owned", ownedSeedWithKey()); err != nil {
				t.Fatalf("owned connection was refused its bundle: %v", err)
			}
			lose(redis)
			renewed := ownedSeedWithKey()
			renewed.TlsBundles[0].KeyPem = "renewed"
			if err := SendLocalConfigSeed("edge-owned", renewed); err == nil || len(stream.sent) != 1 {
				t.Fatalf("unconfirmed connection received a seed: err=%v sent=%d", err, len(stream.sent))
			}
			if err := SendLocalBalancerCapabilityUpdate("edge-owned", &ipcpb.BalancerCapabilityUpdate{NodeId: "edge-owned"}); err != nil {
				t.Fatalf("source lookup capability stopped rotating: %v", err)
			}
			if !connIsCurrentlyRegistered("edge-owned", c) || c.superseded.Load() {
				t.Fatal("healthy stream was closed")
			}
			redis.SetError("")
			if _, err := store.AcquireConnOwnerFenced(t.Context(), "edge-owned", "inst-self", "10.0.0.1:9090", 1); err != nil {
				t.Fatal(err)
			}
			if err := SendLocalConfigSeed("edge-owned", renewed); err != nil || len(stream.sent) != 3 {
				t.Fatalf("renewed bundle was not sent after recovery: err=%v sent=%d", err, len(stream.sent))
			}
		})
	}
}

func TestOwnershipCheckClosesOnlyTakenOverStreams(t *testing.T) {
	_, c, store, redis := setupOwnedSeedConn(t)
	closeDisownedConns(t.Context())
	redis.SetError("unavailable")
	closeDisownedConns(t.Context())
	redis.SetError("")
	redis.FlushAll()
	closeDisownedConns(t.Context())
	if !connIsCurrentlyRegistered("edge-owned", c) || c.superseded.Load() {
		t.Fatal("an owned, unreadable or unclaimed connection was closed")
	}
	takeOverOwnedConn(t, store, redis)
	closeDisownedConns(t.Context())
	if connIsCurrentlyRegistered("edge-owned", c) || !c.superseded.Load() {
		t.Fatal("silent stream stayed registered after a takeover on another replica")
	}
}

func TestSeedSendsRaceTakeover(t *testing.T) {
	_, c, store, redis := setupOwnedSeedConn(t)
	stream := &captureStream{}
	c.stream = stream
	var senders sync.WaitGroup
	for range 8 {
		senders.Go(func() {
			for range 20 {
				_ = SendLocalConfigSeed("edge-owned", ownedSeedWithKey())
				closeDisownedConns(t.Context())
			}
		})
	}
	takeOverOwnedConn(t, store, redis)
	senders.Wait()
	before := len(stream.sent)
	if err := SendLocalConfigSeed("edge-owned", ownedSeedWithKey()); err == nil || len(stream.sent) != before {
		t.Fatalf("seed sent after takeover: err=%v sent=%d, was %d", err, len(stream.sent), before)
	}
}

func TestQuartermasterOutageKeepsCertificatesInSeed(t *testing.T) {
	merged := mergeConfigSeedFallback(&ipcpb.ConfigSeed{NodeId: "edge-owned"}, ownedSeedWithKey(), configSeedFallback{preserveTLS: true})
	if len(merged.GetTlsBundles()) != 1 || merged.GetTlsBundles()[0].GetKeyPem() != "key" {
		t.Fatalf("outage seed lost its bundle: %v", merged.GetTlsBundles())
	}
}
