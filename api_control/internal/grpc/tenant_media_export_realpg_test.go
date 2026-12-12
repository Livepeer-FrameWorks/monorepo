//go:build schema_verify

package grpc

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
)

func TestAdminListTenantMediaCatalog_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	tenant, other, user := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`INSERT INTO commodore.dvr_recordings
		(tenant_id,user_id,dvr_hash,internal_name,playback_id,stream_internal_name)
		VALUES ($1,$2,'test-dvr','test-dvr-name','public-dvr','test-stream')`, tenant, user); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO commodore.dvr_chapter_playback
		(tenant_id,chapter_id,playback_id,artifact_hash,dvr_hash)
		VALUES ($1,'chapter-one','PublicChapter','chapter-artifact','test-dvr')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO commodore.vod_assets
		(tenant_id,user_id,vod_hash,internal_name,playback_id,filename)
		VALUES ($1,$2,'chapter-artifact','linked-chapter','PublicChapter','chapter.mkv'),
		       ($3,$2,'foreign-asset','foreign-vod','ForeignPlayback','other.mkv')`, tenant, user, other); err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{db: db, logger: logging.NewLogger()}
	resp, err := s.AdminListTenantMediaCatalog(operatorJWTCtx(), &commodorepb.AdminListTenantMediaCatalogRequest{TenantId: tenant})
	if err != nil || len(resp.GetEntries()) != 2 {
		t.Fatalf("tenant catalog = %v, %v", resp, err)
	}
	chapter := resp.GetEntries()[0]
	if chapter.GetArtifactType() != "chapter" || chapter.GetPlaybackId() != "PublicChapter" || chapter.GetDvrHash() != "test-dvr" {
		t.Fatalf("incorrect chapter association: %v", chapter)
	}
}
