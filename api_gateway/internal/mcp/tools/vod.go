package tools

import (
	"context"
	"fmt"
	"time"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/mcp/mcperrors"
	"frameworks/api_gateway/internal/mcp/preflight"
	"frameworks/api_gateway/internal/resolvers"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// RegisterVODTools registers VOD upload-related MCP tools.
func RegisterVODTools(server *mcp.Server, clients *clients.ServiceClients, resolver *resolvers.Resolver, checker *preflight.Checker, logger logging.Logger) {
	addTool(server, &mcp.Tool{Name: "get_vod_original_download", Description: "Create a 15-minute attachment download of a retained original upload. Authenticated tenant access; rate limited; unmetered."}, func(ctx context.Context, _ *mcp.CallToolRequest, args DeleteVodAssetInput) (*mcp.CallToolResult, any, error) {
		result, err := resolver.DoCreateVodOriginalDownload(ctx, args.ArtifactHash)
		if err != nil {
			return toolError(err.Error())
		}
		switch value := result.(type) {
		case *model.VodOriginalDownload:
			return toolSuccess(VodOriginalDownloadResult{URL: value.URL, ExpiresAt: value.ExpiresAt.Format("2006-01-02T15:04:05Z07:00"), SizeBytes: int64(value.SizeBytes), Filename: value.Filename})
		case *model.ValidationError:
			return toolError(value.Message)
		case *model.NotFoundError:
			return toolError(value.Message)
		default:
			return toolError("Original download unavailable")
		}
	})
	addTool(server, &mcp.Tool{Name: "get_media_download", Description: "Create a 15-minute attachment download of a saved recording chapter, a clip, or a processed VOD. Accepts the artifact hash, catalog ID, or a chapter's playback ID. The file is the stored media (.mkv for chapters) with a readable name; independent of playback access rules, not metered as viewing, and shares the original-download rate limit."}, func(ctx context.Context, _ *mcp.CallToolRequest, args GetMediaDownloadInput) (*mcp.CallToolResult, any, error) {
		return handleGetMediaDownload(ctx, args, resolver)
	})
	addTool(server, &mcp.Tool{Name: "delete_vod_original", Description: "Remove access to a VOD's retained original and schedule its permanent storage deletion. Processed playback is kept. Cannot be undone."}, func(ctx context.Context, _ *mcp.CallToolRequest, args DeleteVodOriginalInput) (*mcp.CallToolResult, any, error) {
		if result, meta, err := requireConfirmation(args.Confirm, "DELETE ORIGINAL"); result != nil || meta != nil || err != nil {
			return result, meta, err
		}
		result, err := resolver.DoDeleteVodOriginal(ctx, args.ArtifactHash)
		if err != nil {
			return toolError(err.Error())
		}
		switch value := result.(type) {
		case *model.DeleteSuccess:
			return toolSuccess(value)
		case *model.ValidationError:
			return toolError(value.Message)
		case *model.NotFoundError:
			return toolError(value.Message)
		default:
			return toolError("Original deletion unavailable")
		}
	})

	// create_vod_upload - Initiate multipart upload (requires balance)
	addTool(server,
		&mcp.Tool{
			Name:        "create_vod_upload",
			Description: "Initiate a VOD asset upload. Returns presigned URLs for multipart upload. Use this to upload video files for on-demand playback.",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args CreateVodUploadInput) (*mcp.CallToolResult, any, error) {
			return handleCreateVodUpload(ctx, args, resolver, checker, logger)
		},
	)

	// import_vod_asset - Import a video from a URL (requires balance)
	addTool(server,
		&mcp.Tool{
			Name:        "import_vod_asset",
			Description: "Import a video from a public https or http URL as a VOD asset. The processing node reads the file from the URL (the server must support range requests); the asset starts in PROCESSING and reports upload.ready or upload.failed.",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args ImportVodAssetInput) (*mcp.CallToolResult, any, error) {
			return handleImportVodAsset(ctx, args, resolver, checker, logger)
		},
	)

	// complete_vod_upload - Finalize upload (auth only - upload already authorized)
	addTool(server,
		&mcp.Tool{
			Name:        "complete_vod_upload",
			Description: "Complete a VOD upload after all parts are uploaded. Triggers processing and returns the asset with playback ID.",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args CompleteVodUploadInput) (*mcp.CallToolResult, any, error) {
			return handleCompleteVodUpload(ctx, args, resolver, checker, logger)
		},
	)

	// abort_vod_upload - Cancel upload (auth only)
	addTool(server,
		&mcp.Tool{
			Name:        "abort_vod_upload",
			Description: "Abort an in-progress VOD upload. Cleans up any uploaded parts.",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args AbortVodUploadInput) (*mcp.CallToolResult, any, error) {
			return handleAbortVodUpload(ctx, args, resolver, logger)
		},
	)

	// delete_vod_asset - Delete an existing VOD asset (auth only)
	addTool(server,
		&mcp.Tool{
			Name:        "delete_vod_asset",
			Description: "Delete a VOD asset. This action cannot be undone.",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args DeleteVodAssetInput) (*mcp.CallToolResult, any, error) {
			return handleDeleteVodAsset(ctx, args, resolver, checker, logger)
		},
	)

	// get_vod_upload_status - Read server-authoritative state of an in-flight upload
	addTool(server,
		&mcp.Tool{
			Name:        "get_vod_upload_status",
			Description: "Read the server-authoritative state of an in-flight VOD upload, including which parts S3 has already received and which parts are still missing. Returns a recommendedAction (retry_missing_parts | restart_expired | wait_processing | ready | complete_upload) so callers know what to do next.",
		},
		func(ctx context.Context, req *mcp.CallToolRequest, args GetVodUploadStatusInput) (*mcp.CallToolResult, any, error) {
			return handleGetVodUploadStatus(ctx, args, resolver, logger)
		},
	)

	registerVODAssetLookupTools(server, resolver)
}

// CreateVodUploadInput represents input for create_vod_upload tool.
type CreateVodUploadInput struct {
	KeepOriginal    *bool   `json:"keep_original,omitempty" jsonschema:"Keep the byte-identical original; omit to inherit the account policy"`
	TranscodeLadder *string `json:"transcode_ladder,omitempty" jsonschema:"Allowed ladder name; omit to inherit"`
	Filename        string  `json:"filename" jsonschema:"Original filename of the video"`
	SizeBytes       int     `json:"size_bytes" jsonschema:"File size in bytes"`
	ContentType     *string `json:"content_type,omitempty" jsonschema:"MIME type (e.g. video/mp4)"`
	Title           *string `json:"title,omitempty" jsonschema:"Display title for the asset"`
	Description     *string `json:"description,omitempty" jsonschema:"Asset description"`
}

// CreateVodUploadResult represents the result of initiating a VOD upload.
type CreateVodUploadResult struct {
	KeepOriginal *bool           `json:"keep_original,omitempty"`
	UploadID     string          `json:"upload_id"`
	PlaybackID   string          `json:"playback_id"`
	ArtifactHash string          `json:"artifact_hash"`
	ID           *string         `json:"id,omitempty"`
	PartSize     int64           `json:"part_size"`
	Parts        []VodUploadPart `json:"parts"`
	ExpiresAt    string          `json:"expires_at"`
	Message      string          `json:"message"`
}

// VodUploadPart represents a single upload part with its presigned URL.
type VodUploadPart struct {
	PartNumber   int    `json:"part_number"`
	PresignedURL string `json:"presigned_url"`
}

func handleCreateVodUpload(ctx context.Context, args CreateVodUploadInput, resolver *resolvers.Resolver, checker *preflight.Checker, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}

	// Rated work requires funded prepaid credit or eligible postpaid admission.
	if err := checker.RequireBalance(ctx); err != nil {
		if pfe, ok := preflight.IsPreflightError(err); ok {
			return toolErrorWithResolution(pfe.Blocker)
		}
		return toolError(fmt.Sprintf("Failed to check balance: %v", err))
	}

	// Validate required fields
	if args.Filename == "" {
		return toolError("filename is required")
	}
	if args.SizeBytes <= 0 {
		return toolError("size_bytes must be positive")
	}

	// Build GraphQL input
	input := model.CreateVodUploadInput{
		KeepOriginal: args.KeepOriginal, TranscodeLadder: args.TranscodeLadder,
		Filename:    args.Filename,
		SizeBytes:   float64(args.SizeBytes),
		ContentType: args.ContentType,
		Title:       args.Title,
		Description: args.Description,
	}

	// Call resolver
	result, err := resolver.DoCreateVodUpload(ctx, input)
	if err != nil {
		logger.WithError(err).Warn("Failed to create VOD upload")
		return toolRPCError(err, "Failed to create VOD upload")
	}

	// Handle error results
	switch r := result.(type) {
	case *model.ValidationError:
		return toolError(r.Message)
	case *model.VodUploadSession:
		parts := make([]VodUploadPart, len(r.Parts))
		for i, p := range r.Parts {
			parts[i] = VodUploadPart{
				PartNumber:   int(p.PartNumber),
				PresignedURL: p.PresignedUrl,
			}
		}

		output := CreateVodUploadResult{
			KeepOriginal: r.KeepOriginal,
			UploadID:     r.ID,
			PlaybackID:   r.PlaybackID,
			ArtifactHash: r.ArtifactHash,
			PartSize:     int64(r.PartSize),
			Parts:        parts,
			ExpiresAt:    r.ExpiresAt.Format("2006-01-02T15:04:05Z"),
			Message:      fmt.Sprintf("Upload session created. Upload %d parts using the presigned URLs, then call complete_vod_upload.", len(parts)),
		}
		if r.KeepOriginal != nil && !*r.KeepOriginal && args.KeepOriginal != nil && *args.KeepOriginal {
			output.Message += " Only the processed video will be kept; this upload will not retain the original."
		}
		if r.KeepOriginal != nil && !*r.KeepOriginal && (args.KeepOriginal == nil || !*args.KeepOriginal) {
			output.Message += " This upload keeps only the processed video; no original upload will be retained."
		}
		if r.ArtifactHash != "" {
			relay := globalid.Encode(globalid.TypeVodAsset, r.ArtifactHash)
			output.ID = &relay
		}
		return toolSuccess(output)
	default:
		return toolError("Unexpected result type from VOD upload")
	}
}

