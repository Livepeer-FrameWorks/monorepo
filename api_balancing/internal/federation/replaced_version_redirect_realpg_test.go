//go:build schema_verify

package federation

import (
	"context"
	"database/sql"
	"net"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"

	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"

	"google.golang.org/grpc"
)

const redirectTenant = "00000000-0000-4000-8000-0000000000e4"

// insertOriginArtifact writes the origin's own row of a VOD whose storage is
// the cluster storage, as its freeze leaves it: synced with the published key,
// or not stored yet.
func insertOriginArtifact(t *testing.T, conn *sql.DB, hash, storage, key string, synced bool) {
	t.Helper()
	location, syncStatus, size := "local", "pending", sql.NullInt64{}
	if synced {
		location, syncStatus, size = "s3", "synced", sql.NullInt64{Int64: 8192, Valid: true}
	}
	if _, err := conn.ExecContext(context.Background(), `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, internal_name, format, status, storage_location, sync_status,
		 size_bytes, origin_cluster_id, storage_cluster_id, active_object_key, sync_object_key)
		VALUES ($1, 'vod', $2, $8, 'mkv', 'ready', $3, $4, $5, 'cell-eu', $6, NULLIF($7, ''), NULLIF($7, ''))`,
		hash, redirectTenant, location, syncStatus, size, storage, key, "vod+"+hash); err != nil {
		t.Fatal(err)
	}
}

func originServer(conn *sql.DB, identity PeerIdentityConfig) *FederationServer {
	return NewFederationServer(FederationServerConfig{
		Logger: logging.NewLogger(), ClusterID: "cell-eu", DB: conn, AllowFederationMutations: true,
		S3Client:          &fakeS3Client{presignedGETResult: "https://s3.example.com/origin?sig=1"},
		IsServedCluster:   func(clusterID string) bool { return clusterID == "cell-eu" },
		AdvertisedBacking: func(context.Context, string, string) (S3Backing, BackingState) { return S3Backing{}, BackingNone },
		PeerIdentity:      identity,
	})
}

// The origin of a VOD stored in another cluster redirects a peer to that
// cluster, and names the size and version it published once the object is
// stored, so a cell told of a replaced version can decide without a second
// cell. Before the object is stored the redirect names neither.
func TestPrepareArtifactRedirectNamesTheStoredVersion_RealPG(t *testing.T) {
	conn := startFederationRealPG(t)
	srv := originServer(conn, PeerIdentityConfig{})
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	const key = "vod/" + redirectTenant + "/storedforeign0000000000000000001/v2.mkv.att-2"
	insertOriginArtifact(t, conn, "storedforeign0000000000000000001", "cell-st", key, true)
	insertOriginArtifact(t, conn, "unstoredforeign00000000000000001", "cell-st", "", false)

	stored, err := srv.PrepareArtifact(ctx, &foghornfederationpb.PrepareArtifactRequest{
		ArtifactId: "storedforeign0000000000000000001", ArtifactType: "vod", TenantId: redirectTenant,
	})
	if err != nil {
		t.Fatal(err)
	}
	if stored.GetRedirectClusterId() != "cell-st" || stored.GetSizeBytes() != 8192 || stored.GetObjectVersion() != control.ObjectVersion(key) {
		t.Errorf("stored on foreign storage = %+v, want a redirect to cell-st naming 8192 bytes and version %s", stored, control.ObjectVersion(key))
	}
	if stored.GetUrl() != "" {
		t.Errorf("redirect carries a URL %q; the storage cell signs its own", stored.GetUrl())
	}

	unstored, err := srv.PrepareArtifact(ctx, &foghornfederationpb.PrepareArtifactRequest{
		ArtifactId: "unstoredforeign00000000000000001", ArtifactType: "vod", TenantId: redirectTenant,
	})
	if err != nil {
		t.Fatal(err)
	}
	if unstored.GetRedirectClusterId() != "cell-st" || unstored.GetSizeBytes() != 0 || unstored.GetObjectVersion() != "" {
		t.Errorf("not stored yet = %+v, want a redirect to cell-st naming no version", unstored)
	}
}

