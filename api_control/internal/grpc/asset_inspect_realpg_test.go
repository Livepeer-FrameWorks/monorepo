//go:build schema_verify

package grpc

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAdminResolveAsset_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	tenant, user := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`INSERT INTO commodore.dvr_recordings
		(tenant_id,user_id,dvr_hash,internal_name,playback_id,stream_internal_name,origin_cluster_id)
		VALUES ($1,$2,'test-dvr','test-dvr-name','public-dvr','test-stream','media-eu')`, tenant, user); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO commodore.dvr_chapter_playback
		(tenant_id,chapter_id,playback_id,artifact_hash,dvr_hash)
		VALUES ($1,'chapter-one','PublicChapter','chapter-artifact','test-dvr'),
		       ($1,'chapter-two','OtherChapter','other-artifact','test-dvr')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO commodore.vod_assets
		(tenant_id,user_id,vod_hash,internal_name,playback_id,filename)
		VALUES ($1,$2,'chapter-artifact','linked-chapter','PublicChapter','chapter.mkv')`, tenant, user); err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{db: db, logger: logging.NewLogger()}
	for _, tc := range []struct{ id, hash, chapter string }{
		{"publicchapter", "chapter-artifact", "chapter-one"},
		{"chapter-one", "chapter-artifact", "chapter-one"},
		{"other-artifact", "other-artifact", "chapter-two"},
		{"test-dvr", "test-dvr", ""},
	} {
		resp, err := s.AdminResolveAsset(operatorJWTCtx(), &commodorepb.AdminResolveAssetRequest{Identifier: tc.id})
		if err != nil || resp.GetTenantId() != tenant || resp.GetArtifactHash() != tc.hash || resp.GetChapterId() != tc.chapter || resp.GetOriginClusterId() != "media-eu" || resp.GetDvrHash() != "test-dvr" {
			t.Fatalf("lookup %q = %v, %v", tc.id, resp, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO commodore.clips
		(tenant_id,user_id,stream_id,clip_hash,internal_name,playback_id,title,start_time,duration,origin_cluster_id)
		VALUES ($1,$2,$2,'named-clip','named-clip-internal','NamedClip','Goal',1766093400000,90000,'media-eu')`, tenant, user); err != nil {
		t.Fatal(err)
	}
	clip, err := s.AdminResolveAsset(operatorJWTCtx(), &commodorepb.AdminResolveAssetRequest{Identifier: "named-clip"})
	if err != nil || clip.GetDownloadName().GetTitle() != "Goal" || clip.GetDownloadName().GetStartsAt().AsTime().UnixMilli() != 1766093400000 ||
		clip.GetDownloadName().GetEndsAt().AsTime().UnixMilli() != 1766093490000 {
		t.Fatalf("clip download name = %v, %v", clip.GetDownloadName(), err)
	}
	if dvr, dvrErr := s.AdminResolveAsset(operatorJWTCtx(), &commodorepb.AdminResolveAssetRequest{Identifier: "test-dvr"}); dvrErr != nil || dvr.GetDownloadName() != nil {
		t.Fatalf("a DVR is not downloadable, yet named %v (%v)", dvr.GetDownloadName(), dvrErr)
	}
	if _, err := s.AdminResolveAsset(operatorJWTCtx(), &commodorepb.AdminResolveAssetRequest{Identifier: "missing"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing lookup = %v", err)
	}
}