// ImportVodAssetInput represents input for import_vod_asset tool.
type ImportVodAssetInput struct {
	TranscodeLadder *string `json:"transcode_ladder,omitempty" jsonschema:"Allowed ladder name; omit to inherit"`
	URL             string  `json:"url" jsonschema:"Source URL, https or http, publicly reachable"`
	Filename        *string `json:"filename,omitempty" jsonschema:"Filename with a video extension (mp4, mov, mkv, webm, ts, m2ts, mts); required when the URL path has none"`
	Title           *string `json:"title,omitempty" jsonschema:"Display title for the asset"`
	Description     *string `json:"description,omitempty" jsonschema:"Asset description"`
}

// ImportVodAssetResult represents the accepted import.
type ImportVodAssetResult struct {
	ID           string `json:"id"`
	ArtifactHash string `json:"artifact_hash"`
	PlaybackID   string `json:"playback_id"`
	Status       string `json:"status"`
	Message      string `json:"message"`
}

func handleImportVodAsset(ctx context.Context, args ImportVodAssetInput, resolver *resolvers.Resolver, checker *preflight.Checker, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	if err := checker.RequireBalance(ctx); err != nil {
		if pfe, ok := preflight.IsPreflightError(err); ok {
			return toolErrorWithResolution(pfe.Blocker)
		}
		return toolError(fmt.Sprintf("Failed to check balance: %v", err))
	}
	if args.URL == "" {
		return toolError("url is required")
	}

	result, err := resolver.DoImportVodAsset(ctx, model.ImportVodAssetInput{
		TranscodeLadder: args.TranscodeLadder, URL: args.URL, Filename: args.Filename, Title: args.Title, Description: args.Description,
	})
	if err != nil {
		logger.WithError(err).Warn("Failed to import VOD asset")
		return toolRPCError(err, "Failed to import VOD asset")
	}
	switch r := result.(type) {
	case *model.ValidationError:
		return toolError(r.Message)
	case *model.AuthError:
		return toolError(r.Message)
	case *model.VodAsset:
		return toolSuccess(ImportVodAssetResult{
			ID:           r.ID,
			ArtifactHash: r.ArtifactHash,
			PlaybackID:   r.PlaybackID,
			Status:       string(r.Status),
			Message:      "Import accepted. The processing node reads and processes the file; poll the asset or subscribe to upload.ready / upload.failed for completion.",
		})
	default:
		return toolError("Unexpected result type from VOD import")
	}
}

