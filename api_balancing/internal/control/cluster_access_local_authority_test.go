package control

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	localauthority "frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/state"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

const localEntitlementTenant = "10000000-0000-0000-0000-000000000001"

// installLocalEntitlementAuthority installs a signed-authority store backed by
// sqlmock and a Quartermaster GetClusterRouting stand-in that grants
// cluster-a and counts its calls.
func installLocalEntitlementAuthority(t *testing.T) (sqlmock.Sqlmock, *atomic.Int64) {
	t.Helper()
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store, err := localauthority.NewStore(database, "cell-a", sharedauthority.TrustSet{"key": make(ed25519.PublicKey, ed25519.PublicKeySize)})
	if err != nil {
		t.Fatal(err)
	}
	previousStore := LocalMediaAuthorityStore()
	SetLocalMediaAuthorityStore(store)
	t.Cleanup(func() { SetLocalMediaAuthorityStore(previousStore) })

	freshClusterAccessCache(t)
	calls := &atomic.Int64{}
	previousRouting := tenantStorageRoutingFn
	t.Cleanup(func() { tenantStorageRoutingFn = previousRouting })
	tenantStorageRoutingFn = func(context.Context, string) (tenantStorageRouting, bool, error) {
		calls.Add(1)
		return tenantStorageRouting{officialCluster: "cluster-a", peers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-a"}}}, true, nil
	}
	return mock, calls
}

func localEntitlementTenantPayload(t *testing.T, lifecycle mediaauthoritypb.AuthorityLifecycle, grants ...*mediaauthoritypb.TenantClusterGrant) []byte {
	t.Helper()
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(&mediaauthoritypb.TenantAuthority{
		SchemaVersion: sharedauthority.SchemaVersion, TenantId: localEntitlementTenant, Lifecycle: lifecycle,
		BillingDecision:        mediaauthoritypb.TenantBillingDecision_TENANT_BILLING_DECISION_ALLOW,
		OfficialClusterId:      grants[0].GetClusterId(),
		EffectiveClusterGrants: grants,
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func expectLocalEntitlementTenant(mock sqlmock.Sqlmock, payload []byte, validUntil time.Time, ready bool) {
	digest := sha256.Sum256(payload)
	mock.ExpectQuery("GetLocalTenantAuthority").WillReturnRows(sqlmock.NewRows([]string{
		"payload", "payload_sha256", "refresh_after", "valid_until", "authority_version",
		"local_read_ready", "local_ingest_ready", "local_source_ready",
	}).AddRow(payload, digest[:], time.Now().Add(-time.Hour), validUntil, int64(3), ready, ready, ready))
}

func addArtifactHolder(t *testing.T, nodeID, clusterID, artifactHash string) {
	t.Helper()
	ctx := context.Background()
	sm := state.DefaultManager()
	sm.SetNodeInfo(nodeID, "https://"+nodeID, true, nil, nil, "", "", nil)
	sm.SetNodeConnectionInfo(ctx, nodeID, "https://"+nodeID, "", clusterID, nil)
	sm.TouchNode(nodeID, true)
	sm.SetProbeVerified(nodeID, true)
	sm.SetNodeArtifacts(nodeID, []*ipcpb.StoredArtifact{{ClipHash: artifactHash}}, state.ArtifactReportOrder{Fence: 1, Seq: 1})
}

// Stored-artifact playback (PLAY_REWRITE → ResolveStream → artifact
// placement) authorizes the holder's cluster from the cell's ready signed
// tenant authority, without a Quartermaster GetClusterRouting call.
func TestArtifactPlacementUsesReadyLocalAuthorityWithoutQuartermaster(t *testing.T) {
	const artifactHash = "abcdef0123456789abcdef0123456789"
	_, _, _ = setupArtifactTestDeps(t)
	mock, qmCalls := installLocalEntitlementAuthority(t)
	expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
		&mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-a"}), time.Now().Add(time.Hour), true)
	addArtifactHolder(t, "holder-a", "cluster-a", artifactHash)

	target := &StreamTarget{TenantID: localEntitlementTenant}
	applyArtifactPlacement(MediaRequestContext(context.Background(), "mist_play_rewrite"), artifactHash, target)

	if got := qmCalls.Load(); got != 0 {
		t.Fatalf("Quartermaster GetClusterRouting calls beneath stored-media playback = %d, want 0 with ready local authority", got)
	}
	if target.FixedNodeID != "holder-a" {
		t.Fatalf("FixedNodeID = %q, want the holder in the signed granted cluster", target.FixedNodeID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestClusterEntitlementFromLocalAuthority(t *testing.T) {
	active := mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE
	for _, tc := range []struct {
		name        string
		expect      func(t *testing.T, mock sqlmock.Sqlmock)
		knownCached bool
		wantAllowed bool
		wantQMCalls int64
	}{
		{
			name: "ready authority without the cluster denies without Quartermaster",
			expect: func(t *testing.T, mock sqlmock.Sqlmock) {
				expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, active,
					&mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-b"}), time.Now().Add(time.Hour), true)
			},
		},
		{
			name: "ready authority with an expired grant denies",
			expect: func(t *testing.T, mock sqlmock.Sqlmock) {
				expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, active, &mediaauthoritypb.TenantClusterGrant{
					ClusterId: "cluster-a", ExpiresAt: timestamppb.New(time.Now().Add(-time.Minute)),
				}), time.Now().Add(time.Hour), true)
			},
		},
		{
			name: "hard-expired ready authority denies",
			expect: func(t *testing.T, mock sqlmock.Sqlmock) {
				expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, active,
					&mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-a"}), time.Now().Add(-time.Minute), true)
			},
		},
		{
			name: "inactive tenant denies",
			expect: func(t *testing.T, mock sqlmock.Sqlmock) {
				expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_INACTIVE,
					&mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-a"}), time.Now().Add(time.Hour), true)
			},
		},
		{
			name: "ready authority granting the cluster allows",
			expect: func(t *testing.T, mock sqlmock.Sqlmock) {
				expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, active,
					&mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-a"}), time.Now().Add(time.Hour), true)
			},
			wantAllowed: true,
		},
		{
			name: "failed local read denies without Quartermaster",
			expect: func(_ *testing.T, mock sqlmock.Sqlmock) {
				mock.ExpectQuery("GetLocalTenantAuthority").WillReturnError(context.DeadlineExceeded)
			},
		},
		{
			name:        "an envelope already held answers without a local read",
			expect:      func(*testing.T, sqlmock.Sqlmock) {},
			knownCached: true,
			wantAllowed: true,
		},
		{
			name: "never-seen tenant uses the connected read",
			expect: func(_ *testing.T, mock sqlmock.Sqlmock) {
				mock.ExpectQuery("GetLocalTenantAuthority").WillReturnError(sql.ErrNoRows)
			},
			wantAllowed: true,
			wantQMCalls: 1,
		},
		{
			name: "unready authority uses the connected read",
			expect: func(t *testing.T, mock sqlmock.Sqlmock) {
				expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, active,
					&mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-b"}), time.Now().Add(time.Hour), false)
			},
			wantAllowed: true,
			wantQMCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, qmCalls := installLocalEntitlementAuthority(t)
			if tc.knownCached {
				clusterAccessCache.Set("access:"+localEntitlementTenant, tenantStorageRouting{
					peers: []*clusterpeerpb.TenantClusterPeer{{ClusterId: "cluster-a"}},
				}, time.Minute)
			}
			tc.expect(t, mock)

			ctx := MediaRequestContext(context.Background(), "viewer_http")
			if got := ClusterAccessibleForTenantContext(ctx, "cluster-a", localEntitlementTenant); got != tc.wantAllowed {
				t.Fatalf("ClusterAccessibleForTenantContext = %v, want %v", got, tc.wantAllowed)
			}
			if got := qmCalls.Load(); got != tc.wantQMCalls {
				t.Fatalf("Quartermaster GetClusterRouting calls = %d, want %d", got, tc.wantQMCalls)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A burst of checks for one ready tenant costs one local authority read and
// no Quartermaster call: concurrent misses share one cache load.
func TestClusterEntitlementBurstReadsLocalAuthorityOnce(t *testing.T) {
	mock, qmCalls := installLocalEntitlementAuthority(t)
	expectLocalEntitlementTenant(mock, localEntitlementTenantPayload(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
		&mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-a"}), time.Now().Add(time.Hour), true)
	const callers = 64
	start := make(chan struct{})
	allowed := make([]bool, callers)
	var done sync.WaitGroup
	done.Add(callers)
	for i := range callers {
		go func() {
			defer done.Done()
			<-start
			ctx := MediaRequestContext(context.Background(), "mist_play_rewrite")
			allowed[i] = ClusterAccessibleForTenantContext(ctx, "cluster-a", localEntitlementTenant)
		}()
	}
	close(start)
	done.Wait()

	for i, ok := range allowed {
		if !ok {
			t.Fatalf("check %d denied, want the signed grant to allow", i)
		}
	}
	if got := qmCalls.Load(); got != 0 {
		t.Fatalf("Quartermaster GetClusterRouting calls = %d, want 0", got)
	}
	// sqlmock fails a second query: only one expectation was registered.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An envelope from signed authority is cached no longer than its earliest
// grant expiry, so the grant is re-read rather than served once it lapsed.
func TestClusterEntitlementCacheEndsAtGrantExpiry(t *testing.T) {
	mock, qmCalls := installLocalEntitlementAuthority(t)
	payload := localEntitlementTenantPayload(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
		&mediaauthoritypb.TenantClusterGrant{ClusterId: "cluster-a", ExpiresAt: timestamppb.New(time.Now().Add(300 * time.Millisecond))})
	expectLocalEntitlementTenant(mock, payload, time.Now().Add(time.Hour), true)
	expectLocalEntitlementTenant(mock, payload, time.Now().Add(time.Hour), true)

	if !ClusterAccessibleForTenantContext(context.Background(), "cluster-a", localEntitlementTenant) {
		t.Fatal("check before grant expiry denied, want allowed")
	}
	time.Sleep(400 * time.Millisecond)
	if ClusterAccessibleForTenantContext(context.Background(), "cluster-a", localEntitlementTenant) {
		t.Fatal("check after grant expiry allowed from cache, want denied")
	}
	if got := qmCalls.Load(); got != 0 {
		t.Fatalf("Quartermaster GetClusterRouting calls = %d, want 0", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
