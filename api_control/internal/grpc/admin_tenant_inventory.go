package grpc

import (
	"context"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// tenantInventoryEndpointLimit bounds each endpoint kind in one response.
const tenantInventoryEndpointLimit = 1000

// AdminGetTenantInventory reads the URLs a tenant configured for its streams
// and push targets, reduced to scheme and host, and its stored media totals.
// Only platform-operator JWTs may call it; the CLI records the access through
// AdminRecordDiagnosticRead before it reads.
func (s *CommodoreServer) AdminGetTenantInventory(ctx context.Context, req *commodorepb.AdminGetTenantInventoryRequest) (*commodorepb.AdminGetTenantInventoryResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	tenantID := tenant.String()
	queries := commodoredb.New(s.db)
	out := &commodorepb.AdminGetTenantInventoryResponse{TenantId: tenantID}
	rowLimit := int32(tenantInventoryEndpointLimit + 1)

	pulls, err := queries.ListTenantPullSourcesForInventory(ctx, commodoredb.ListTenantPullSourcesForInventoryParams{TenantID: tenantID, RowLimit: rowLimit})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list pull sources: %v", err)
	}
	if len(pulls) > tenantInventoryEndpointLimit {
		pulls, out.EndpointsTruncated = pulls[:tenantInventoryEndpointLimit], true
	}
	for _, row := range pulls {
		endpoint := &commodorepb.TenantEndpoint{Kind: "pull_source", Id: row.StreamID, StreamId: row.StreamID, Enabled: row.Enabled, CreatedAt: optionalTimestamp(row.CreatedAt)}
		s.fillEndpointURL(endpoint, "pull_source_uri", row.SourceUriEnc, s.pullSourceEncryptor)
		out.Endpoints = append(out.Endpoints, endpoint)
	}

	mists, err := queries.ListTenantMistSourcesForInventory(ctx, commodoredb.ListTenantMistSourcesForInventoryParams{TenantID: tenantID, RowLimit: rowLimit})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list mist sources: %v", err)
	}
	if len(mists) > tenantInventoryEndpointLimit {
		mists, out.EndpointsTruncated = mists[:tenantInventoryEndpointLimit], true
	}
	for _, row := range mists {
		// A Mist source is stored in plain text; a file path has no scheme.
		endpoint := &commodorepb.TenantEndpoint{Kind: "mist_source", Id: row.StreamID, StreamId: row.StreamID, Enabled: true, Platform: row.SourceKind, CreatedAt: optionalTimestamp(row.CreatedAt)}
		if scheme, host, ok := restream.SchemeHost(row.SourceSpec); ok {
			endpoint.Scheme, endpoint.Host = scheme, host
		}
		out.Endpoints = append(out.Endpoints, endpoint)
	}

	pushes, err := queries.ListTenantPushTargetsForInventory(ctx, commodoredb.ListTenantPushTargetsForInventoryParams{TenantID: tenantID, RowLimit: rowLimit})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list push targets: %v", err)
	}
	if len(pushes) > tenantInventoryEndpointLimit {
		pushes, out.EndpointsTruncated = pushes[:tenantInventoryEndpointLimit], true
	}
	for _, row := range pushes {
		endpoint := &commodorepb.TenantEndpoint{
			Kind: "push_target", Id: row.ID, StreamId: row.StreamID, Enabled: row.IsEnabled, Status: row.Status, Platform: row.Platform,
			CreatedAt: optionalTimestamp(row.CreatedAt), LastUsedAt: optionalTimestamp(row.LastPushedAt),
		}
		s.fillEndpointURL(endpoint, "push_target_uri", row.TargetUri, s.fieldEncryptor)
		out.Endpoints = append(out.Endpoints, endpoint)
	}

	// Without a window no artifact counts as recently created.
	since := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	if req.GetSince() != nil {
		since = req.GetSince().AsTime().UTC()
	}
	totals, err := queries.GetTenantArtifactTotals(ctx, commodoredb.GetTenantArtifactTotalsParams{TenantID: tenantID, Since: since})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read artifact totals: %v", err)
	}
	out.Artifacts = []*commodorepb.TenantArtifactTotals{
		{Kind: "clip", Count: totals.ClipCount, SizeBytes: totals.ClipBytes, CreatedSince: totals.ClipCreated},
		{Kind: "dvr", Count: totals.DvrCount, SizeBytes: totals.DvrBytes, CreatedSince: totals.DvrCreated},
		{Kind: "vod", Count: totals.VodCount, SizeBytes: totals.VodBytes, CreatedSince: totals.VodCreated},
	}
	return out, nil
}

// fillEndpointURL decrypts a stored URL and keeps only its scheme and host.
// A row that cannot be read is still returned, marked unreadable, so the
// inventory never hides an endpoint.
func (s *CommodoreServer) fillEndpointURL(endpoint *commodorepb.TenantEndpoint, purpose, stored string, cipher interface{ Decrypt(string) (string, error) }) {
	if cipher == nil {
		endpoint.Unreadable = "decrypt_failed"
		return
	}
	plain, err := cipher.Decrypt(stored)
	if err != nil {
		s.observeFieldDecryptFailure(purpose, stored)
		endpoint.Unreadable = "decrypt_failed"
		return
	}
	scheme, host, ok := restream.SchemeHost(plain)
	if !ok {
		endpoint.Unreadable = "unparseable"
		return
	}
	endpoint.Scheme, endpoint.Host = scheme, host
}
