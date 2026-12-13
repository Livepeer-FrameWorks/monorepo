package grpc

import (
	"context"
	"strings"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// streamAbuseContextLimit bounds one request; Foghorn batches its live
// streams under it.
const streamAbuseContextLimit = 100

// GetStreamAbuseContexts returns the title, playback ID and endpoint hosts of
// the named streams for Foghorn's live abuse evaluator. Each reference is read
// under its own tenant, so a stream ID paired with another tenant returns
// nothing. Endpoint URLs are reduced to scheme and host before they leave.
func (s *CommodoreServer) GetStreamAbuseContexts(ctx context.Context, req *commodorepb.GetStreamAbuseContextsRequest) (*commodorepb.GetStreamAbuseContextsResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "GetStreamAbuseContexts requires service token auth")
	}
	refs := req.GetStreams()
	if len(refs) > streamAbuseContextLimit {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d streams per request", streamAbuseContextLimit)
	}
	byTenant := make(map[string][]string)
	var tenantOrder []string
	for _, ref := range refs {
		tenant, terr := uuid.Parse(strings.TrimSpace(ref.GetTenantId()))
		stream, serr := uuid.Parse(strings.TrimSpace(ref.GetStreamId()))
		if terr != nil || serr != nil {
			return nil, status.Error(codes.InvalidArgument, "tenant_id and stream_id must be UUIDs")
		}
		key := tenant.String()
		if _, seen := byTenant[key]; !seen {
			tenantOrder = append(tenantOrder, key)
		}
		byTenant[key] = append(byTenant[key], stream.String())
	}

	queries := commodoredb.New(s.db)
	out := &commodorepb.GetStreamAbuseContextsResponse{}
	for _, tenantID := range tenantOrder {
		streamIDs := byTenant[tenantID]
		rows, err := queries.ListStreamAbuseContexts(ctx, commodoredb.ListStreamAbuseContextsParams{TenantID: tenantID, StreamIds: streamIDs})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list streams: %v", err)
		}
		contexts := make(map[string]*commodorepb.StreamAbuseContext, len(rows))
		for _, row := range rows {
			c := &commodorepb.StreamAbuseContext{TenantId: tenantID, StreamId: row.StreamID, Title: row.Title, PlaybackId: row.PlaybackID}
			contexts[row.StreamID] = c
			out.Streams = append(out.Streams, c)
		}
		if len(contexts) == 0 {
			continue
		}

		pulls, err := queries.ListStreamPullSourcesForAbuse(ctx, commodoredb.ListStreamPullSourcesForAbuseParams{TenantID: tenantID, StreamIds: streamIDs})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list pull sources: %v", err)
		}
		for _, row := range pulls {
			c := contexts[row.StreamID]
			if c == nil {
				continue
			}
			endpoint := &commodorepb.TenantEndpoint{Kind: "pull_source", Id: row.StreamID, StreamId: row.StreamID, Enabled: row.Enabled}
			s.fillEndpointURL(endpoint, "pull_source_uri", row.SourceUriEnc, s.pullSourceEncryptor)
			c.Endpoints = append(c.Endpoints, endpoint)
		}

		mists, err := queries.ListStreamMistSourcesForAbuse(ctx, commodoredb.ListStreamMistSourcesForAbuseParams{TenantID: tenantID, StreamIds: streamIDs})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list mist sources: %v", err)
		}
		for _, row := range mists {
			c := contexts[row.StreamID]
			if c == nil {
				continue
			}
			endpoint := &commodorepb.TenantEndpoint{Kind: "mist_source", Id: row.StreamID, StreamId: row.StreamID, Enabled: true, Platform: row.SourceKind}
			if scheme, host, ok := restream.SchemeHost(row.SourceSpec); ok {
				endpoint.Scheme, endpoint.Host = scheme, host
			}
			c.Endpoints = append(c.Endpoints, endpoint)
		}

		pushes, err := queries.ListStreamPushTargetsForAbuse(ctx, commodoredb.ListStreamPushTargetsForAbuseParams{TenantID: tenantID, StreamIds: streamIDs})
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list push targets: %v", err)
		}
		for _, row := range pushes {
			c := contexts[row.StreamID]
			if c == nil {
				continue
			}
			endpoint := &commodorepb.TenantEndpoint{Kind: "push_target", Id: row.ID, StreamId: row.StreamID, Enabled: row.IsEnabled, Status: row.Status, Platform: row.Platform}
			s.fillEndpointURL(endpoint, "push_target_uri", row.TargetUri, s.fieldEncryptor)
			c.Endpoints = append(c.Endpoints, endpoint)
		}
	}
	return out, nil
}