// CompleteVodUploadInput represents input for complete_vod_upload tool.
type CompleteVodUploadInput struct {
	UploadID string               `json:"upload_id" jsonschema:"Upload session ID from create_vod_upload"`
	Parts    []CompletedPartInput `json:"parts" jsonschema:"Array of completed parts with ETags"`
}

// CompletedPartInput represents a completed upload part.
type CompletedPartInput struct {
	PartNumber int    `json:"part_number" jsonschema:"Part number (1-based)"`
	Etag       string `json:"etag" jsonschema:"ETag returned from upload"`
}

// CompleteVodUploadResult represents the result of completing a VOD upload.
type CompleteVodUploadResult struct {
	ArtifactHash string  `json:"artifact_hash"`
	ID           string  `json:"id"`
	PlaybackID   string  `json:"playback_id"`
	Status       string  `json:"status"`
	Filename     *string `json:"filename,omitempty"`
	SizeBytes    *int64  `json:"size_bytes,omitempty"`
	Message      string  `json:"message"`
}

func handleCompleteVodUpload(ctx context.Context, args CompleteVodUploadInput, resolver *resolvers.Resolver, checker *preflight.Checker, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}

	// Rated work requires funded prepaid credit or eligible postpaid admission.
	if err := checker.RequireBalance(ctx); err != nil {
		if pfe, ok := preflight.IsPreflightError(err); ok {
			return toolErrorWithResolution(pfe.Blocker)
		}
		return toolError(fmt.Sprintf("Failed to check balance: %v", err))
	}

	// Validate required fields
	if args.UploadID == "" {
		return toolError("upload_id is required")
	}
	if len(args.Parts) == 0 {
		return toolError("parts array is required and cannot be empty")
	}

	// Build GraphQL input
	parts := make([]*model.VodUploadCompletedPart, len(args.Parts))
	for i, p := range args.Parts {
		parts[i] = &model.VodUploadCompletedPart{
			PartNumber: p.PartNumber,
			Etag:       p.Etag,
		}
	}
	input := model.CompleteVodUploadInput{
		UploadID: args.UploadID,
		Parts:    parts,
	}

	// Call resolver
	result, err := resolver.DoCompleteVodUpload(ctx, input)
	if err != nil {
		logger.WithError(err).Warn("Failed to complete VOD upload")
		return toolError(fmt.Sprintf("Failed to complete VOD upload: %v", err))
	}

	// Handle error results
	switch r := result.(type) {
	case *model.NotFoundError:
		return toolError(r.Message)
	case *model.ValidationError:
		return toolError(r.Message)
	case *model.VodAsset:
		var sizeBytes *int64
		if r.SizeBytes != nil {
			s := int64(*r.SizeBytes)
			sizeBytes = &s
		}

		output := CompleteVodUploadResult{
			ArtifactHash: r.ArtifactHash,
			ID:           r.ID,
			PlaybackID:   r.PlaybackID,
			Status:       string(r.Status),
			Filename:     r.Filename,
			SizeBytes:    sizeBytes,
			Message:      fmt.Sprintf("VOD asset created. Status: %s. Use playback_id '%s' with resolve_playback_endpoint to get viewing URLs.", r.Status, r.PlaybackID),
		}
		return toolSuccess(output)
	default:
		return toolError("Unexpected result type from VOD upload completion")
	}
}

