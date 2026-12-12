package cmd

import (
	"strings"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

func TestAssetRefinalizeRequiresAChapter(t *testing.T) {
	identity := &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", DvrHash: "recording"}
	if _, err := chapterRefinalizeRequest(identity); err == nil {
		t.Fatal("parent recording was accepted without a chapter")
	}
	identity.ChapterId = "chapter"
	request, err := chapterRefinalizeRequest(identity)
	if err != nil || !request.GetRefinalizeStoredSource() || request.GetChapterId() != "chapter" || request.GetTenantId() != "tenant" {
		t.Fatalf("invalid refinalize request: %v, %v", request, err)
	}
	result := &foghornpb.ResetFailedDVRChaptersResponse{Chapters: []*foghornpb.ResetDVRChapter{{ChapterId: "chapter"}}}
	var body strings.Builder
	if writeErr := writeAssetRefinalize(&body, result, false); writeErr != nil || !strings.Contains(body.String(), "Queued chapter chapter") {
		t.Fatalf("incorrect report: %q, %v", body.String(), writeErr)
	}
}
