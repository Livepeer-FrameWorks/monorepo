package federation

import (
	"context"
	"database/sql"
	"io"
	"regexp"
	"strings"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

func relayTestLogger() logrus.FieldLogger {
	l := logrus.New()
	l.SetOutput(io.Discard)
	l.SetLevel(logrus.PanicLevel)
	return l
}

// The minted grant authorizes exactly the paths in the returned URLs, and the
// origin's own edge validates it. A path built from a fabricated extension
// would either serve the wrong bytes or 404, so an unusable input must fail
// closed rather than guess.
func TestPeerRelayArtifactPath(t *testing.T) {
	cases := []struct {
		name         string
		artifactType string
		hash         string
		format       string
		stream       string
		want         string
	}{
		{"vod is flat", "vod", "hash-1", "mp4", "", "/internal/artifact/vod/hash-1.mp4"},
		{"chapter shares the vod route", "chapter", "hash-2", "mkv", "", "/internal/artifact/vod/hash-2.mkv"},
		{"empty type is treated as vod", "", "hash-3", "webm", "", "/internal/artifact/vod/hash-3.webm"},
		{"type is case and space insensitive", "  VOD ", "hash-4", "mp4", "", "/internal/artifact/vod/hash-4.mp4"},
		{"clip nests the stream", "clip", "hash-5", "mp4", "live+abc", "/internal/artifact/clip/live+abc/hash-5.mp4"},
		{"leading dot on format is stripped", "vod", "hash-6", ".mp4", "", "/internal/artifact/vod/hash-6.mp4"},
		{"empty format fails closed", "vod", "hash-7", "", "", ""},
		{"whitespace format fails closed", "vod", "hash-8", "   ", "", ""},
		{"clip without a stream fails closed", "clip", "hash-9", "mp4", "", ""},
		{"clip with a blank stream fails closed", "clip", "hash-10", "mp4", "   ", ""},
		{"unsupported type fails closed", "thumbnail", "hash-11", "jpg", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := peerRelayArtifactPath(tc.artifactType, tc.hash, tc.format, tc.stream)
			if got != tc.want {
				t.Fatalf("peerRelayArtifactPath(%q, %q, %q, %q) = %q, want %q",
					tc.artifactType, tc.hash, tc.format, tc.stream, got, tc.want)
			}
		})
	}
}

// A stream name that is not URL-safe must produce the same bytes here as the
// local relay-URL builder produces, or the minted grant covers a path the peer
// never requests and the pull is refused.
func TestPeerRelayArtifactPathEscapesStreamSegment(t *testing.T) {
	got := peerRelayArtifactPath("clip", "hash", "mp4", "live+a b/c")
	segments := strings.Split(strings.TrimPrefix(got, "/internal/artifact/clip/"), "/")
	// A raw slash in the stream name would split into an extra path segment and
	// misroute; the escaped form keeps it inside one segment.
	if len(segments) != 2 {
		t.Fatalf("stream segment was not escaped, so the path gained a route boundary: %q", got)
	}
	if got != "/internal/artifact/clip/live+a%20b%2Fc/hash.mp4" {
		t.Fatalf("escaped path = %q", got)
	}
}

func originRows(nodeID, baseURL string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"node_id", "base_url"}).AddRow(nodeID, baseURL)
}