// AbortVodUploadInput represents input for abort_vod_upload tool.
type AbortVodUploadInput struct {
	UploadID string `json:"upload_id" jsonschema:"Upload session ID to abort"`
}

// AbortVodUploadResult represents the result of aborting a VOD upload.
type AbortVodUploadResult struct {
	UploadID string `json:"upload_id"`
	Aborted  bool   `json:"aborted"`
	Message  string `json:"message"`
}

func handleAbortVodUpload(ctx context.Context, args AbortVodUploadInput, resolver *resolvers.Resolver, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}

	if args.UploadID == "" {
		return toolError("upload_id is required")
	}

	// Call resolver
	result, err := resolver.DoAbortVodUpload(ctx, args.UploadID)
	if err != nil {
		logger.WithError(err).Warn("Failed to abort VOD upload")
		return toolError(fmt.Sprintf("Failed to abort VOD upload: %v", err))
	}

	// Handle error results
	switch r := result.(type) {
	case *model.NotFoundError:
		return toolError(r.Message)
	case *model.DeleteSuccess:
		output := AbortVodUploadResult{
			UploadID: args.UploadID,
			Aborted:  r.Success,
			Message:  "Upload aborted. Any uploaded parts have been cleaned up.",
		}
		return toolSuccess(output)
	default:
		return toolError("Unexpected result type from VOD upload abort")
	}
}

