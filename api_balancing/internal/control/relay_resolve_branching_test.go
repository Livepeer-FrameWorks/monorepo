package control

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/protobuf/proto"
)

// fileArtifactRows builds the 13-column row fillFileArtifactResolve scans.
func fileArtifactRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"s3_url", "size_bytes", "format", "dtsh_synced", "stream_internal_name",
		"sync_status", "origin_cluster_id", "storage_cluster_id", "tenant_id", "artifact_type",
		"active_dtsh_key", "durable_backend_local", "media_key",
	})
}

// TestFillFileArtifactResolve pins the synced-vs-fallback decision tree: only a
// row whose bytes are durably synced to S3 may serve a presigned media URL; a
// stale/pending sync must fall through to peer-relay rather than hand back the
// (possibly stale) upload. Missing rows are a silent 404, not an error.
func TestFillFileArtifactResolve(t *testing.T) {
	ctx := context.Background()
	log := logging.NewLogger()

	t.Run("nil DB errors", func(t *testing.T) {
		prev := db
		db = nil
		t.Cleanup(func() { db = prev })
		resp := &ipcpb.RelayResolveResponse{}
		fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h"}, resp, "node-1", log)
		if resp.GetError() == "" {
			t.Fatal("nil DB must set an error")
		}
	})

	t.Run("no row is silent not-found", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").WillReturnError(sql.ErrNoRows)
		resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
		fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod"}, resp, "node-1", log)
		if resp.GetError() != "" {
			t.Fatalf("missing row must not error, got %q", resp.GetError())
		}
		if resp.GetState() != ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING {
			t.Fatalf("state must stay source-missing, got %s", resp.GetState())
		}
	})

	t.Run("db error sets error", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").WillReturnError(sql.ErrConnDone)
		resp := &ipcpb.RelayResolveResponse{}
		fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod"}, resp, "node-1", log)
		if resp.GetError() == "" {
			t.Fatal("db error must set an error")
		}
	})

	t.Run("synced row serves presigned media", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		// The requesting node is a platform/shared edge: no tenant, on a cluster THIS Foghorn operates → entitled.
		sm := freshStateManager(t)
		sm.SetNodeInfo("node-1", "n", true, nil, nil, "", "", nil)
		sm.SetNodeConnectionInfo(context.Background(), "node-1", "127.0.0.1", "", "platform-eu", nil)
		AddPlatformSharedCluster("platform-eu")
		mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").
			WillReturnRows(fileArtifactRows().AddRow(
				"s3://bucket/key.mp4", int64(1234), "mp4", false, "stream1",
				"synced", "", "", "t1", "vod", "", true, ""))
		resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
		fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod"}, resp, "node-1", log)
		if resp.GetState() != ipcpb.AssetState_ASSET_STATE_PLAYABLE {
			t.Fatalf("synced row must be playable, got %s err=%q", resp.GetState(), resp.GetError())
		}
		if resp.GetMediaPresignedUrl() == "" {
			t.Fatal("synced row must mint a media presigned URL")
		}
		if resp.GetExpectedSizeBytes() != 1234 || resp.GetContentType() != "video/mp4" {
			t.Fatalf("size/content-type not populated: size=%d ct=%q", resp.GetExpectedSizeBytes(), resp.GetContentType())
		}
		if resp.GetCurrentSizeBytes() != 1234 {
			t.Fatalf("current size = %d, want 1234", resp.GetCurrentSizeBytes())
		}
	})

	t.Run("dedicated node is denied another tenant's artifact (no presigned URL leak)", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		// The requesting node is DEDICATED to tenant-a; the artifact belongs to tenant-b.
		sm := freshStateManager(t)
		sm.SetNodeInfo("byoc-a-node", "n", true, nil, nil, "", "", nil)
		sm.SetNodeConnectionInfo(context.Background(), "byoc-a-node", "127.0.0.1", "tenant-a", "", nil)
		mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").
			WillReturnRows(fileArtifactRows().AddRow(
				"s3://bucket/key.mp4", int64(1234), "mp4", false, "stream1",
				"synced", "", "", "tenant-b", "vod", "", true, ""))
		resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
		fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod"}, resp, "byoc-a-node", log)
		if resp.GetMediaPresignedUrl() != "" || resp.GetCurrentSizeBytes() != 0 {
			t.Fatal("a tenant-a node must NOT receive a presigned URL or any fact of a tenant-b artifact")
		}
		if resp.GetState() != ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING {
			t.Fatalf("cross-tenant request must stay source-missing, got %s", resp.GetState())
		}
	})

	t.Run("unsynced row falls through to peer relay (and 404s without a local origin)", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		entitlePlatformNode(t, "node-1")
		// Artifact row present but sync_status is pending: must NOT serve the s3_url.
		mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").
			WillReturnRows(fileArtifactRows().AddRow(
				"s3://bucket/key.mp4", int64(1234), "mp4", false, "stream1",
				"pending", "", "", "t1", "vod", "", false, ""))
		// Peer-relay fallback queries artifact_nodes for a local origin; none here.
		mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "node-1").WillReturnError(sql.ErrNoRows)
		resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
		fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod"}, resp, "node-1", log)
		if resp.GetMediaPresignedUrl() != "" {
			t.Fatal("pending sync must not serve a presigned media URL")
		}
		if resp.GetState() != ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING {
			t.Fatalf("no local origin must stay source-missing, got %s", resp.GetState())
		}
		// The node that finalized the chapter again is its only origin: it is
		// told the current version's size, which is its own copy's, so its
		// relay keeps serving that copy and no other node's previous one.
		if resp.GetCurrentSizeBytes() != 1234 {
			t.Fatalf("current size = %d, want 1234 in a source-missing answer too", resp.GetCurrentSizeBytes())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestFillPeerRelayFromLocalOrigin pins the local-origin peer-relay grant path:
// a fresh, complete origin row yields a peer URL + capability grant pointing at
// that node's Caddy origin; missing rows, blank base URLs, and missing extension
// all fail closed (return false).
func TestFillPeerRelayFromLocalOrigin(t *testing.T) {
	ctx := context.Background()
	log := logging.NewLogger()

	t.Run("nil DB returns false", func(t *testing.T) {
		prev := db
		db = nil
		t.Cleanup(func() { db = prev })
		resp := &ipcpb.RelayResolveResponse{}
		if fillPeerRelayFromLocalOrigin(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h"}, resp, "requester", "t1", sql.NullInt64{}, sql.NullString{}, sql.NullString{}, log) {
			t.Fatal("nil DB must return false")
		}
	})

	t.Run("no origin row returns false", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "requester").WillReturnError(sql.ErrNoRows)
		resp := &ipcpb.RelayResolveResponse{}
		req := &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mp4"}
		if fillPeerRelayFromLocalOrigin(ctx, req, resp, "requester", "t1", sql.NullInt64{}, sql.NullString{}, sql.NullString{}, log) {
			t.Fatal("no origin row must return false")
		}
	})

	t.Run("origin with blank base url returns false", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		entitlePlatformNode(t, "node1")
		mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "requester").
			WillReturnRows(sqlmock.NewRows([]string{"node_id", "base_url"}).AddRow("node1", ""))
		mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WithArgs("node1").WillReturnError(sql.ErrNoRows)
		resp := &ipcpb.RelayResolveResponse{}
		req := &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mp4"}
		if fillPeerRelayFromLocalOrigin(ctx, req, resp, "requester", "t1", sql.NullInt64{}, sql.NullString{}, sql.NullString{}, log) {
			t.Fatal("blank base url must return false")
		}
	})

	t.Run("fresh complete origin yields peer relay grant", func(t *testing.T) {
		mock, _, _ := setupArtifactTestDeps(t)
		t.Cleanup(SetupTestRegistry("requester", &dvrSourceStream{}, NodeFetchPolicyProtocolMin))
		entitlePlatformNode(t, "node1")
		mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "requester").
			WillReturnRows(sqlmock.NewRows([]string{"node_id", "base_url"}).
				AddRow("node1", "https://edge.example.com/view"))
		// No persisted seed: the node has no Caddy relay route, so the front
		// of its advertised base is the only candidate.
		mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WithArgs("node1").WillReturnError(sql.ErrNoRows)
		resp := &ipcpb.RelayResolveResponse{}
		req := &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mp4"}
		ok := fillPeerRelayFromLocalOrigin(ctx, req, resp, "requester", "t1", sql.NullInt64{Int64: 42, Valid: true}, sql.NullString{}, sql.NullString{}, log)
		if !ok {
			t.Fatal("fresh complete origin must return true")
		}
		if resp.GetState() != ipcpb.AssetState_ASSET_STATE_PLAYABLE {
			t.Fatalf("state = %s, want playable", resp.GetState())
		}
		// Caddy origin: scheme://host only, /view path dropped, relay path appended.
		want := "https://edge.example.com/internal/artifact/vod/h.mp4"
		if resp.GetPeerRelayUrl() != want {
			t.Fatalf("peer relay url = %q, want %q", resp.GetPeerRelayUrl(), want)
		}
		if resp.GetPeerRelayGrantId() == "" {
			t.Fatal("peer relay grant id must be minted")
		}
		if resp.GetExpectedSizeBytes() != 42 {
			t.Fatalf("expected size = %d, want 42", resp.GetExpectedSizeBytes())
		}
	})
}

