//go:build schema_verify

package grpc

import (
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	restoredRecording = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	restoredChapter   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	oldRecordingID    = "20000000-0000-0000-0000-0000000000d1"
	oldChapterID      = "20000000-0000-0000-0000-0000000000d2"
)

// deleted leaves an asset the way its deletion does: the catalog row gone, a
// marker, and the signed authority with the identity it had.
func (f *retentionFixture) deleted(kind, hash, id, playbackID string, policy mediaauthoritypb.PlaybackPolicyKind) {
	f.t.Helper()
	f.exec(`INSERT INTO commodore.artifact_catalog_tombstones (tenant_id, kind, artifact_hash, origin_cluster_id, deletion_revision) VALUES ($1, $2, $3, 'cell-a', 50)`, retentionTenant, kind, hash)
	for version, authority := range []*mediaauthoritypb.MediaObjectAuthority{
		{Lifecycle: mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE, PlaybackPolicy: &mediaauthoritypb.PlaybackPolicy{Kind: policy}},
		{Lifecycle: mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_TOMBSTONE, PlaybackPolicy: denyPlaybackPolicy()},
	} {
		authority.TenantId, authority.UserId, authority.PlaybackId, authority.InternalName = retentionTenant, retentionUser, playbackID, "name-"+hash[:4]
		authority.Object = &mediaauthoritypb.MediaObjectAuthority_Artifact{Artifact: &mediaauthoritypb.ArtifactAuthority{ArtifactId: id, ArtifactHash: hash}}
		payload, err := proto.Marshal(authority)
		if err != nil {
			f.t.Fatal(err)
		}
		f.exec(`INSERT INTO commodore.media_authority_versions (authority_kind, authority_id, authority_version, payload_schema_version, payload, payload_sha256, source_revisions, issued_at, refresh_after, valid_until)
			VALUES ('media_object', $1, $2, 1, $3::bytea, sha256($3::bytea), '[]'::jsonb, NOW(), NOW() + INTERVAL '1 hour', NOW() + INTERVAL '2 hours')`,
			sharedauthority.ArtifactAuthorityID(id), version+1, payload)
	}
}

func restoreRequest(ended time.Time, dryRun bool) *commodorepb.RestoreExpiredMediaRequest {
	created := timestamppb.New(ended.Add(-time.Hour))
	return &commodorepb.RestoreExpiredMediaRequest{
		TenantId: retentionTenant, SourceClusterId: "cell-a", DryRun: dryRun,
		Retention: &commodorepb.MediaRetentionQuestion{ArtifactHash: restoredRecording, ArtifactType: "dvr", StreamInternalName: "live+retention",
			AnchorAt: timestamppb.New(ended), RetentionUntil: timestamppb.New(ended.Add(30 * 24 * time.Hour))},
		Assets: []*commodorepb.ExpiredMedia{
			{ArtifactHash: restoredRecording, ArtifactType: "dvr", ArtifactId: oldRecordingID, StreamInternalName: "live+retention", CreatedAt: created, DurationMs: 3600000},
			{ArtifactHash: restoredChapter, ArtifactType: "chapter", ArtifactId: oldChapterID, StreamInternalName: "live+retention", CreatedAt: created, ChapterId: "chapter-1", RecordingHash: restoredRecording},
		},
	}
}

