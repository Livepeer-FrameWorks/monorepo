package mediaauthority

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	mediapb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/protobuf/proto"
)

// One pass over the managed streams reads each tenant once, however many
// streams the tenant has. The mock rejects a second read of the same tenant.
func TestManagedStreamsReadsEachTenantOnce(t *testing.T) {
	store, mock, closeDB := newFixtureStore(t, "cell-a")
	defer closeDB()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SetSealPrivateKey(sharedauthority.SealRecipientKeyID("cell-a", key.PublicKey()), key); err != nil {
		t.Fatal(err)
	}
	tenants := []string{"10000000-0000-0000-0000-000000000001", "10000000-0000-0000-0000-000000000002"}
	streams := []struct{ id, tenant string }{
		{"20000000-0000-0000-0000-000000000001", tenants[0]},
		{"20000000-0000-0000-0000-000000000002", tenants[0]},
		{"20000000-0000-0000-0000-000000000003", tenants[1]},
		{"20000000-0000-0000-0000-000000000004", tenants[0]},
	}
	until := store.now().Add(time.Hour)
	listed := sqlmock.NewRows([]string{"authority_id", "authority_version", "payload", "payload_sha256", "refresh_after", "valid_until", "local_source_ready", "withheld_by_tenant_revival", "tenant_authority_version"})
	for _, stream := range streams {
		id := sharedauthority.LiveStreamAuthorityID(stream.id)
		object := sealedObjectFixture(t, key, id, &mediapb.LiveStreamSecret{AuthorityId: id, TenantId: stream.tenant, NativeSourceSpec: "/media/source.mp4",
			NativeSourceKind: "file", NativeAlwaysOn: true, NativePlacementCount: 1, NativeAllowedClusterIds: []string{"cell-a"}}, nil)
		object.TenantId = stream.tenant
		object.GetLiveStream().StreamId = stream.id
		object.GetLiveStream().IngestMode = "mist_native"
		payload, marshalErr := proto.Marshal(object)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		digest := sha256.Sum256(payload)
		listed.AddRow(id, 2, payload, digest[:], until, until, true, false, 3)
	}
	mock.ExpectQuery("ListLocalManagedStreamAuthorities").WillReturnRows(listed)
	for _, tenant := range tenants {
		owner := &mediapb.TenantAuthority{SchemaVersion: sharedauthority.SchemaVersion, TenantId: tenant, Lifecycle: mediapb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
			BillingDecision: mediapb.TenantBillingDecision_TENANT_BILLING_DECISION_ALLOW, EffectiveClusterGrants: []*mediapb.TenantClusterGrant{{ClusterId: "cell-a"}}}
		raw, marshalErr := proto.Marshal(owner)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		sum := sha256.Sum256(raw)
		mock.ExpectQuery("GetLocalTenantSourceAuthority").WithArgs(tenant).WillReturnRows(sqlmock.NewRows(
			[]string{"payload", "payload_sha256", "refresh_after", "valid_until", "authority_version", "local_source_ready"}).AddRow(raw, sum[:], until, until, 3, true))
	}
	set, err := store.ManagedStreams(context.Background(), "cell-a")
	if err != nil || !set.Marked || !set.Complete {
		t.Fatalf("managed set unavailable: marked=%t complete=%t err=%v", set.Marked, set.Complete, err)
	}
	if len(set.Rows) != len(streams) {
		t.Fatalf("managed set has %d streams, want %d", len(set.Rows), len(streams))
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
