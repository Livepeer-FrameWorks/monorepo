package resources

import (
	"context"
	"fmt"
	"strings"

	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/mcp/mcperrors"
	"frameworks/api_gateway/internal/middleware"
	"frameworks/api_gateway/internal/resolvers"

	commodoreclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// RegisterStreamResources registers stream-related MCP resources.
func RegisterStreamResources(server *mcp.Server, clients *clients.ServiceClients, resolver *resolvers.Resolver, logger logging.Logger) {
	// streams://list - List all streams
	server.AddResource(&mcp.Resource{
		URI:         "streams://list",
		Name:        "Stream List",
		Description: "List all streams in the account.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return handleStreamsList(ctx, clients, logger)
	})

	// streams://{id} - Stream details
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "streams://{id}",
		Name:        "Stream Details",
		Description: "Details for a specific stream by relay ID or stream_id.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return HandleStreamByID(ctx, req.Params.URI, clients, logger)
	})

	// streams://{id}/health - Stream health metrics
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "streams://{id}/health",
		Name:        "Stream Health",
		Description: "Health metrics for a specific stream by relay ID or stream_id.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return HandleStreamByID(ctx, req.Params.URI, clients, logger)
	})
}

// StreamInfo represents a stream in the list.
type StreamInfo struct {
	ID             string                   `json:"id"`
	StreamID       string                   `json:"stream_id"`
	Title          string                   `json:"title"`
	Description    string                   `json:"description,omitempty"`
	Status         string                   `json:"status,omitempty"`
	IsLive         *bool                    `json:"is_live"`
	IsRecording    bool                     `json:"is_recording"`
	RecordEnabled  bool                     `json:"record_enabled"`
	PlaybackID     string                   `json:"playback_id"`
	IngestMode     string                   `json:"ingest_mode"`
	PullSource     *StreamPullSourceInfo    `json:"pull_source,omitempty"`
	ManagedSource  *StreamManagedSourceInfo `json:"managed_source,omitempty"`
	CurrentViewers int                      `json:"current_viewers,omitempty"`
	CreatedAt      string                   `json:"created_at,omitempty"`
}

type StreamPullSourceInfo struct {
	SourceURIRedacted string   `json:"source_uri_redacted"`
	Enabled           bool     `json:"enabled"`
	Class             string   `json:"class"`
	AllowedClusterIDs []string `json:"allowed_cluster_ids,omitempty"`
}

type StreamManagedSourceInfo struct {
	SourceKind        string   `json:"source_kind"`
	AlwaysOn          bool     `json:"always_on"`
	PlacementCount    int32    `json:"placement_count"`
	AllowedClusterIDs []string `json:"allowed_cluster_ids,omitempty"`
}

// StreamsListResponse represents the streams://list response.
type StreamsListResponse struct {
	Streams []StreamInfo `json:"streams"`
	HasMore bool         `json:"has_more"`
}

func handleStreamsList(ctx context.Context, clients *clients.ServiceClients, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, mcperrors.AuthRequired()
	}

	// Build pagination request
	pagination := &commonpb.CursorPaginationRequest{
		First: 50,
	}

	// Get streams from Commodore (tenantID is passed via context metadata)
	resp, err := clients.Commodore.ListStreams(ctx, pagination, "")
	if err != nil {
		logger.WithError(err).Warn("Failed to list streams")
		return nil, fmt.Errorf("failed to list streams: %w", err)
	}

	states := resourceIngestStates(ctx, clients.Commodore, resp.GetStreams(), logger)
	streams := make([]StreamInfo, 0, len(resp.Streams))
	for _, s := range resp.Streams {
		info := StreamInfo{
			ID:             globalid.Encode(globalid.TypeStream, s.StreamId),
			StreamID:       s.StreamId,
			Title:          s.Title,
			Description:    s.Description,
			Status:         "unavailable",
			IsLive:         nil,
			IsRecording:    s.IsRecording,
			RecordEnabled:  s.IsRecordingEnabled,
			PlaybackID:     s.PlaybackId,
			IngestMode:     s.IngestMode,
			PullSource:     streamPullSourceInfo(s.PullSource),
			ManagedSource:  streamManagedSourceInfo(s.ManagedSource),
			CurrentViewers: int(s.CurrentViewers),
		}
		if s.CreatedAt != nil {
			info.CreatedAt = s.CreatedAt.AsTime().Format("2006-01-02T15:04:05Z")
		}
		info.Status, info.IsLive = resourceIngestStatus(states[s.GetStreamId()])
		streams = append(streams, info)
	}

	hasMore := resp.Pagination != nil && resp.Pagination.HasNextPage
	return marshalResourceResult("streams://list", StreamsListResponse{
		Streams: streams,
		HasMore: hasMore,
	})
}

