package federation

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// writeLeafPair issues a leaf from the test CA onto disk, as Privateer writes
// Navigator's leaves: DNS names for the server role, and with a node the
// service identity a peer verifies.
func (p peerTestPKI) writeLeafPair(t *testing.T, dir, name, nodeID string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "foghorn"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"foghorn", "foghorn.internal", "localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if nodeID != "" {
		uri, uriErr := grpcutil.ServiceIdentityURI(nodeID, "foghorn")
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
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

type serviceAuthStream struct {
	grpc.ServerStream
}

func (s serviceAuthStream) Context() context.Context {
	return context.WithValue(s.ServerStream.Context(), ctxkeys.KeyAuthType, "service")
}

// The whole path a federation PeerChannel takes between cells: the receiving
// Foghorn's internal listener requests a client certificate, the dialing cell's
// pool presents its own leaf, and the receiver binds the claimed cluster to the
// node that leaf names. Services without a leaf still connect to the shared
// listener. The PeerChannel handler requires the leaf for every cluster claim.
func TestPeerChannelAuthenticatesOverTheInternalListener(t *testing.T) {
	pki := newPeerTestPKI(t)
	dir := t.TempDir()
	serverCert, serverKey := pki.writeLeafPair(t, dir, "server", "node-a")
	clientCert, clientKey := pki.writeLeafPair(t, dir, "client", "node-x")

	srv, cache := identityServer(t, pki, staticPeerNodes{"node-x": {"cluster-x"}})
	creds, err := grpcutil.ServerTLS(grpcutil.ServerTLSConfig{CertFile: serverCert, KeyFile: serverKey, RequestClientCert: true}, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(creds, grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, serviceAuthStream{ss})
	}))
	foghornfederationpb.RegisterFoghornFederationServer(server, srv)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	send := func(pool *foghornclient.FoghornPool, frame *foghornfederationpb.PeerMessage) error {
		client, err := pool.GetOrCreate("cell-a", listener.Addr().String())
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := foghornPeerChannel(ctx, client)
		if err != nil {
			return err
		}
		if err := stream.Send(frame); err != nil {
			return err
		}
		if err := stream.CloseSend(); err != nil {
			return err
		}
		// The receiver never sends; a channel it accepted ends cleanly.
		if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
			return err
		}
		return nil
	}
	pool := func(cert, key string) *foghornclient.FoghornPool {
		p := foghornclient.NewPool(foghornclient.PoolConfig{
			ServiceToken: "token", Logger: testLogger(), CACertFile: pki.caFile, ServerName: "foghorn.internal",
			ClientCertFile: cert, ClientKeyFile: key,
		})
		t.Cleanup(func() { _ = p.Close() })
		return p
	}

	authenticated := pool(clientCert, clientKey)
	if err := send(authenticated, lifecycleFrame("cluster-b", "forged-over-tls")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("forged cluster_id over mTLS: err = %v, want PermissionDenied", err)
	}
	if err := send(authenticated, lifecycleFrame("cluster-x", "genuine-over-tls")); err != nil {
		t.Fatalf("authenticated channel for the node's cluster: %v", err)
	}
	waitForLive(t, cache, "genuine-over-tls", true)
	waitForLive(t, cache, "forged-over-tls", false)

	// The certificate requirement applies regardless of previous connections.
	anonymous := pool("", "")
	if err := send(anonymous, lifecycleFrame("cluster-x", "anonymous-impersonation")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("anonymous channel for an authenticating cluster: err = %v, want Unauthenticated", err)
	}
	if err := send(anonymous, lifecycleFrame("cluster-b", "anonymous-old-peer")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("anonymous channel for a cluster that never authenticated: err = %v, want Unauthenticated", err)
	}
	waitForLive(t, cache, "anonymous-old-peer", false)
}

func foghornPeerChannel(ctx context.Context, client *foghornclient.GRPCClient) (foghornfederationpb.FoghornFederation_PeerChannelClient, error) {
	return (&foghornPeerClient{client: client}).OpenPeerChannel(ctx)
}

func waitForLive(t *testing.T, cache *RemoteEdgeCache, stream string, want bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		live, err := cache.GetRemoteLiveStream(context.Background(), "tenant-a", stream)
		if err == nil && (live != nil) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stream %s live=%v, want %v (err %v)", stream, live != nil, want, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
