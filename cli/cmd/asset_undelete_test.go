package cmd

import (
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestAssetUndeleteReport(t *testing.T) {
	result := &foghornpb.UndeleteAssetResponse{
		ArtifactHash: "rec", ArtifactType: "dvr",
		Media: []*foghornpb.UndeletedMedia{
			{ArtifactHash: "rec", ArtifactType: "dvr", PlaybackId: "play-rec", PlaybackIdKept: true},
			{ArtifactHash: "part", ArtifactType: "chapter", ChapterId: "chapter-1", StartMs: 1, EndMs: 2, SizeBytes: 9, ProcessingError: "no boot"},
		},
		Refused: []*foghornpb.UndeleteRefusal{{ArtifactHash: "gone", Reason: "object missing, needs re-upload", NeedsReupload: true, ObjectKey: "vod/k", ObjectUrl: "s3://b/vod/k", ExpectedSizeBytes: 7}},
	}
	check := func(want ...string) {
		t.Helper()
		var out strings.Builder
		if err := writeAssetUndelete(&out, result, false); err != nil {
			t.Fatal(err)
		}
		for _, text := range want {
			if !strings.Contains(out.String(), text) {
				t.Errorf("report lacks %q:\n%s", text, out.String())
			}
		}
	}
	check("would restore 2 items (dry run, repeat with --apply)", "kept forever", "playback play-rec", "new, the original is not recorded", "chapter chapter-1", "comes back as failed, with its original: no boot", "NOT RESTORED gone: object missing, needs re-upload", `expected at s3://b/vod/k (key "vod/k") with 7 bytes`)
	result.Applied, result.RetentionUntil = true, timestamppb.New(time.Unix(0, 0))
	check("restored 2 items", "kept until 1970-01-01T00:00:00Z")
	result.Media = nil
	check("nothing can be restored yet")
	result.Refused = nil
	check("nothing deleted by retention to bring back")
}

func TestAssetInspectShowsADeletedAsset(t *testing.T) {
	var out strings.Builder
	deleted := timestamppb.New(time.Unix(0, 0))
	err := writeAssetInspect(&out, "", &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", ArtifactHash: "rec", DeletedAt: deleted},
		&foghornpb.InspectAssetResponse{
			TenantId: "tenant", ArtifactHash: "rec", ArtifactType: "dvr", Status: "deleted", DeletedAt: deleted, DeletionCause: "retention", PurgeVerdict: "keep",
			ObjectHeads: []*foghornpb.InspectedObjectHead{
				{ArtifactHash: "part", Role: "active", Key: "vod/a", Exists: true, SizeBytes: 9},
				{ArtifactHash: "part", Role: "index", Key: "vod/b"},
				{ArtifactHash: "part", Role: "original", Key: "vod/c", Error: "timeout"},
			},
		}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		"DELETED 1970-01-01T00:00:00Z by retention, bytes keep", "asset undelete",
		`part active   present 9 bytes  "vod/a"`, `part index    MISSING  "vod/b"`, `part original unknown (timeout)  "vod/c"`,
	} {
		if !strings.Contains(out.String(), text) {
			t.Errorf("report lacks %q:\n%s", text, out.String())
		}
	}
}
