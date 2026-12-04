package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/resolvers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	vodOwnerTenant   = "tenant-owner"
	vodOtherTenant   = "tenant-other"
	failedVodHash    = "20261201151145a1b2c3d4e5f60718"
	failedVodPlayID  = "pb-failed-upload"
	failedVodMessage = "AV process failed: decoder could not open input: moov atom not found"
)

// vodCatalogFake emulates Commodore's tenant-scoped storage catalog: a row is visible only to the
// tenant that owns it, and every request must name the caller's tenant.
func vodCatalogFake(t *testing.T) *clientstest.FakeCommodore {
	t.Helper()
	originalSize := int64(52_428_800)
	size := int64(10_485_760)
	duration := int64(61_000)
	width, height := int32(1920), int32(1080)
	failed := &commodorepb.StorageArtifactInfo{
		Kind:              "vod",
		Id:                failedVodHash,
		ArtifactHash:      failedVodHash,
		PlaybackId:        strPtr(failedVodPlayID),
		Title:             "Launch keynote",
		SecondaryLabel:    "keynote.mov",
		Status:            "failed",
		ErrorMessage:      strPtr(failedVodMessage),
		SizeBytes:         &size,
		DurationMs:        &duration,
		OriginalSizeBytes: &originalSize,
		CreatedAt:         timestamppb.New(mustTime(t, "2026-12-01T15:11:45Z")),
		UpdatedAt:         timestamppb.New(mustTime(t, "2026-12-01T15:20:00Z")),
		Tracks: []*commodorepb.MediaTrack{
			{Type: "video", Codec: "H264", Width: &width, Height: &height, Resolution: strPtr("1920x1080")},
			{Type: "audio", Codec: "AAC"},
		},
	}
	byTenant := map[string][]*commodorepb.StorageArtifactInfo{vodOwnerTenant: {failed}}
	return &clientstest.FakeCommodore{
		ListStorageArtifactsFn: func(ctx context.Context, req *commodorepb.ListStorageArtifactsRequest) (*commodorepb.ListStorageArtifactsResponse, error) {
			caller := ctxkeys.GetTenantID(ctx)
			if req.GetTenantId() != caller {
				t.Fatalf("catalog request tenant %q does not match caller %q", req.GetTenantId(), caller)
			}
			if len(req.GetKinds()) != 1 || req.GetKinds()[0] != "vod" {
				t.Fatalf("catalog request kinds = %v, want [vod]", req.GetKinds())
			}
			var out []*commodorepb.StorageArtifactInfo
			for _, a := range byTenant[caller] {
				if len(req.GetArtifactHashes()) > 0 && a.GetArtifactHash() != req.GetArtifactHashes()[0] {
					continue
				}
				if req.GetStatus() != "" && a.GetStatus() != req.GetStatus() {
					continue
				}
				out = append(out, a)
			}
			return &commodorepb.ListStorageArtifactsResponse{Artifacts: out, TotalCount: int32(len(out))}, nil
		},
		ResolveArtifactPlaybackIDFn: func(_ context.Context, playbackID string) (*commodorepb.ResolveArtifactPlaybackIDResponse, error) {
			if playbackID == failedVodPlayID {
				return &commodorepb.ResolveArtifactPlaybackIDResponse{Found: true, ArtifactHash: failedVodHash, TenantId: vodOwnerTenant, ContentType: "vod"}, nil
			}
			return &commodorepb.ResolveArtifactPlaybackIDResponse{}, nil
		},
		ResolveVodIDFn: func(_ context.Context, vodID string) (*commodorepb.ResolveVodIDResponse, error) {
			return &commodorepb.ResolveVodIDResponse{Found: true, VodHash: failedVodHash, TenantId: vodOwnerTenant}, nil
		},
	}
}

func vodAssetResolver(commo *clientstest.FakeCommodore) *resolvers.Resolver {
	return &resolvers.Resolver{Clients: clientstest.Clients(clientstest.WithCommodore(commo)), Logger: clientstest.DiscardLogger()}
}

