package mediaauthority

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	mediapb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/protobuf/proto"
)

type managedReadFixture struct {
	store *Store
	key   *ecdh.PrivateKey
}

var managedReadStreams = []struct {
	id       string
	clusters []string
}{
	{"20000000-0000-0000-0000-000000000011", []string{"cell-a"}},
	{"20000000-0000-0000-0000-000000000012", []string{"cell-a", "cell-b"}},
	{"20000000-0000-0000-0000-000000000013", []string{"cell-b"}},
	{"20000000-0000-0000-0000-000000000014", []string{"cell-c"}},
}

const managedReadTenant = "10000000-0000-0000-0000-000000000011"

// expectManagedRead queues one full desired-set read on mock: the list and the
// single tenant read.
func (f managedReadFixture) expectManagedRead(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	until := f.store.now().Add(time.Hour)
	listed := sqlmock.NewRows([]string{"authority_id", "authority_version", "payload", "payload_sha256", "refresh_after", "valid_until", "local_source_ready", "withheld_by_tenant_revival", "tenant_authority_version"})
	for _, stream := range managedReadStreams {
		id := sharedauthority.LiveStreamAuthorityID(stream.id)
		object := sealedObjectFixture(t, f.key, id, &mediapb.LiveStreamSecret{AuthorityId: id, TenantId: managedReadTenant, NativeSourceSpec: "/media/source.mp4",
			NativeSourceKind: "file", NativeAlwaysOn: true, NativePlacementCount: 1, NativeAllowedClusterIds: stream.clusters}, nil)
		object.TenantId = managedReadTenant
		object.GetLiveStream().StreamId = stream.id
		object.GetLiveStream().IngestMode = "mist_native"
		payload, err := proto.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(payload)
		listed.AddRow(id, 2, payload, digest[:], until, until, true, false, 3)
	}
	mock.ExpectQuery("ListLocalManagedStreamAuthorities").WillReturnRows(listed)
	owner := &mediapb.TenantAuthority{SchemaVersion: sharedauthority.SchemaVersion, TenantId: managedReadTenant, Lifecycle: mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
		BillingDecision:        mediapb.TenantBillingDecision_TENANT_BILLING_DECISION_ALLOW,
		EffectiveClusterGrants: []*mediapb.TenantClusterGrant{{ClusterId: "cell-a"}, {ClusterId: "cell-b"}}}
	raw, err := proto.Marshal(owner)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	mock.ExpectQuery("GetLocalTenantSourceAuthority").WithArgs(managedReadTenant).WillReturnRows(sqlmock.NewRows(
		[]string{"payload", "payload_sha256", "refresh_after", "valid_until", "authority_version", "local_source_ready"}).AddRow(raw, sum[:], until, until, 3, true))
}

func newManagedReadFixture(t *testing.T, store *Store) managedReadFixture {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SetSealPrivateKey(sharedauthority.SealRecipientKeyID("cell-a", key.PublicKey()), key); err != nil {
		t.Fatal(err)
	}
	return managedReadFixture{store: store, key: key}
}

func managedSetStreamIDs(set ManagedStreamSet) []string {
	var ids []string
	for _, row := range set.Rows {
		ids = append(ids, row.GetStreamId())
	}
	slices.Sort(ids)
	return ids
}

// One read filtered per cluster gives each cluster exactly the set a read for
// that cluster alone gives.
func TestManagedStreamsForClusterMatchesPerClusterRead(t *testing.T) {
	store, mock, closeDB := newFixtureStore(t, "cell-a")
	defer closeDB()
	fixture := newManagedReadFixture(t, store)

	fixture.expectManagedRead(t, mock)
	read, err := store.ReadManagedStreams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("one read of the desired set: %v", err)
	}
	for _, clusterID := range []string{"cell-a", "cell-b", "cell-c", "cell-unknown"} {
		filtered := store.ManagedStreamsForCluster(read, clusterID)
		fixture.expectManagedRead(t, mock)
		alone, aloneErr := store.ManagedStreams(context.Background(), clusterID)
		if aloneErr != nil {
			t.Fatal(aloneErr)
		}
		if filtered.Marked != alone.Marked || filtered.Complete != alone.Complete {
			t.Fatalf("%s: filtered marked=%t complete=%t, alone marked=%t complete=%t", clusterID, filtered.Marked, filtered.Complete, alone.Marked, alone.Complete)
		}
		if got, want := managedSetStreamIDs(filtered), managedSetStreamIDs(alone); !slices.Equal(got, want) {
			t.Fatalf("%s: filtered rows %v, alone %v", clusterID, got, want)
		}
		for id, alone := range alone.Contexts {
			if got := filtered.Contexts[id]; !proto.Equal(got, alone) {
				t.Fatalf("%s: context of %s differs:\nfiltered %v\nalone    %v", clusterID, id, got, alone)
			}
		}
		if len(filtered.Contexts) != len(alone.Contexts) {
			t.Fatalf("%s: %d contexts filtered, %d alone", clusterID, len(filtered.Contexts), len(alone.Contexts))
		}
	}
	if got := managedSetStreamIDs(store.ManagedStreamsForCluster(read, "cell-b")); !slices.Equal(got, []string{managedReadStreams[1].id, managedReadStreams[2].id}) {
		t.Fatalf("cell-b rows %v", got)
	}
}

// The reconciler's read runs on the background pool when one is installed,
// so it never waits behind or holds a request-path connection.
func TestReadManagedStreamsUsesTheBackgroundPool(t *testing.T) {
	store, foreground, closeDB := newFixtureStore(t, "cell-a")
	defer closeDB()
	background, bgMock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer background.Close()
	store.SetBackgroundDB(background)
	fixture := newManagedReadFixture(t, store)
	fixture.expectManagedRead(t, bgMock)
	read, err := store.ReadManagedStreams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err = bgMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("background pool: %v", err)
	}
	if err = foreground.ExpectationsWereMet(); err != nil {
		t.Fatalf("foreground pool: %v", err)
	}
	if set := store.ManagedStreamsForCluster(read, "cell-a"); !set.Marked || !set.Complete || len(set.Rows) != 2 {
		t.Fatalf("cell-a set marked=%t complete=%t rows=%d", set.Marked, set.Complete, len(set.Rows))
	}
}
