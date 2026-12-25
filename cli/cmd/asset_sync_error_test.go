package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const outsideOriginSyncError = "freeze not assigned: copies_outside_origin_cluster: every complete copy is outside origin cluster media-eu (nodes byoc-1)"

// A chapter whose freeze was refused on every pass for two days showed only "Sync failed" or "pending".
// The inspection shows why the media is not stored, how often it was tried and when.
func TestAssetInspectShowsWhyTheMediaIsNotStored(t *testing.T) {
	var out bytes.Buffer
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	err := writeAssetInspect(&out, "foghorn-eu", &commodorepb.AdminResolveAssetResponse{},
		&foghornpb.InspectAssetResponse{ArtifactHash: "asset", SyncStatus: "failed", SyncError: outsideOriginSyncError,
			SyncFailureCount: 7, LastSyncAttempt: timestamppb.New(at)}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{outsideOriginSyncError, "attempts 7", "2026-12-24T10:00:00Z"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("text missing %q in %s", want, out.String())
		}
	}
}

// The DVR diagnosis names why a chapter's playback media is not stored next to its sync state.
func TestDVRDiagnosisShowsWhyAChapterIsNotStored(t *testing.T) {
	d := &foghornpb.DiagnoseDVRResponse{
		Recording: &foghornpb.DVRRecordingDiagnosis{DvrHash: "dvr"},
		Segments:  &foghornpb.DVRSegmentSummary{},
		Chapters: []*foghornpb.DVRChapterDiagnosis{{
			ChapterId: "chapter-1", State: "finalized", PlaybackArtifactHash: "chapter-pb",
			PlaybackSyncStatus: "failed", PlaybackSyncError: outsideOriginSyncError,
		}},
	}
	var out bytes.Buffer
	renderDVRDiagnosis(&out, &commodorepb.ResolveDVRHashResponse{Found: true}, "foghorn-eu", d)
	if !strings.Contains(out.String(), "sync_error=\""+outsideOriginSyncError+"\"") {
		t.Fatalf("chapter line misses the sync error:\n%s", out.String())
	}
}