// DeleteVodAssetInput represents input for delete_vod_asset tool.
type DeleteVodAssetInput struct {
	ArtifactHash string `json:"artifact_hash" jsonschema:"VOD artifact hash or relay ID to delete"`
}

// DeleteVodAssetResult represents the result of deleting a VOD asset.
type DeleteVodAssetResult struct {
	ID           *string `json:"id,omitempty"`
	ArtifactHash string  `json:"artifact_hash"`
	Deleted      bool    `json:"deleted"`
	Message      string  `json:"message"`
}

func handleDeleteVodAsset(ctx context.Context, args DeleteVodAssetInput, resolver *resolvers.Resolver, checker *preflight.Checker, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}

	// Rated work requires funded prepaid credit or eligible postpaid admission.
	if err := checker.RequireBalance(ctx); err != nil {
		if pfe, ok := preflight.IsPreflightError(err); ok {
			return toolErrorWithResolution(pfe.Blocker)
		}
		return toolError(fmt.Sprintf("Failed to check balance: %v", err))
	}

	if args.ArtifactHash == "" {
		return toolError("artifact_hash is required")
	}

	var relayID *string
	if typ, _, ok := globalid.Decode(args.ArtifactHash); ok && typ == globalid.TypeVodAsset {
		relayID = &args.ArtifactHash
	}

	artifactHash, err := resolveVodIdentifier(ctx, args.ArtifactHash, resolver.Clients)
	if err != nil {
		return toolError(err.Error())
	}

	// Call resolver
	result, err := resolver.DoDeleteVodAsset(ctx, artifactHash)
	if err != nil {
		logger.WithError(err).Warn("Failed to delete VOD asset")
		return toolError(fmt.Sprintf("Failed to delete VOD asset: %v", err))
	}

	// Handle error results
	switch r := result.(type) {
	case *model.NotFoundError:
		return toolError(r.Message)
	case *model.DeleteSuccess:
		output := DeleteVodAssetResult{
			ID:           relayID,
			ArtifactHash: artifactHash,
			Deleted:      r.Success,
			Message:      "VOD asset deleted.",
		}
		return toolSuccess(output)
	default:
		return toolError("Unexpected result type from VOD asset deletion")
	}
}

// GetVodUploadStatusInput represents input for get_vod_upload_status tool.
type GetVodUploadStatusInput struct {
	UploadID string `json:"upload_id" jsonschema:"Upload session ID returned by create_vod_upload"`
}

// VodUploadStatusUploadedPart represents one S3-confirmed uploaded part.
type VodUploadStatusUploadedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
	SizeBytes  int64  `json:"size_bytes"`
}

// GetVodUploadStatusResult is the JSON shape returned by the get_vod_upload_status MCP tool.
type GetVodUploadStatusResult struct {
	UploadID          string                        `json:"upload_id"`
	State             string                        `json:"state"`
	ExpiresAt         *string                       `json:"expires_at,omitempty"`
	RetentionUntil    *string                       `json:"retention_until,omitempty"`
	UploadedParts     []VodUploadStatusUploadedPart `json:"uploaded_parts"`
	MissingParts      []int                         `json:"missing_parts"`
	LastErrorCode     string                        `json:"last_error_code,omitempty"`
	ArtifactHash      string                        `json:"artifact_hash,omitempty"`
	PlaybackID        string                        `json:"playback_id,omitempty"`
	RecommendedAction string                        `json:"recommended_action"`
}

// recommendedActionForVodUpload maps proto state + completion to a single agent-actionable verb.
func recommendedActionForVodUpload(state pbVodStatusEnum, missingCount int, lastErrorCode string) string {
	switch state {
	case vodStatusReady:
		return "ready"
	case vodStatusProcessing:
		return "wait_processing"
	case vodStatusFailed, vodStatusDeleted:
		return "restart_expired"
	case vodStatusExpired:
		return "restart_expired"
	case vodStatusUploading:
		if lastErrorCode != "" {
			return "retry_missing_parts"
		}
		if missingCount == 0 {
			return "complete_upload"
		}
		return "retry_missing_parts"
	default:
		return "wait_processing"
	}
}