// The whole path between two cells, each with its own database and service
// certificate: the peer cell's command handler asks the origin over mTLS, the
// origin binds the requesting cluster to the peer's certificate, answers with
// a redirect naming the stored version, and the peer tells its nodes.
func TestReplacedVersionRedirectOverTheFederationListener_RealPG(t *testing.T) {
	originDB, peerDB := startFederationRealPG(t), startFederationRealPG(t)
	const hash = "redirectovertls00000000000000001"
	const key = "vod/" + redirectTenant + "/" + hash + "/v2.mkv.att-2"
	insertOriginArtifact(t, originDB, hash, "cell-st", key, true)

	pki := newPeerTestPKI(t)
	dir := t.TempDir()
	serverCert, serverKey := pki.writeLeafPair(t, dir, "origin", "node-eu")
	peerCert, peerKey := pki.writeLeafPair(t, dir, "peer", "node-us")

	origin := originServer(originDB, PeerIdentityConfig{CAFile: pki.caFile, Nodes: staticPeerNodes{"node-us": {"cell-us"}}})
	creds, err := grpcutil.ServerTLS(grpcutil.ServerTLSConfig{CertFile: serverCert, KeyFile: serverKey, RequestClientCert: true}, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(creds, grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(context.WithValue(ctx, ctxkeys.KeyAuthType, "service"), req)
	}))
	foghornfederationpb.RegisterFoghornFederationServer(server, origin)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	pool := foghornclient.NewPool(foghornclient.PoolConfig{
		ServiceToken: "token", Logger: testLogger(), CACertFile: pki.caFile, ServerName: "foghorn.internal",
		ClientCertFile: peerCert, ClientKeyFile: peerKey,
	})
	t.Cleanup(func() { _ = pool.Close() })

	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	if _, err := foghorndb.New(peerDB).AdoptRemoteArtifact(ctx, foghorndb.AdoptRemoteArtifactParams{
		ArtifactHash: hash, ArtifactType: "vod", TenantID: redirectTenant, InternalName: "vod+" + hash,
		Format: "mkv", SyncStatus: "synced", OriginClusterID: "cell-eu",
	}); err != nil {
		t.Fatal(err)
	}
	var drops []toldDrop
	previous := dropReplacedVersionOnCellNodes
	dropReplacedVersionOnCellNodes = func(_ context.Context, hash, tenantID string, size uint64, objectVersion string) (map[string]error, bool) {
		drops = append(drops, toldDrop{hash, tenantID, objectVersion, size})
		return nil, true
	}
	t.Cleanup(func() { dropReplacedVersionOnCellNodes = previous })
	peerCell := NewFederationServer(FederationServerConfig{
		Logger: logging.NewLogger(), ClusterID: "cell-us", DB: peerDB, AllowFederationMutations: true,
		PeerManager: staticPeers{"cell-eu": listener.Addr().String()},
		FedClient:   NewFederationClient(FederationClientConfig{Pool: pool, Logger: testLogger(), Timeout: 10 * time.Second}),
	})

	version := control.ObjectVersion(key)
	resp, err := peerCell.ForwardArtifactCommand(ctx, &foghornfederationpb.ForwardArtifactCommandRequest{
		Command: ReplacedArtifactVersionCommand, ArtifactHash: hash, TenantId: redirectTenant,
		CurrentSizeBytes: 8192, CurrentObjectVersion: version, SenderClusterId: "cell-eu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetHandled() || resp.GetError() != "" {
		t.Fatalf("command over the federation listener = %+v, want handled", resp)
	}
	if len(drops) != 1 || drops[0] != (toldDrop{hash, redirectTenant, version, 8192}) {
		t.Fatalf("drops = %+v, want %s at 8192 bytes", drops, version)
	}
}