func TestGetVodAssetReturnsFailedUploadErrorMessage(t *testing.T) {
	resolver := vodAssetResolver(vodCatalogFake(t))
	for _, id := range []string{failedVodHash, failedVodPlayID, globalid.Encode(globalid.TypeVodAsset, failedVodHash)} {
		result, data, err := handleGetVodAsset(clientstest.AuthedCtx(vodOwnerTenant), GetVodAssetInput{ID: id}, resolver)
		if err != nil || result == nil || result.IsError {
			t.Fatalf("get_vod_asset(%q): result=%+v err=%v text=%s", id, result, err, vodToolText(result))
		}
		encoded, marshalErr := json.Marshal(data)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		body := string(encoded)
		for _, want := range []string{
			`"status":"failed"`,
			`"error_message":"` + failedVodMessage + `"`,
			`"artifact_hash":"` + failedVodHash + `"`,
			`"original_file_retained":true`,
			`"duration_ms":61000`,
			`"created_at":"2026-12-01T15:11:45Z"`,
			`"resolution":"1920x1080"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("get_vod_asset(%q) result lacks %s: %s", id, want, body)
			}
		}
	}
}

func TestGetVodAssetHidesAnotherTenantsAsset(t *testing.T) {
	resolver := vodAssetResolver(vodCatalogFake(t))
	for _, id := range []string{failedVodHash, failedVodPlayID, globalid.Encode(globalid.TypeVodAsset, failedVodHash)} {
		result, data, err := handleGetVodAsset(clientstest.AuthedCtx(vodOtherTenant), GetVodAssetInput{ID: id}, resolver)
		if err != nil {
			t.Fatalf("get_vod_asset(%q) as another tenant returned a Go error: %v", id, err)
		}
		if result == nil || !result.IsError || data != nil {
			t.Fatalf("get_vod_asset(%q) exposed another tenant's asset: result=%+v data=%+v", id, result, data)
		}
		if text := vodToolText(result); strings.Contains(text, failedVodMessage) || !strings.Contains(text, "not found") {
			t.Fatalf("get_vod_asset(%q) as another tenant: %q", id, text)
		}
	}
}

func TestGetVodAssetRequiresAuth(t *testing.T) {
	resolver := vodAssetResolver(&clientstest.FakeCommodore{})
	if _, _, err := handleGetVodAsset(context.Background(), GetVodAssetInput{ID: failedVodHash}, resolver); err == nil {
		t.Fatal("get_vod_asset without a tenant must fail")
	}
	if _, _, err := handleListVodAssets(context.Background(), ListVodAssetsInput{}, resolver); err == nil {
		t.Fatal("list_vod_assets without a tenant must fail")
	}
}

func TestListVodAssetsFiltersFailedUploadsForTheCallerOnly(t *testing.T) {
	resolver := vodAssetResolver(vodCatalogFake(t))
	failedStatus := "failed"

	result, data, err := handleListVodAssets(clientstest.AuthedCtx(vodOwnerTenant), ListVodAssetsInput{Status: &failedStatus}, resolver)
	if err != nil || result == nil || result.IsError {
		t.Fatalf("list_vod_assets: result=%+v err=%v text=%s", result, err, vodToolText(result))
	}
	encoded, _ := json.Marshal(data)
	if !strings.Contains(string(encoded), failedVodMessage) || !strings.Contains(string(encoded), `"total_count":1`) {
		t.Fatalf("list_vod_assets did not return the failed upload: %s", encoded)
	}

	result, data, err = handleListVodAssets(clientstest.AuthedCtx(vodOtherTenant), ListVodAssetsInput{Status: &failedStatus}, resolver)
	if err != nil || result == nil || result.IsError {
		t.Fatalf("list_vod_assets as another tenant: result=%+v err=%v", result, err)
	}
	encoded, _ = json.Marshal(data)
	if strings.Contains(string(encoded), failedVodHash) || !strings.Contains(string(encoded), `"total_count":0`) {
		t.Fatalf("list_vod_assets exposed another tenant's asset: %s", encoded)
	}

	bogus := "broken"
	result, _, err = handleListVodAssets(clientstest.AuthedCtx(vodOwnerTenant), ListVodAssetsInput{Status: &bogus}, resolver)
	if err != nil || result == nil || !result.IsError {
		t.Fatalf("unknown status filter must be refused: result=%+v err=%v", result, err)
	}
}

func vodToolText(result *mcp.CallToolResult) string {
	if result == nil {
		return ""
	}
	return extractToolText(result)
}

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