// TestFillCrossClusterArtifactFromCommodore pins the processing-input federation
// gate: it resolves the source upload by hash and — critically — refuses to
// federate to an origin cluster that is not an authorized tenant peer. A nil
// client or unknown hash returns silently (→ 404 at the relay).
func TestFillCrossClusterArtifactFromCommodore(t *testing.T) {
	ctx := context.Background()
	log := logging.NewLogger()

	t.Run("nil commodore returns silently", func(t *testing.T) {
		prev := CommodoreClient
		CommodoreClient = nil
		t.Cleanup(func() { CommodoreClient = prev })
		resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
		fillCrossClusterArtifactFromCommodore(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h"}, resp, "node-1", log)
		if resp.GetState() != ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING {
			t.Fatalf("nil client must not change state, got %s", resp.GetState())
		}
	})

	t.Run("hash miss returns silently", func(t *testing.T) {
		startFakeCommodoreServer(t, &fakeCommodoreInternal{
			vodHash: func(_ context.Context, _ *commodorepb.ResolveVodHashRequest) (*commodorepb.ResolveVodHashResponse, error) {
				return &commodorepb.ResolveVodHashResponse{Found: false}, nil
			},
		})
		resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
		fillCrossClusterArtifactFromCommodore(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h"}, resp, "node-1", log)
		if resp.GetState() != ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING {
			t.Fatalf("hash miss must not change state, got %s", resp.GetState())
		}
	})

	t.Run("unauthorized origin cluster is refused", func(t *testing.T) {
		sm := freshStateManager(t)
		// Platform/shared edge on a served cluster: passes tenant binding so the ORIGIN-cluster gate is exercised.
		sm.SetNodeInfo("node-1", "n", true, nil, nil, "", "", nil)
		sm.SetNodeConnectionInfo(context.Background(), "node-1", "127.0.0.1", "", "platform-eu", nil)
		AddPlatformSharedCluster("platform-eu")
		startFakeCommodoreServer(t, &fakeCommodoreInternal{
			vodHash: func(_ context.Context, _ *commodorepb.ResolveVodHashRequest) (*commodorepb.ResolveVodHashResponse, error) {
				// Found, with an origin cluster but NO cluster peers -> not authorized.
				return &commodorepb.ResolveVodHashResponse{Found: true, OriginClusterId: "foreign-cluster", TenantId: "t1"}, nil
			},
		})
		resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
		fillCrossClusterArtifactFromCommodore(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h"}, resp, "node-1", log)
		if resp.GetState() == ipcpb.AssetState_ASSET_STATE_PLAYABLE {
			t.Fatal("unauthorized origin cluster must not be served")
		}
	})

	t.Run("node dedicated to another tenant is denied before federation", func(t *testing.T) {
		sm := freshStateManager(t)
		sm.SetNodeInfo("byoc-a-node", "n", true, nil, nil, "", "", nil)
		sm.SetNodeConnectionInfo(context.Background(), "byoc-a-node", "127.0.0.1", "tenant-a", "", nil)
		startFakeCommodoreServer(t, &fakeCommodoreInternal{
			vodHash: func(_ context.Context, _ *commodorepb.ResolveVodHashRequest) (*commodorepb.ResolveVodHashResponse, error) {
				// The node-tenant binding is checked BEFORE the origin/peer gate, so this is denied regardless.
				return &commodorepb.ResolveVodHashResponse{Found: true, OriginClusterId: "c1", TenantId: "tenant-b"}, nil
			},
		})
		resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
		fillCrossClusterArtifactFromCommodore(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h"}, resp, "byoc-a-node", log)
		if resp.GetState() == ipcpb.AssetState_ASSET_STATE_PLAYABLE {
			t.Fatal("a tenant-a node must NOT reach a tenant-b federated URL")
		}
	})
}

// seededConfigSeedRow is the node_config_seeds row Foghorn persisted for a node
// whose ConfigSeed it composed for clusterID.
func seededConfigSeedRow(t *testing.T, nodeID, clusterID string) (*sqlmock.Rows, *ipcpb.ConfigSeed) {
	t.Helper()
	seed, _ := composeConfigSeedCandidate(nodeID, nil, "", ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL, clusterID)
	seed.SeedVersion = 7
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	return sqlmock.NewRows([]string{"seed_version", "seed_payload"}).AddRow(int64(7), payload), seed
}

// Helmsman renders Caddy's /internal/artifact/* route only for its ConfigSeed's
// Site.EdgeDomain, the per-node FQDN. The advertised base_url carries the
// EDGE_PUBLIC_URL playback host, which Caddy hands to Mist (415 for a relay
// read), so the peer URL must address the seeded edge domain.
func TestFillPeerRelayFromLocalOriginAddressesSeededEdgeDomain(t *testing.T) {
	ctx := context.Background()
	log := logging.NewLogger()
	mock, _, _ := setupArtifactTestDeps(t)
	t.Cleanup(SetupTestRegistry("requester", &dvrSourceStream{}, NodeFetchPolicyProtocolMin))
	entitlePlatformNode(t, "fw-stg-edge-eu")
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "requester").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "base_url"}).
			AddRow("fw-stg-edge-eu", "https://edge-eu.staging-media-eu.frameworks.network/view"))
	seedRows, seed := seededConfigSeedRow(t, "fw-stg-edge-eu", "staging-media-eu")
	mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WithArgs("fw-stg-edge-eu").WillReturnRows(seedRows)

	edgeDomain := seed.GetSite().GetEdgeDomain()
	if edgeDomain != "edge-fw-stg-edge-eu.staging-media-eu.frameworks.network" {
		t.Fatalf("seeded edge domain = %q", edgeDomain)
	}
	resp := &ipcpb.RelayResolveResponse{}
	req := &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mp4"}
	if !fillPeerRelayFromLocalOrigin(ctx, req, resp, "requester", "t1", sql.NullInt64{}, sql.NullString{}, sql.NullString{}, log) {
		t.Fatal("fresh complete origin must return true")
	}
	want := "https://" + edgeDomain + "/internal/artifact/vod/h.mp4"
	if resp.GetPeerRelayUrl() != want {
		t.Fatalf("peer relay url = %q, want %q", resp.GetPeerRelayUrl(), want)
	}
	if resp.GetPeerRelayDtshUrl() != want+".dtsh" {
		t.Fatalf("peer relay dtsh url = %q, want %q", resp.GetPeerRelayDtshUrl(), want+".dtsh")
	}
}

