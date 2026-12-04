package tools

import (
	"context"
	"fmt"
	"strings"

	"frameworks/api_gateway/internal/catalogview"
	"frameworks/api_gateway/internal/mcp/mcperrors"
	"frameworks/api_gateway/internal/resolvers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const vodAssetNotFound = "VOD asset not found in this account. Use the asset ID shown in the dashboard library (30 characters, starting with the upload date) or call list_vod_assets."

func registerVODAssetLookupTools(server *mcp.Server, resolver *resolvers.Resolver) {
	addTool(server,
		&mcp.Tool{
			Name:        "get_vod_asset",
			Description: "Read one VOD asset's processing state: status, error_message for a failed upload, processing_wait_reason while queued, duration, track summary, timestamps and whether the original upload is retained. Accepts the asset ID (artifact hash), its relay ID, its playback ID, or an upload_id from create_vod_upload.",
		},
		func(ctx context.Context, _ *mcp.CallToolRequest, args GetVodAssetInput) (*mcp.CallToolResult, any, error) {
			return handleGetVodAsset(ctx, args, resolver)
		},
	)
	addTool(server,
		&mcp.Tool{
			Name:        "list_vod_assets",
			Description: "List the account's VOD assets, newest first, with status and error_message. Filter by status (ready, processing, failed, expired) or a title/filename search; paginate with first and offset.",
		},
		func(ctx context.Context, _ *mcp.CallToolRequest, args ListVodAssetsInput) (*mcp.CallToolResult, any, error) {
			return handleListVodAssets(ctx, args, resolver)
		},
	)
}

// GetVodAssetInput identifies one VOD asset. Exactly one of id or upload_id is used; id wins.
type GetVodAssetInput struct {
	ID       string `json:"id,omitempty" jsonschema:"Asset ID (artifact hash, the 30-character ID in the dashboard library and upload events), VodAsset relay ID, or playback ID"`
	UploadID string `json:"upload_id,omitempty" jsonschema:"Upload session ID returned by create_vod_upload, when the asset ID is not known"`
}

// ListVodAssetsInput filters and pages the account's VOD assets.
type ListVodAssetsInput struct {
	Status *string `json:"status,omitempty" jsonschema:"Lifecycle status filter: ready, processing, failed or expired"`
	Search *string `json:"search,omitempty" jsonschema:"Match against title or filename"`
	First  *int    `json:"first,omitempty" jsonschema:"Page size, 1-100 (default 25)"`
	Offset *int    `json:"offset,omitempty" jsonschema:"Rows to skip; use next_offset from the previous page"`
}

// VodAssetTrack is one finalized track of a VOD asset. source_track is set on derived tracks
// (renditions, transcodes) and names the original track they came from.
type VodAssetTrack struct {
	Type        string   `json:"type"`
	Codec       string   `json:"codec"`
	Resolution  *string  `json:"resolution,omitempty"`
	Width       *int32   `json:"width,omitempty"`
	Height      *int32   `json:"height,omitempty"`
	FPS         *float64 `json:"fps,omitempty"`
	BitrateKbps *int32   `json:"bitrate_kbps,omitempty"`
	Channels    *int32   `json:"channels,omitempty"`
	SampleRate  *int32   `json:"sample_rate,omitempty"`
	SourceTrack *string  `json:"source_track,omitempty"`
}

// VodAssetDetail is the processing view of a VOD asset returned by get_vod_asset and
// list_vod_assets. status is the catalog's derived lifecycle status (ready, processing, failed,
// expired, or an upload-phase value).
type VodAssetDetail struct {
	ID                   string          `json:"id"`
	ArtifactHash         string          `json:"artifact_hash"`
	PlaybackID           string          `json:"playback_id,omitempty"`
	Title                string          `json:"title,omitempty"`
	Filename             string          `json:"filename,omitempty"`
	Description          string          `json:"description,omitempty"`
	Status               string          `json:"status"`
	ErrorMessage         *string         `json:"error_message,omitempty"`
	ProcessingWaitReason *string         `json:"processing_wait_reason,omitempty"`
	CreatedAt            string          `json:"created_at,omitempty"`
	UpdatedAt            string          `json:"updated_at,omitempty"`
	ExpiresAt            *string         `json:"expires_at,omitempty"`
	DurationMs           *int64          `json:"duration_ms,omitempty"`
	SizeBytes            *int64          `json:"size_bytes,omitempty"`
	Resolution           *string         `json:"resolution,omitempty"`
	VideoCodec           *string         `json:"video_codec,omitempty"`
	AudioCodec           *string         `json:"audio_codec,omitempty"`
	BitrateKbps          *int            `json:"bitrate_kbps,omitempty"`
	Tracks               []VodAssetTrack `json:"tracks"`
	OriginalFileRetained bool            `json:"original_file_retained"`
	OriginalSizeBytes    *int64          `json:"original_size_bytes,omitempty"`
	StorageLocation      *string         `json:"storage_location,omitempty"`
	SyncStatus           *string         `json:"sync_status,omitempty"`
	IsFinalized          *bool           `json:"is_finalized,omitempty"`
}

// ListVodAssetsResult is one page of list_vod_assets.
type ListVodAssetsResult struct {
	Assets     []VodAssetDetail `json:"assets"`
	TotalCount int              `json:"total_count"`
	HasMore    bool             `json:"has_more"`
	NextOffset *int             `json:"next_offset,omitempty"`
}

func handleGetVodAsset(ctx context.Context, args GetVodAssetInput, resolver *resolvers.Resolver) (*mcp.CallToolResult, any, error) {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	id := strings.TrimSpace(args.ID)
	uploadID := strings.TrimSpace(args.UploadID)
	if id == "" && uploadID == "" {
		return toolError("id or upload_id is required")
	}

	if id == "" {
		status, err := resolver.DoGetVodUploadStatusProto(ctx, uploadID)
		if err != nil {
			return toolRPCError(err, "Failed to read VOD upload")
		}
		id = status.GetArtifactHash()
		if id == "" {
			return toolError(vodAssetNotFound)
		}
	}

	if typ, _, ok := globalid.Decode(id); ok {
		if typ != globalid.TypeVodAsset {
			return toolError(fmt.Sprintf("id is a %s relay ID, not a VOD asset", typ))
		}
		hash, err := resolveVodIdentifier(ctx, id, resolver.Clients)
		if err != nil {
			return toolError(vodAssetNotFound)
		}
		id = hash
	}

	asset, err := lookupVodAsset(ctx, resolver, tenantID, id)
	if err != nil {
		return toolRPCError(err, "Failed to read VOD asset")
	}
	if asset == nil {
		// Not an asset ID of this tenant; try it as a playback ID owned by this tenant.
		resolved, rErr := resolver.Clients.Commodore.ResolveArtifactPlaybackID(ctx, id)
		if rErr != nil || resolved == nil || !resolved.GetFound() ||
			resolved.GetTenantId() != tenantID || resolved.GetContentType() != "vod" || resolved.GetArtifactHash() == "" {
			return toolError(vodAssetNotFound)
		}
		asset, err = lookupVodAsset(ctx, resolver, tenantID, resolved.GetArtifactHash())
		if err != nil {
			return toolRPCError(err, "Failed to read VOD asset")
		}
		if asset == nil {
			return toolError(vodAssetNotFound)
		}
	}
	return toolSuccess(vodAssetDetailFromCatalog(asset))
}

// lookupVodAsset is an exact-hash read of the caller's VOD catalog; nil means no such asset for
// this tenant.
func lookupVodAsset(ctx context.Context, resolver *resolvers.Resolver, tenantID, hash string) (*commodorepb.StorageArtifactInfo, error) {
	resp, err := resolver.Clients.Commodore.ListStorageArtifacts(ctx, &commodorepb.ListStorageArtifactsRequest{
		TenantId:       tenantID,
		ArtifactHashes: []string{hash},
		Kinds:          []string{"vod"},
		Limit:          1,
	})
	if err != nil {
		return nil, err
	}
	for _, artifact := range resp.GetArtifacts() {
		if artifact.GetArtifactHash() == hash {
			return artifact, nil
		}
	}
	return nil, nil
}

func handleListVodAssets(ctx context.Context, args ListVodAssetsInput, resolver *resolvers.Resolver) (*mcp.CallToolResult, any, error) {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	req := &commodorepb.ListStorageArtifactsRequest{
		TenantId: tenantID,
		Kinds:    []string{"vod"},
		Limit:    25,
	}
	if args.Status != nil {
		status := strings.ToLower(strings.TrimSpace(*args.Status))
		switch status {
		case "", "ready", "processing", "failed", "expired":
			req.Status = status
		default:
			return toolError("status must be one of ready, processing, failed, expired")
		}
	}
	if args.Search != nil {
		req.Search = strings.TrimSpace(*args.Search)
	}
	if args.First != nil {
		if *args.First < 1 || *args.First > 100 {
			return toolError("first must be between 1 and 100")
		}
		req.Limit = int32(*args.First)
	}
	if args.Offset != nil {
		if *args.Offset < 0 {
			return toolError("offset must not be negative")
		}
		req.Offset = int32(*args.Offset)
	}

	resp, err := resolver.Clients.Commodore.ListStorageArtifacts(ctx, req)
	if err != nil {
		return toolRPCError(err, "Failed to list VOD assets")
	}
	out := ListVodAssetsResult{
		Assets:     make([]VodAssetDetail, 0, len(resp.GetArtifacts())),
		TotalCount: int(resp.GetTotalCount()),
		HasMore:    resp.GetHasNextPage(),
	}
	for _, artifact := range resp.GetArtifacts() {
		out.Assets = append(out.Assets, vodAssetDetailFromCatalog(artifact))
	}
	if out.HasMore {
		next := int(req.GetOffset()) + len(out.Assets)
		out.NextOffset = &next
	}
	return toolSuccess(out)
}

func vodAssetDetailFromCatalog(a *commodorepb.StorageArtifactInfo) VodAssetDetail {
	hash := a.GetArtifactHash()
	if hash == "" {
		hash = a.GetId()
	}
	detail := VodAssetDetail{
		ID:                   globalid.Encode(globalid.TypeVodAsset, hash),
		ArtifactHash:         a.GetArtifactHash(),
		PlaybackID:           a.GetPlaybackId(),
		Title:                a.GetTitle(),
		Filename:             a.GetSecondaryLabel(),
		Description:          a.GetDescription(),
		Status:               strings.ToLower(strings.TrimSpace(a.GetStatus())),
		ErrorMessage:         nonEmptyStringPtr(a.GetErrorMessage()),
		ProcessingWaitReason: nonEmptyStringPtr(a.GetProcessingWaitReason()),
		DurationMs:           a.DurationMs,
		SizeBytes:            a.SizeBytes,
		Tracks:               make([]VodAssetTrack, 0, len(a.GetTracks())),
		OriginalFileRetained: a.GetOriginalSizeBytes() > 0,
		StorageLocation:      a.StorageLocation,
		SyncStatus:           a.SyncStatus,
		IsFinalized:          a.IsFinalized,
	}
	if a.GetOriginalSizeBytes() > 0 {
		size := a.GetOriginalSizeBytes()
		detail.OriginalSizeBytes = &size
	}
	if a.CreatedAt != nil {
		detail.CreatedAt = a.GetCreatedAt().AsTime().UTC().Format(timeRFC3339Nano)
	}
	if a.UpdatedAt != nil {
		detail.UpdatedAt = a.GetUpdatedAt().AsTime().UTC().Format(timeRFC3339Nano)
	}
	if a.ExpiresAt != nil {
		expires := a.GetExpiresAt().AsTime().UTC().Format(timeRFC3339Nano)
		detail.ExpiresAt = &expires
	}
	detail.Resolution, detail.VideoCodec, detail.AudioCodec, detail.BitrateKbps = catalogview.TrackSummary(a.GetTracks())
	for _, t := range a.GetTracks() {
		if t == nil {
			continue
		}
		detail.Tracks = append(detail.Tracks, VodAssetTrack{
			Type:        t.GetType(),
			Codec:       t.GetCodec(),
			Resolution:  t.Resolution,
			Width:       t.Width,
			Height:      t.Height,
			FPS:         t.Fps,
			BitrateKbps: t.BitrateKbps,
			Channels:    t.Channels,
			SampleRate:  t.SampleRate,
			SourceTrack: t.SourceTrack,
		})
	}
	return detail
}

func nonEmptyStringPtr(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