// The happy path mints one grant covering both the media URL and its .dtsh
// sidecar, and addresses the origin's relay rather than its playback base.
func TestMaybePeerRelayMintsGrantForOriginRelay(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(t.Context(), "node-origin", "", "", "media-origin", nil)
	t.Cleanup(control.SetupTestClusterEntitlements(map[string][]string{"tenant-b": {"media-origin"}}))
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT an.node_id")).
		WithArgs("art-1", "").
		WillReturnRows(originRows("node-origin", "https://edge-1.example.com/view"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM foghorn.node_config_seeds")).
		WithArgs("node-origin").WillReturnError(sql.ErrNoRows)

	srv := NewFederationServer(FederationServerConfig{Logger: testLogger(), ClusterID: "cluster-a", DB: db})
	got, ok := srv.maybePeerRelay(context.Background(), "tenant-b", "art-1", "mp4", "vod", "", "cluster-b", relayTestLogger())
	if !ok {
		t.Fatal("origin row with a usable base URL did not produce a relay")
	}
	// /view is the playback base and routes to Mist; the relay lives at the host root.
	if got.url != "https://edge-1.example.com/internal/artifact/vod/art-1.mp4" {
		t.Fatalf("relay URL = %q", got.url)
	}
	if got.dtshURL != got.url+".dtsh" {
		t.Fatalf("dtsh URL = %q, want the media URL plus .dtsh", got.dtshURL)
	}
	// The grant is what the origin's own edge validates when the requesting
	// cluster pulls; without one the URLs are unusable. That it covers both the
	// media path and its sidecar is asserted where the store is visible, in
	// control.TestRelayGrantMintLookupAndAuthorize.
	if got.grantID == "" {
		t.Fatal("no grant was minted, so the origin edge would refuse the pull")
	}
	// The requesting cell needs the node's registered cluster to decide which
	// addresses its edge may use.
	if got.clusterID != "media-origin" {
		t.Fatalf("cluster = %q, want the node's registered cluster", got.clusterID)
	}
}

// Each refusal returns no grant at all. Minting one for a path the origin will
// not serve leaves a live credential behind for bytes that do not exist.
func TestMaybePeerRelayRefusalsMintNothing(t *testing.T) {
	cases := []struct {
		name    string
		hash    string
		format  string
		artType string
		stream  string
		arrange func(mock sqlmock.Sqlmock)
	}{
		{
			name: "no live origin row", hash: "art-none", format: "mp4", artType: "vod",
			arrange: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT an.node_id")).
					WithArgs("art-none", "").WillReturnError(sql.ErrNoRows)
			},
		},
		{
			name: "origin has no addressable base url", hash: "art-nourl", format: "mp4", artType: "vod",
			arrange: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT an.node_id")).
					WithArgs("art-nourl", "").WillReturnRows(originRows("node-origin", ""))
				mock.ExpectQuery(regexp.QuoteMeta("FROM foghorn.node_config_seeds")).
					WithArgs("node-origin").WillReturnError(sql.ErrNoRows)
			},
		},
		{
			name: "base url is not a usable origin", hash: "art-badurl", format: "mp4", artType: "vod",
			arrange: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT an.node_id")).
					WithArgs("art-badurl", "").WillReturnRows(originRows("node-origin", "edge-1.example.com/view"))
				mock.ExpectQuery(regexp.QuoteMeta("FROM foghorn.node_config_seeds")).
					WithArgs("node-origin").WillReturnError(sql.ErrNoRows)
			},
		},
		{
			name: "unknown format", hash: "art-nofmt", format: "", artType: "vod",
			arrange: func(sqlmock.Sqlmock) {},
		},
		{
			name: "clip without a stream", hash: "art-noclip", format: "mp4", artType: "clip",
			arrange: func(sqlmock.Sqlmock) {},
		},
		{
			name: "origin seed lookup failed", hash: "art-seederr", format: "mp4", artType: "vod",
			arrange: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT an.node_id")).
					WithArgs("art-seederr", "").WillReturnRows(originRows("node-origin", "https://edge-1.example.com/view"))
				mock.ExpectQuery(regexp.QuoteMeta("FROM foghorn.node_config_seeds")).
					WithArgs("node-origin").WillReturnError(sql.ErrConnDone)
			},
		},
		{
			name: "lookup failed", hash: "art-err", format: "mp4", artType: "vod",
			arrange: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT an.node_id")).
					WithArgs("art-err", "").WillReturnError(sql.ErrConnDone)
			},
		},
	}
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(t.Context(), "node-origin", "", "", "media-origin", nil)
	t.Cleanup(control.SetupTestClusterEntitlements(map[string][]string{"tenant-b": {"media-origin"}}))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer db.Close()
			tc.arrange(mock)
			srv := NewFederationServer(FederationServerConfig{Logger: testLogger(), ClusterID: "cluster-a", DB: db})
			got, ok := srv.maybePeerRelay(context.Background(), "tenant-b", tc.hash, tc.format, tc.artType, tc.stream, "cluster-b", relayTestLogger())
			if ok {
				t.Fatalf("refusal case produced a relay: %+v", got)
			}
			if got.grantID != "" {
				t.Fatalf("a refused relay minted grant %q", got.grantID)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Without a database there is nothing to look up, and the caller must fall
// through to S3 rather than receive an unusable relay.
func TestMaybePeerRelayWithoutDatabase(t *testing.T) {
	srv := NewFederationServer(FederationServerConfig{Logger: testLogger(), ClusterID: "cluster-a"})
	if _, ok := srv.maybePeerRelay(context.Background(), "tenant-b", "art-1", "mp4", "vod", "", "cluster-b", relayTestLogger()); ok {
		t.Fatal("relay returned without a database")
	}
}

// The origin cell's Helmsman renders Caddy's /internal/artifact/* route only
// for the per-node edge FQDN its ConfigSeed carries; the advertised base_url is
// the EDGE_PUBLIC_URL playback host, which Caddy hands to Mist. A cross-cluster
// peer read must therefore address the seeded edge domain.
func TestMaybePeerRelayAddressesSeededEdgeDomain(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(t.Context(), "fw-stg-edge-eu", "", "", "staging-media-eu", nil)
	t.Cleanup(control.SetupTestClusterEntitlements(map[string][]string{"tenant-b": {"staging-media-eu"}}))
	edgeDomain := pkgdns.EdgeNodeFQDN("fw-stg-edge-eu", "staging-media-eu", "example.com")
	seed := &ipcpb.ConfigSeed{
		NodeId:      "fw-stg-edge-eu",
		SeedVersion: 4,
		Site:        &ipcpb.SiteConfig{SiteAddress: "*.staging-media-eu.example.com", EdgeDomain: edgeDomain},
	}
	payload, err := proto.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT an.node_id")).
		WithArgs("art-1", "").
		WillReturnRows(originRows("fw-stg-edge-eu", "https://edge-eu.staging-media-eu.example.com/view"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM foghorn.node_config_seeds")).
		WithArgs("fw-stg-edge-eu").
		WillReturnRows(sqlmock.NewRows([]string{"seed_version", "seed_payload"}).AddRow(int64(4), payload))

	srv := NewFederationServer(FederationServerConfig{Logger: testLogger(), ClusterID: "cluster-a", DB: db})
	got, ok := srv.maybePeerRelay(context.Background(), "tenant-b", "art-1", "mp4", "vod", "", "cluster-b", relayTestLogger())
	if !ok {
		t.Fatal("seeded origin did not produce a relay")
	}
	want := "https://" + edgeDomain + "/internal/artifact/vod/art-1.mp4"
	if got.url != want || got.dtshURL != want+".dtsh" {
		t.Fatalf("relay URLs = %q, %q; want %q and its .dtsh", got.url, got.dtshURL, want)
	}
}

// Another cell is never sent to tenant A's node for tenant B's artifact.
func TestMaybePeerRelaySkipsOriginsNotEntitledToTheTenant(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeConnectionInfo(t.Context(), "hostile-a", "", "", "cluster-of-a", nil)
	sm.SetNodeConnectionInfo(t.Context(), "origin-b", "", "", "cluster-of-b", nil)
	t.Cleanup(control.SetupTestClusterEntitlements(map[string][]string{"tenant-a": {"cluster-of-a"}, "tenant-b": {"cluster-of-b"}}))
	for _, tc := range []struct {
		name    string
		origins []string
		want    string
	}{
		{name: "hostile node alone", origins: []string{"hostile-a"}},
		{name: "real origin behind a hostile one", origins: []string{"hostile-a", "origin-b"}, want: "https://origin-b.example.com/internal/artifact/vod/art-1.mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer db.Close()
			rows := sqlmock.NewRows([]string{"node_id", "base_url"})
			for _, origin := range tc.origins {
				rows.AddRow(origin, "https://"+origin+".example.com/view")
			}
			mock.ExpectQuery(regexp.QuoteMeta("SELECT an.node_id")).WithArgs("art-1", "").WillReturnRows(rows)
			mock.ExpectQuery(regexp.QuoteMeta("FROM foghorn.node_config_seeds")).WillReturnError(sql.ErrNoRows)
			srv := NewFederationServer(FederationServerConfig{Logger: testLogger(), ClusterID: "cluster-a", DB: db})
			got, ok := srv.maybePeerRelay(context.Background(), "tenant-b", "art-1", "mp4", "vod", "", "cluster-b", relayTestLogger())
			if ok != (tc.want != "") || got.url != tc.want {
				t.Fatalf("relay = %v %q, want %q", ok, got.url, tc.want)
			}
			if !ok && got.grantID != "" {
				t.Fatal("a refused source still received a grant")
			}
		})
	}
}