// HandleStreamByID handles requests for streams://{id} resources.
// This is called when a dynamic resource URI is requested.
func HandleStreamByID(ctx context.Context, uri string, clients *clients.ServiceClients, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, mcperrors.AuthRequired()
	}

	rawID := strings.TrimPrefix(uri, "streams://")
	if rawID == "" || rawID == "list" {
		return nil, middleware.InvalidInput("invalid stream ID")
	}

	// Check if this is a health request
	if strings.HasSuffix(rawID, "/health") {
		rawID = strings.TrimSuffix(rawID, "/health")
		if rawID == "" {
			return nil, middleware.InvalidInput("invalid stream ID")
		}
		streamID, err := decodeStreamIdentifier(rawID)
		if err != nil {
			return nil, err
		}
		return handleStreamHealth(ctx, streamID, clients, logger)
	}

	streamID, err := decodeStreamIdentifier(rawID)
	if err != nil {
		return nil, err
	}

	// Get stream details from Commodore (tenantID is passed via context metadata)
	stream, err := clients.Commodore.GetStream(ctx, streamID)
	if err != nil {
		return nil, fmt.Errorf("failed to get stream: %w", err)
	}

	info := StreamInfo{
		ID:             globalid.Encode(globalid.TypeStream, stream.StreamId),
		StreamID:       stream.StreamId,
		Title:          stream.Title,
		Description:    stream.Description,
		Status:         "unavailable",
		IsLive:         nil,
		IsRecording:    stream.IsRecording,
		RecordEnabled:  stream.IsRecordingEnabled,
		PlaybackID:     stream.PlaybackId,
		IngestMode:     stream.IngestMode,
		PullSource:     streamPullSourceInfo(stream.PullSource),
		ManagedSource:  streamManagedSourceInfo(stream.ManagedSource),
		CurrentViewers: int(stream.CurrentViewers),
	}
	if stream.CreatedAt != nil {
		info.CreatedAt = stream.CreatedAt.AsTime().Format("2006-01-02T15:04:05Z")
	}

	states := resourceIngestStates(ctx, clients.Commodore, []*commodorepb.Stream{stream}, logger)
	info.Status, info.IsLive = resourceIngestStatus(states[stream.GetStreamId()])
	return marshalResourceResult(uri, info)
}

func streamPullSourceInfo(source *commodorepb.PullSourceView) *StreamPullSourceInfo {
	if source == nil {
		return nil
	}
	return &StreamPullSourceInfo{
		SourceURIRedacted: source.SourceUriRedacted,
		Enabled:           source.Enabled,
		Class:             source.Class,
		AllowedClusterIDs: append([]string(nil), source.AllowedClusterIds...),
	}
}

func streamManagedSourceInfo(source *commodorepb.ManagedSourceView) *StreamManagedSourceInfo {
	if source == nil {
		return nil
	}
	return &StreamManagedSourceInfo{
		SourceKind:        source.SourceKind,
		AlwaysOn:          source.AlwaysOn,
		PlacementCount:    source.PlacementCount,
		AllowedClusterIDs: append([]string(nil), source.AllowedClusterIds...),
	}
}

// StreamHealthInfo represents stream health metrics.
type StreamHealthInfo struct {
	ID             string `json:"id"`
	StreamID       string `json:"stream_id"`
	Status         string `json:"status,omitempty"`
	IsLive         *bool  `json:"is_live"`
	CurrentViewers int    `json:"current_viewers,omitempty"`
	PeakViewers    int    `json:"peak_viewers,omitempty"`
	Duration       int    `json:"duration_seconds,omitempty"`
}

func handleStreamHealth(ctx context.Context, streamID string, clients *clients.ServiceClients, logger logging.Logger) (*mcp.ReadResourceResult, error) {
	// Get stream to check its current state
	stream, err := clients.Commodore.GetStream(ctx, streamID)
	if err != nil {
		return nil, fmt.Errorf("failed to get stream: %w", err)
	}

	health := StreamHealthInfo{
		ID:             globalid.Encode(globalid.TypeStream, stream.StreamId),
		StreamID:       stream.StreamId,
		Status:         "unavailable",
		IsLive:         nil,
		CurrentViewers: int(stream.CurrentViewers),
		PeakViewers:    int(stream.PeakViewers),
		Duration:       int(stream.Duration),
	}

	states := resourceIngestStates(ctx, clients.Commodore, []*commodorepb.Stream{stream}, logger)
	health.Status, health.IsLive = resourceIngestStatus(states[stream.GetStreamId()])
	return marshalResourceResult(fmt.Sprintf("streams://%s/health", streamID), health)
}

func decodeStreamIdentifier(input string) (string, error) {
	if input == "" {
		return "", middleware.InvalidInput("invalid stream ID")
	}
	if typ, id, ok := globalid.Decode(input); ok {
		if typ != globalid.TypeStream {
			return "", middleware.InvalidInput("invalid stream relay ID type: %s", typ)
		}
		return id, nil
	}
	return input, nil
}

func resourceIngestStates(ctx context.Context, client commodoreclient.Interface, streams []*commodorepb.Stream, logger logging.Logger) map[string]*pb.StreamIngest {
	ids := make([]string, 0, len(streams))
	for _, stream := range streams {
		ids = append(ids, stream.GetStreamId())
	}
	if len(ids) == 0 {
		return nil
	}
	response, err := client.GetStreamIngestStates(ctx, ids)
	if err != nil {
		logger.WithError(err).Warn("Stream ingest state unavailable")
		return nil
	}
	return response.GetStates()
}
func resourceIngestStatus(view *pb.StreamIngest) (string, *bool) {
	if view == nil {
		return "unavailable", nil
	}
	live := view.GetState() == pb.StreamIngestState_STREAM_INGEST_STATE_LIVE
	switch view.GetState() {
	case pb.StreamIngestState_STREAM_INGEST_STATE_LIVE:
		return "live", &live
	case pb.StreamIngestState_STREAM_INGEST_STATE_CONNECTED:
		return "connected", &live
	default:
		return "idle", &live
	}
}
