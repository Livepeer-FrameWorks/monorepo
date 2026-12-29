package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

func TestAssetInspectResolvesTheChapterAndCollectsAllPages(t *testing.T) {
	const tenant = "00000000-0000-0000-0000-000000000001"
	var cursors []string
	src := assetInspectSource{
		resolve: func(_ context.Context, req *commodorepb.AdminResolveAssetRequest) (*commodorepb.AdminResolveAssetResponse, error) {
			if req.GetIdentifier() != "public-chapter" {
				t.Fatalf("identifier = %q", req.GetIdentifier())
			}
			return &commodorepb.AdminResolveAssetResponse{
				TenantId: tenant, ArtifactHash: "asset", ChapterId: "chapter", DvrHash: "dvr", OriginClusterId: "media-eu", PlaybackId: "public-chapter",
			}, nil
		},
		manifest: func(context.Context) (*inventory.Manifest, error) { return perCellFoghornManifest(), nil },
		inspect: func(_ context.Context, entry string, req *foghornpb.InspectAssetRequest) (*foghornpb.InspectAssetResponse, error) {
			if entry != "foghorn-eu" || req.GetTenantId() != tenant || req.GetArtifactHash() != "asset" || req.GetChapterId() != "chapter" {
				t.Fatalf("unexpected call to %q with %v", entry, req)
			}
			cursors = append(cursors, req.GetObjectCursor())
			page := &foghornpb.InspectAssetResponse{
				TenantId: tenant, ArtifactHash: "asset", ArtifactType: "chapter", DvrHash: "dvr",
				ObjectPrefix: "vod/tenant/asset/", InventoryStatus: "listed", ActiveObjectKey: "vod/tenant/asset/live",
			}
			if req.GetObjectCursor() == "" {
				page.Objects = []*foghornpb.InspectedStorageObject{{Key: "vod/tenant/asset/live", Role: "active", SizeBytes: 5 << 30}}
				page.NextObjectCursor = "next"
			} else {
				page.Objects = []*foghornpb.InspectedStorageObject{{Key: "vod/tenant/asset/old", Role: "orphan"}}
			}
			return page, nil
		},
	}
	var out bytes.Buffer
	if err := runAssetInspect(context.Background(), &out, src, "jwt", "public-chapter", "", true); err != nil {
		t.Fatal(err)
	}
	if len(cursors) != 2 || cursors[0] != "" || cursors[1] != "next" {
		t.Fatalf("cursors = %v", cursors)
	}
	if !json.Valid(out.Bytes()) || strings.Contains(out.String(), "next_object_cursor") {
		t.Fatalf("invalid report %s", out.String())
	}
	for _, want := range []string{`"playback_id": "public-chapter"`, `"role": "orphan"`, `"size_bytes": "5368709120"`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report missing %q in %s", want, out.String())
		}
	}
}

func TestAssetInspectRejectsRepeatedCursor(t *testing.T) {
	src := assetInspectSource{inspect: func(context.Context, string, *foghornpb.InspectAssetRequest) (*foghornpb.InspectAssetResponse, error) {
		return &foghornpb.InspectAssetResponse{TenantId: "tenant", ArtifactHash: "asset", NextObjectCursor: "repeat"}, nil
	}}
	_, err := collectAssetInventory(context.Background(), src, "jwt", "", &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", ArtifactHash: "asset"})
	if err == nil || !strings.Contains(err.Error(), "did not advance") {
		t.Fatalf("got %v", err)
	}
}

func TestAssetInspectTextAndRegistration(t *testing.T) {
	cmd, _, err := NewRootCmd().Find([]string{"asset", "inspect", "id"})
	if err != nil || cmd.Name() != "inspect" || cmd.Flags().Lookup("service") == nil {
		t.Fatalf("root command %v, %v", cmd, err)
	}
	var out bytes.Buffer
	err = writeAssetInspect(&out, "foghorn-eu", &commodorepb.AdminResolveAssetResponse{PlaybackId: "chapter-play"},
		&foghornpb.InspectAssetResponse{ArtifactHash: "asset", DvrHash: "dvr", InventoryStatus: "listed", Objects: []*foghornpb.InspectedStorageObject{
			{Key: "video.mkv.att-old", Role: "orphan", SizeBytes: 3 << 30},
			{Key: "video.mkv.dtsh.att-old", Role: "orphan", SizeBytes: 1024},
			{Key: "video.mkv.att-live", Role: "active", SizeBytes: 5},
		}}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"chapter-play", "DVR dvr", "listed", "orphan", "video.mkv.att-old", "Orphaned attempt copies 2  3221226496 bytes"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("text missing %q in %s", want, out.String())
		}
	}
}

// Inspection shows each node copy with its size and whether the stored index
// describes the stored media.
func TestAssetInspectShowsNodeCopiesAndIndexProblem(t *testing.T) {
	end, duration := int64(12778), int64(46800)
	var out bytes.Buffer
	err := writeAssetInspect(&out, "foghorn-us", &commodorepb.AdminResolveAssetResponse{PlaybackId: "chapter-play"},
		&foghornpb.InspectAssetResponse{ArtifactHash: "asset", DurationMs: &duration, IndexEndMs: &end,
			IndexProblem: "stored index tracks end at 12778 ms, the media lasts 46800 ms",
			NodeCopies:   []*foghornpb.InspectedNodeCopy{{NodeId: "edge-us-1", SizeBytes: 302819, Complete: true}, {NodeId: "edge-us-2"}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Duration 46800 ms", "Index ends at 12778 ms", "INDEX PROBLEM: stored index tracks end at 12778 ms",
		"Node copy edge-us-1 302819 bytes complete", "Node copy edge-us-2 size unknown partial"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("text missing %q in %s", want, out.String())
		}
	}
}

// Inspection shows each node's relay cache and its answer to the drop of a
// previous version, so an operator sees which node still holds or refuses it.
func TestAssetInspectShowsRelayCachesAndDropAnswers(t *testing.T) {
	size := int64(803014)
	var out bytes.Buffer
	err := writeAssetInspect(&out, "foghorn-us", &commodorepb.AdminResolveAssetResponse{PlaybackId: "chapter-play"},
		&foghornpb.InspectAssetResponse{ArtifactHash: "asset", SizeBytes: &size,
			RelayCaches: []*foghornpb.InspectedRelayCache{{NodeId: "edge-eu-1", TotalSizeBytes: 302819, CachedBytes: 64}},
			VersionDrops: []*foghornpb.InspectedVersionDrop{
				{NodeId: "edge-us-1", CurrentSizeBytes: size, Outcome: "refused", Reason: "lease held", TellCount: 2, NodeOnline: true},
				{NodeId: "edge-ap-1", CurrentSizeBytes: size, Outcome: "told", TellCount: 1},
			}}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Relay cache edge-eu-1 64 of 302819 bytes  (another version than the stored media)",
		"Drop edge-us-1 refused for 803014 bytes, told 2 times: lease held",
		"Drop edge-ap-1 told for 803014 bytes, told 1 times (offline)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("text missing %q in %s", want, out.String())
		}
	}
}