// The resolving node is passed to the fresh-origin lookup, which excludes it,
// so the peer URL names another origin node and never the requester itself.
func TestFillFileArtifactResolvePeerRelayExcludesRequester(t *testing.T) {
	ctx := context.Background()
	log := logging.NewLogger()
	mock, _, _ := setupArtifactTestDeps(t)
	t.Cleanup(SetupTestRegistry("node-1", &dvrSourceStream{}, NodeFetchPolicyProtocolMin))
	registerNodesOnClusters(t, map[string]string{"node-1": "platform-eu", "node-2": "platform-eu"}, nil)
	mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").
		WillReturnRows(fileArtifactRows().AddRow(
			"s3://bucket/key.mp4", int64(1234), "mp4", false, "stream1",
			"pending", "", "", "t1", "vod", "", false, ""))
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "node-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "base_url"}).AddRow("node-2", "https://edge-b.example:8443"))
	mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WithArgs("node-2").WillReturnError(sql.ErrNoRows)
	resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
	fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod"}, resp, "node-1", log)
	if want := "https://edge-b.example:8443/internal/artifact/vod/h.mp4"; resp.GetPeerRelayUrl() != want {
		t.Fatalf("peer relay url = %q, want %q", resp.GetPeerRelayUrl(), want)
	}
	if resp.GetCurrentSizeBytes() != 1234 {
		t.Fatalf("current size = %d, want 1234 with a peer source", resp.GetCurrentSizeBytes())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A peer sends the relay grant with every request, so a node whose only relay
// origin is plain HTTP is never offered as a peer: the requester falls back to
// storage instead of sending the grant in the clear.
func TestPeerRelayRefusesPlainHTTPOrigin(t *testing.T) {
	ctx := context.Background()
	log := logging.NewLogger()
	mock, _, _ := setupArtifactTestDeps(t)
	t.Cleanup(SetupTestRegistry("requester", &dvrSourceStream{}, NodeFetchPolicyProtocolMin))
	entitlePlatformNode(t, "node-2")
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "requester").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "base_url"}).AddRow("node-2", "http://edge-b:8082/view"))
	mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WithArgs("node-2").WillReturnError(sql.ErrNoRows)
	resp := &ipcpb.RelayResolveResponse{}
	req := &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mp4"}
	if fillPeerRelayFromLocalOrigin(ctx, req, resp, "requester", "t1", sql.NullInt64{}, sql.NullString{}, sql.NullString{}, log) {
		t.Fatal("a plain HTTP relay origin was offered as a peer")
	}
	if resp.GetPeerRelayUrl() != "" || resp.GetPeerRelayGrantId() != "" {
		t.Fatalf("peer relay url = %q, grant = %q, want none", resp.GetPeerRelayUrl(), resp.GetPeerRelayGrantId())
	}
	mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WithArgs("node-2").WillReturnError(sql.ErrNoRows)
	if _, err := PeerRelayOrigin(ctx, db, "node-2", "HTTP://edge-b:8082/view"); !errors.Is(err, ErrPlainHTTPRelayOrigin) {
		t.Fatalf("plain HTTP origin error = %v, want ErrPlainHTTPRelayOrigin", err)
	}
}