func TestRestoreRefusesAClosedAccount_RealPG(t *testing.T) {
	f := newRetentionFixture(t)
	ended := time.Now().Add(-31 * 24 * time.Hour).UTC().Truncate(time.Second)
	f.accountPolicy("default_dvr_retention_days", 0, time.Hour)
	f.deleted("dvr", restoredRecording, oldRecordingID, "play-recording", mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_JWT)
	f.exec(`INSERT INTO commodore.tenant_account_states (tenant_id, closed_at) VALUES ($1, NOW())`, retentionTenant)
	for _, dryRun := range []bool{true, false} {
		if _, err := f.s.RestoreExpiredMedia(serviceCtx(), restoreRequest(ended, dryRun)); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("dry run %v: err = %v, want FailedPrecondition", dryRun, err)
		}
	}
	var rows int
	if err := f.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM commodore.dvr_recordings) + (SELECT COUNT(*) FROM commodore.vod_assets)`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("rows = %d, %v; a closed account got media back", rows, err)
	}
}

func TestRestoreExpiredRecording_RealPG(t *testing.T) {
	f := newRetentionFixture(t)
	ended := time.Now().Add(-31 * 24 * time.Hour).UTC().Truncate(time.Second)
	f.accountPolicy("default_dvr_retention_days", 0, time.Hour)
	f.deleted("dvr", restoredRecording, oldRecordingID, "play-recording", mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_JWT)
	f.deleted("vod", restoredChapter, oldChapterID, "play-chapter", mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_JWT)
	count := func(query string) int {
		t.Helper()
		var n int
		if err := f.db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
		return n
	}

	resolved, err := f.s.AdminResolveAsset(operatorJWTCtx(), &commodorepb.AdminResolveAssetRequest{Identifier: restoredRecording})
	if err != nil || resolved.GetDeletedAt() == nil || resolved.GetTenantId() != retentionTenant || resolved.GetOriginClusterId() != "cell-a" {
		t.Fatalf("a deleted recording resolves to %v, %v", resolved, err)
	}

	resp, err := f.s.RestoreExpiredMedia(serviceCtx(), restoreRequest(ended, true))
	if err != nil || len(resp.GetAssets()) != 2 || resp.GetAssets()[0].GetPlaybackId() != "play-recording" || resp.GetRetentionUntil() != nil {
		t.Fatalf("dry run = %v, %v", resp, err)
	}
	if n := count(`SELECT (SELECT COUNT(*) FROM commodore.dvr_recordings) + 2 - (SELECT COUNT(*) FROM commodore.artifact_catalog_tombstones)`); n != 0 {
		t.Fatal("a dry run changed the catalog")
	}

	for range 2 {
		if resp, err = f.s.RestoreExpiredMedia(serviceCtx(), restoreRequest(ended, false)); err != nil {
			t.Fatal(err)
		}
		if a := resp.GetAssets(); !a[0].GetPlaybackIdKept() || a[0].GetPlaybackId() != "play-recording" || a[1].GetPlaybackId() != "play-chapter" {
			t.Fatalf("restored as %v", a)
		}
	}
	if !resp.GetAssets()[1].GetAlreadyRegistered() {
		t.Fatal("a repeated restore registered the chapter again")
	}
	for what, query := range map[string]string{
		"recording": `SELECT COUNT(*) FROM commodore.dvr_recordings WHERE retention_until IS NULL AND retention_choice_days = 0 AND NOT retention_unresolved AND supersedes_id = '` + oldRecordingID + `'
			AND id <> supersedes_id AND restored_at IS NOT NULL AND catalog_revision = 50 AND internal_name = 'name-aaaa' AND requires_auth AND playback_policy->>'type' = 'jwt'`,
		"chapter": `SELECT COUNT(*) FROM commodore.vod_assets WHERE origin_type = 'dvr_chapter' AND origin_id = 'chapter-1' AND supersedes_id = '` + oldChapterID + `' AND catalog_revision = 50
			AND requires_auth AND retention_until IS NULL AND NOT library_visible`,
		"chapter playback ID": `SELECT COUNT(*) FROM commodore.dvr_chapter_playback WHERE chapter_id = 'chapter-1' AND playback_id = 'play-chapter' AND dvr_hash = '` + restoredRecording + `'`,
		"no markers":          `SELECT 1 - COUNT(*) FROM commodore.artifact_catalog_tombstones`,
	} {
		if count(query) != 1 {
			t.Errorf("%s is not restored", what)
		}
	}

	// The deletion delivered once more is stale; the cell's next state applies.
	for _, revision := range []int64{50, 51} {
		if _, err := f.s.UpdateArtifactCatalogSnapshot(serviceCtx(), &commodorepb.UpdateArtifactCatalogSnapshotRequest{
			TenantId: retentionTenant, AssetType: commodorepb.ArtifactAssetType_ARTIFACT_ASSET_TYPE_DVR, AssetKey: restoredRecording, SourceClusterId: proto.String("cell-a"),
			SourceRevision: revision, Deleted: revision == 50, LifecycleStatus: proto.String("completed"),
		}); err != nil {
			t.Fatal(err)
		}
		if count(`SELECT COUNT(*) FROM commodore.dvr_recordings`) != 1 {
			t.Fatalf("revision %d removed the restored recording", revision)
		}
	}
	if count(`SELECT COUNT(*) FROM commodore.dvr_recordings WHERE catalog_revision = 51 AND lifecycle_status = 'completed'`) != 1 {
		t.Fatal("the cell's state after the restore was not applied")
	}

	var id string
	if err := f.db.QueryRowContext(t.Context(), `SELECT id::text FROM commodore.dvr_recordings`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	row, err := commodoredb.New(f.db).GetArtifactMediaAuthoritySource(t.Context(), id)
	if err != nil || row.AgeSeconds > 60 {
		t.Fatalf("a restored recording is as young as its restore: %+v, %v", row, err)
	}
	source, err := buildArtifactAuthorityPayload(row, denyPlaybackPolicy(), mediaauthoritypb.AuthorityLifecycle_AUTHORITY_LIFECYCLE_ACTIVE)
	if err != nil || source.GetArtifact().GetSupersedesArtifactId() != oldRecordingID {
		t.Fatalf("the signed authority names %v, %v", source.GetArtifact(), err)
	}
}

func TestRestoreExpiredMediaRefusals_RealPG(t *testing.T) {
	ended := time.Now().Add(-31 * 24 * time.Hour).UTC().Truncate(time.Second)
	for name, tc := range map[string]struct {
		days    int
		billing error
		change  func(*retentionFixture, *commodorepb.RestoreExpiredMediaRequest)
		want    codes.Code
	}{
		"retention ended as chosen": {days: 30, want: codes.FailedPrecondition},
		"plan unknown":              {days: 0, billing: status.Error(codes.Unavailable, "down"), want: codes.Unavailable},
		"stream deleted": {want: codes.FailedPrecondition, change: func(f *retentionFixture, _ *commodorepb.RestoreExpiredMediaRequest) {
			f.exec(`UPDATE commodore.streams SET deleted_at = NOW()`)
		}},
		"another cluster's asset": {want: codes.PermissionDenied, change: func(_ *retentionFixture, req *commodorepb.RestoreExpiredMediaRequest) { req.SourceClusterId = "cell-b" }},
		"another asset's identity": {want: codes.FailedPrecondition, change: func(_ *retentionFixture, req *commodorepb.RestoreExpiredMediaRequest) {
			req.Assets[0].ArtifactId = oldChapterID
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			f.billing = tc.billing
			f.accountPolicy("default_dvr_retention_days", tc.days, time.Hour)
			f.deleted("dvr", restoredRecording, oldRecordingID, "play-recording", mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_PUBLIC)
			f.deleted("vod", restoredChapter, oldChapterID, "play-chapter", mediaauthoritypb.PlaybackPolicyKind_PLAYBACK_POLICY_KIND_PUBLIC)
			req := restoreRequest(ended, false)
			if tc.change != nil {
				tc.change(f, req)
			}
			if _, err := f.s.RestoreExpiredMedia(serviceCtx(), req); status.Code(err) != tc.want {
				t.Fatalf("restore = %v, want %s", err, tc.want)
			}
			var rows int
			if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commodore.dvr_recordings`).Scan(&rows); err != nil || rows != 0 {
				t.Fatalf("%d recordings registered by a refused restore, %v", rows, err)
			}
		})
	}
}

