//go:build schema_verify

package mediaauthority

import (
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

func signedRestoredArtifact(t *testing.T, id, supersedes string, version uint64) []byte {
	t.Helper()
	return signedPlacementFixture(t, mediaauthoritypb.AuthorityKind_AUTHORITY_KIND_MEDIA_OBJECT, sharedauthority.ArtifactAuthorityID(id), version, &mediaauthoritypb.MediaObjectAuthority{
		SchemaVersion: sharedauthority.SchemaVersion, ObjectKind: mediaauthoritypb.MediaObjectKind_MEDIA_OBJECT_KIND_ARTIFACT,
		TenantId: "10000000-0000-0000-0000-000000000001", InternalName: "artifact-internal", PlaybackId: "artifact-playback",
		Lifecycle:      mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE,
		PlaybackPolicy: &mediaauthoritypb.PlaybackPolicy{Kind: mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_PUBLIC},
		Object: &mediaauthoritypb.MediaObjectAuthority_Artifact{Artifact: &mediaauthoritypb.ArtifactAuthority{
			ArtifactId: id, ArtifactHash: "artifact-hash", ArtifactKind: mediaauthoritypb.ArtifactKind_ARTIFACT_KIND_VOD, SupersedesArtifactId: supersedes,
		}},
	})
}

// A cell that saw an artifact's deletion serves the artifact restored in its
// place, whichever of the two signed authorities reaches it first; an artifact
// that names no predecessor stays refused, and the deleted authority itself
// never becomes active again.
func TestRestoredArtifactSupersedesItsDeletion_RealPG(t *testing.T) {
	const deletedID, restoredID = "20000000-0000-0000-0000-000000000001", "20000000-0000-0000-0000-000000000002"
	tombstone, _ := signedArtifactFixture(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_TOMBSTONE, 2)
	stillActive, _ := signedArtifactFixture(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE, 1)
	resurrected, _ := signedArtifactFixture(t, mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE, 3)
	restored := signedRestoredArtifact(t, restoredID, deletedID, 1)
	unrelated := signedRestoredArtifact(t, restoredID, "", 1)
	for name, tc := range map[string]struct {
		apply  [][]byte
		served bool
	}{
		"deletion first":                       {[][]byte{tombstone, restored}, true},
		"restore first":                        {[][]byte{restored, tombstone}, true},
		"deletion never arrived":               {[][]byte{stillActive, restored}, true},
		"deletion between two restores":        {[][]byte{restored, tombstone, signedRestoredArtifact(t, restoredID, deletedID, 2)}, true},
		"another artifact names no deletion":   {[][]byte{tombstone, unrelated}, false},
		"another artifact names a third party": {[][]byte{tombstone, signedRestoredArtifact(t, restoredID, "20000000-0000-0000-0000-000000000009", 1)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			conn := startMediaAuthorityRealPG(t)
			_, trust, _ := storeFixture(t, "cell-a")
			store, err := NewStore(conn, "cell-a", trust)
			if err != nil {
				t.Fatal(err)
			}
			store.now = func() time.Time { return storeFixtureNow.Add(time.Minute) }
			for _, encoded := range tc.apply {
				if _, err := store.Apply(t.Context(), encoded); err != nil {
					t.Fatalf("apply: %v", err)
				}
			}
			adopted, err := foghorndb.New(conn).AdoptRemoteArtifact(t.Context(), foghorndb.AdoptRemoteArtifactParams{
				ArtifactHash: "artifact-hash", ArtifactType: "vod", TenantID: "10000000-0000-0000-0000-000000000001", OriginClusterID: "cell-eu", SyncStatus: "synced", Format: "mkv",
			})
			if err != nil || (adopted == 1) != tc.served {
				t.Fatalf("adopting the artifact = %d, %v; want served %t", adopted, err, tc.served)
			}
			if !tc.served {
				return
			}
			var lifecycle, artifactID string
			if err := conn.QueryRowContext(t.Context(), `SELECT lifecycle, artifact_id FROM foghorn.media_object_authority_projection WHERE artifact_hash = 'artifact-hash'`).Scan(&lifecycle, &artifactID); err != nil || lifecycle != "active" || artifactID != restoredID {
				t.Fatalf("held authority %s %s, %v", lifecycle, artifactID, err)
			}
			if name == "deletion never arrived" {
				return
			}
			if _, err := store.Apply(t.Context(), resurrected); !errors.Is(err, ErrTombstoneTerminal) {
				t.Fatalf("the deleted authority came back: %v", err)
			}
		})
	}
}