// entitlePlatformNode registers nodeID as a platform/shared edge on a cluster
// this Foghorn operates, so the relay tenant gate admits every tenant.
func entitlePlatformNode(t *testing.T, nodeID string) {
	t.Helper()
	sm := freshStateManager(t)
	sm.SetNodeInfo(nodeID, "n", true, nil, nil, "", "", nil)
	sm.SetNodeConnectionInfo(context.Background(), nodeID, "127.0.0.1", "", "platform-eu", nil)
	AddPlatformSharedCluster("platform-eu")
}

// One Foghorn pool serves the platform cluster a node belongs to and the
// virtual cluster an artifact is recorded under, so the federated answer for
// a hot, unsynced chapter can name the origin node that is itself resolving.
// Fetching its own sidecar from itself stalls the relay until its fetch
// deadline; the requester holds the canonical file, so it gets no peer source
// and Mist builds the index locally. A plain HTTP peer URL is never forwarded:
// the requesting Helmsman would refuse it, so it is no source.
func TestFillFileArtifactResolveCrossClusterPeerRelayNeverAddressesRequester(t *testing.T) {
	cases := []struct {
		name        string
		baseURL     string
		peerURL     string
		wantForward bool
	}{
		{name: "peer URL naming the requester is dropped", baseURL: "https://edge:8443/view", peerURL: "https://edge:8443/internal/artifact/vod/h.mkv"},
		{name: "peer URL naming a plain HTTP requester is dropped", baseURL: "http://edge:8082/view", peerURL: "http://edge:8082/internal/artifact/vod/h.mkv"},
		{name: "plain HTTP peer URL naming another node is dropped", baseURL: "https://edge:8443/view", peerURL: "http://edge-2:8082/internal/artifact/vod/h.mkv"},
		{name: "peer URL naming another node is forwarded", baseURL: "https://edge:8443/view", peerURL: "https://edge-2:8443/internal/artifact/vod/h.mkv", wantForward: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mock, _, _ := setupArtifactTestDeps(t)
			t.Cleanup(SetupTestRegistry("edge-node-1", &dvrSourceStream{}, NodeFetchPolicyProtocolMin))
			entitlePlatformNode(t, "edge-node-1")
			previous := crossClusterDeps
			t.Cleanup(func() { SetCrossClusterArtifactDeps(previous) })
			fed := &fakeCrossClusterFedClient{responses: []*foghornfederationpb.PrepareArtifactResponse{{
				Ready: true, Format: "mkv", PeerRelayUrl: tc.peerURL, PeerRelayDtshUrl: tc.peerURL + ".dtsh", PeerRelayGrantId: "grant",
			}}}
			SetCrossClusterArtifactDeps(makeCCDeps(fed, map[string]string{"demo-media": "foghorn:18019"}))

			mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").
				WillReturnRows(fileArtifactRows().AddRow(
					"", int64(1234), "mkv", false, "",
					"pending", "demo-media", "", "t1", "vod", "", false, ""))
			mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "edge-node-1").WillReturnError(sql.ErrNoRows)
			mock.ExpectQuery(`FROM foghorn.node_outputs`).WithArgs("edge-node-1").
				WillReturnRows(sqlmock.NewRows([]string{"base_url", "outputs_json", "playback_formats_json"}).AddRow(tc.baseURL, "{}", ""))
			mock.ExpectQuery(`FROM foghorn.node_config_seeds`).WithArgs("edge-node-1").WillReturnError(sql.ErrNoRows)

			resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
			fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mkv"}, resp, "edge-node-1", logging.NewLogger())
			if tc.wantForward {
				if resp.GetPeerRelayDtshUrl() != tc.peerURL+".dtsh" || resp.GetState() != ipcpb.AssetState_ASSET_STATE_PLAYABLE {
					t.Fatalf("another node's peer URL must be forwarded, got dtsh=%q state=%s", resp.GetPeerRelayDtshUrl(), resp.GetState())
				}
			} else {
				if resp.GetPeerRelayUrl() != "" || resp.GetPeerRelayDtshUrl() != "" {
					t.Fatalf("requester was handed a peer URL to itself: media=%q dtsh=%q", resp.GetPeerRelayUrl(), resp.GetPeerRelayDtshUrl())
				}
				if resp.GetState() != ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING {
					t.Fatalf("state = %s, want source-missing so the relay answers 404 and Mist builds the index", resp.GetState())
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A chapter just finalized on the cell's only edge: its row has no s3_url yet,
// its origin is this Foghorn's cluster, and the sole fresh origin copy is the
// requesting node (Mist on that edge probing the .dtsh it is about to build).
// Federation cannot prepare an artifact from the cluster asking for it, so the
// resolve answers SOURCE_MISSING without a PrepareArtifact attempt or a
// "not retrievable from origin" warning.
func TestFillFileArtifactResolveLocalOriginNeverFederates(t *testing.T) {
	cases := []struct {
		name  string
		s3URL string
		sync  string
	}{
		{name: "just finalized, no s3_url", s3URL: "", sync: "pending"},
		{name: "synced under another provider with a local origin", s3URL: "s3://other-bucket/key.mkv", sync: "synced"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mock, _, _ := setupArtifactTestDeps(t)
			entitlePlatformNode(t, "fw-stg-edge-eu")
			prevLocal := localClusterID
			localClusterID = "staging-media-eu"
			t.Cleanup(func() { localClusterID = prevLocal })
			previous := crossClusterDeps
			t.Cleanup(func() { SetCrossClusterArtifactDeps(previous) })
			fed := &fakeCrossClusterFedClient{}
			deps := makeCCDeps(fed, map[string]string{"staging-media-eu": "foghorn:18019"})
			deps.LocalClusterID = "staging-media-eu"
			SetCrossClusterArtifactDeps(deps)

			mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").
				WillReturnRows(fileArtifactRows().AddRow(
					tc.s3URL, int64(1234), "mkv", false, "",
					tc.sync, "staging-media-eu", "", "t1", "vod", "", false, ""))
			mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "fw-stg-edge-eu").WillReturnError(sql.ErrNoRows)

			logger, hook := logrustest.NewNullLogger()
			resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
			fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mkv"}, resp, "fw-stg-edge-eu", logger)

			if resp.GetState() != ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING || resp.GetError() != "" {
				t.Fatalf("state=%s err=%q, want source-missing without error", resp.GetState(), resp.GetError())
			}
			for _, e := range hook.AllEntries() {
				if e.Level <= logrus.WarnLevel {
					t.Fatalf("local-origin resolve logged %s %q (%v)", e.Level, e.Message, e.Data)
				}
			}
			if len(fed.calls) != 0 {
				t.Fatalf("PrepareArtifact called %d times for the local cluster", len(fed.calls))
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A cell that plays another cell's VOD holds a pointer row whose size is the
// version it adopted. The origin cell's answer names its current size, so a
// node of the playing cell is told it with every resolve: after the origin
// replaces the VOD (a chapter repair or operator restore), that node's relay
// stops serving its whole copy or block cache of the previous version.
func TestFillFileArtifactResolveCrossClusterCarriesTheOriginsCurrentSize(t *testing.T) {
	ctx := context.Background()
	mock, _, _ := setupArtifactTestDeps(t)
	t.Cleanup(SetupTestRegistry("edge-node-b", &dvrSourceStream{}, NodeFetchPolicyProtocolMin))
	entitlePlatformNode(t, "edge-node-b")
	previous := crossClusterDeps
	t.Cleanup(func() { SetCrossClusterArtifactDeps(previous) })
	fed := &fakeCrossClusterFedClient{responses: []*foghornfederationpb.PrepareArtifactResponse{{
		Ready: true, Format: "mkv", Url: "https://s3.example/demo-media/h.mkv?sig=1", SizeBytes: 5678,
	}}}
	SetCrossClusterArtifactDeps(makeCCDeps(fed, map[string]string{"demo-media": "foghorn:18019"}))

	mock.ExpectQuery(`FROM foghorn.artifacts`).WithArgs("h").
		WillReturnRows(fileArtifactRows().AddRow(
			"", int64(1234), "mkv", false, "",
			"synced", "demo-media", "", "t1", "vod", "", false, ""))
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("h", "edge-node-b").WillReturnError(sql.ErrNoRows)

	resp := &ipcpb.RelayResolveResponse{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}
	fillFileArtifactResolve(ctx, &ipcpb.RelayResolveRequest{AssetHash: "h", AssetKind: "vod", Ext: ".mkv"}, resp, "edge-node-b", logging.NewLogger())
	if resp.GetState() != ipcpb.AssetState_ASSET_STATE_PLAYABLE || resp.GetMediaPresignedUrl() == "" {
		t.Fatalf("state=%s url=%q, want the origin's presigned URL", resp.GetState(), resp.GetMediaPresignedUrl())
	}
	if resp.GetCurrentSizeBytes() != 5678 {
		t.Fatalf("current size = %d, want the origin cell's 5678, not the adopted 1234", resp.GetCurrentSizeBytes())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