// pbVodStatusEnum / vodStatus* constants alias the proto enum so the recommendation function
// stays readable. The aliasing keeps the proto import scoped to the implementation.
type pbVodStatusEnum = sharedpb.VodStatus

const (
	vodStatusUploading  = sharedpb.VodStatus_VOD_STATUS_UPLOADING
	vodStatusProcessing = sharedpb.VodStatus_VOD_STATUS_PROCESSING
	vodStatusReady      = sharedpb.VodStatus_VOD_STATUS_READY
	vodStatusFailed     = sharedpb.VodStatus_VOD_STATUS_FAILED
	vodStatusDeleted    = sharedpb.VodStatus_VOD_STATUS_DELETED
	vodStatusExpired    = sharedpb.VodStatus_VOD_STATUS_EXPIRED
)

func handleGetVodUploadStatus(ctx context.Context, args GetVodUploadStatusInput, resolver *resolvers.Resolver, logger logging.Logger) (*mcp.CallToolResult, any, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, nil, mcperrors.AuthRequired()
	}
	if args.UploadID == "" {
		return toolError("upload_id is required")
	}

	resp, err := resolver.DoGetVodUploadStatusProto(ctx, args.UploadID)
	if err != nil {
		logger.WithError(err).Warn("Failed to read VOD upload status")
		return toolError(fmt.Sprintf("Failed to read VOD upload status: %v", err))
	}

	uploaded := make([]VodUploadStatusUploadedPart, 0, len(resp.UploadedParts))
	for _, p := range resp.UploadedParts {
		uploaded = append(uploaded, VodUploadStatusUploadedPart{
			PartNumber: int(p.PartNumber),
			ETag:       p.Etag,
			SizeBytes:  p.SizeBytes,
		})
	}
	missing := make([]int, 0, len(resp.MissingParts))
	for _, m := range resp.MissingParts {
		missing = append(missing, int(m))
	}

	out := GetVodUploadStatusResult{
		UploadID:          resp.UploadId,
		State:             resp.State.String(),
		UploadedParts:     uploaded,
		MissingParts:      missing,
		LastErrorCode:     resp.LastErrorCode,
		ArtifactHash:      resp.ArtifactHash,
		PlaybackID:        resp.PlaybackId,
		RecommendedAction: recommendedActionForVodUpload(resp.State, len(missing), resp.LastErrorCode),
	}
	if resp.ExpiresAt != nil {
		s := resp.ExpiresAt.AsTime().Format(timeRFC3339Nano)
		out.ExpiresAt = &s
	}
	if resp.RetentionUntil != nil {
		s := resp.RetentionUntil.AsTime().Format(timeRFC3339Nano)
		out.RetentionUntil = &s
	}
	return toolSuccess(out)
}

const timeRFC3339Nano = "2006-01-02T15:04:05.999999999Z07:00"

type DeleteVodOriginalInput struct {
	ArtifactHash string `json:"artifact_hash" jsonschema:"VOD artifact hash or relay ID"`
	Confirm      string `json:"confirm" jsonschema:"Type DELETE ORIGINAL to permanently remove only the source upload"`
}

type VodOriginalDownloadResult struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`
	SizeBytes int64  `json:"size_bytes"`
	Filename  string `json:"filename"`
}

// GetMediaDownloadInput selects a saved chapter, clip, or VOD to download.
type GetMediaDownloadInput struct {
	ID string `json:"id" jsonschema:"Artifact hash, catalog ID, or chapter playback ID of a recording chapter, clip, or VOD"`
}

// MediaDownloadResult is a short-lived attachment download.
type MediaDownloadResult struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`
	SizeBytes int64  `json:"size_bytes"`
	Filename  string `json:"filename"`
}

func handleGetMediaDownload(ctx context.Context, args GetMediaDownloadInput, resolver *resolvers.Resolver) (*mcp.CallToolResult, any, error) {
	result, err := resolver.DoCreateMediaDownload(ctx, args.ID)
	if err != nil {
		return toolError(err.Error())
	}
	switch value := result.(type) {
	case *model.MediaDownload:
		return toolSuccess(MediaDownloadResult{URL: value.URL, ExpiresAt: value.ExpiresAt.Format(time.RFC3339), SizeBytes: int64(value.SizeBytes), Filename: value.Filename})
	case *model.ValidationError:
		return toolError(value.Message)
	case *model.NotFoundError:
		return toolError(value.Message)
	default:
		return toolError("Media download unavailable")
	}
}