// Clips and uploads come back too. An upload whose access is not recorded any
// more needs a signed token until the customer sets a policy.
func TestRestoreExpiredClipAndUpload_RealPG(t *testing.T) {
	ended := time.Now().Add(-31 * 24 * time.Hour).UTC().Truncate(time.Second)
	for kind, table := range map[string]string{"clip": "clips", "vod": "vod_assets"} {
		f := newRetentionFixture(t)
		if kind == "clip" {
			f.accountPolicy("default_clip_retention_days", 0, 60*24*time.Hour)
		}
		resp, err := f.s.RestoreExpiredMedia(serviceCtx(), &commodorepb.RestoreExpiredMediaRequest{
			TenantId: retentionTenant, SourceClusterId: "cell-a",
			Retention: &commodorepb.MediaRetentionQuestion{ArtifactHash: restoredChapter, ArtifactType: kind, StreamInternalName: "live+retention",
				AnchorAt: timestamppb.New(ended), RetentionUntil: timestamppb.New(ended.Add(30 * 24 * time.Hour))},
			Assets: []*commodorepb.ExpiredMedia{{ArtifactHash: restoredChapter, ArtifactType: kind, InternalName: "n", UserId: retentionUser, StreamInternalName: "live+retention",
				CreatedAt: timestamppb.New(ended), StartMs: 1, DurationMs: 2, Filename: "a.mp4"}},
		})
		if err != nil || resp.GetAssets()[0].GetPlaybackIdKept() || resp.GetAssets()[0].GetPlaybackId() == "" {
			t.Fatalf("%s restored as %v, %v", kind, resp, err)
		}
		var protected bool
		if err := f.db.QueryRowContext(t.Context(), `SELECT requires_auth FROM commodore.`+table+` WHERE retention_until IS NULL`).Scan(&protected); err != nil || protected != (kind == "vod") {
			t.Fatalf("%s protected %t, %v", kind, protected, err)
		}
	}
}
