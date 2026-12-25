package grpc

import (
	"context"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/authz"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ClusterOwnership lists the clusters a tenant owns, from Quartermaster.
type ClusterOwnership interface {
	ListClustersByOwner(ctx context.Context, ownerTenantID string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error)
}

// authorizeClusterStatistics admits a caller to the statistics of clusterIDs,
// which count the viewers of every tenant on those clusters. Service calls and
// operator sessions may read any cluster. Anyone else needs an owner or admin
// role in tenantID, and that tenant must own every requested cluster.
func (s *PeriscopeServer) authorizeClusterStatistics(ctx context.Context, tenantID string, clusterIDs []string) error {
	if middleware.IsServiceCall(ctx) || middleware.IsOperatorSession(ctx) {
		return nil
	}
	decision := authz.Default.Can(ctx, authz.Identity{
		UserID: ctxkeys.GetUserID(ctx), TenantID: ctxkeys.GetTenantID(ctx), Role: ctxkeys.GetRole(ctx), Permissions: ctxkeys.GetPermissions(ctx),
	}, authz.ActionReadPrivateInfrastructure, authz.Resource{OwnerTenantID: tenantID})
	if !decision.Allow {
		return status.Error(codes.PermissionDenied, decision.Reason)
	}
	if s.clusterOwnership == nil {
		return status.Error(codes.Unavailable, "cluster ownership is unavailable")
	}

	unproven := make(map[string]struct{}, len(clusterIDs))
	for _, id := range clusterIDs {
		unproven[id] = struct{}{}
	}
	page := &commonpb.CursorPaginationRequest{First: 200}
	for len(unproven) > 0 {
		clusters, err := s.clusterOwnership.ListClustersByOwner(ctx, tenantID, page)
		if err != nil {
			s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Cluster ownership lookup failed; cluster statistics refused")
			return status.Error(codes.Unavailable, "cluster ownership is unavailable")
		}
		for _, cluster := range clusters.GetClusters() {
			if cluster.GetOwnerTenantId() == tenantID {
				delete(unproven, cluster.GetClusterId())
			}
		}
		next := clusters.GetPagination()
		if !next.GetHasNextPage() || next.GetEndCursor() == "" {
			break
		}
		cursor := next.GetEndCursor()
		page = &commonpb.CursorPaginationRequest{First: page.First, After: &cursor}
	}
	if len(unproven) > 0 {
		return status.Error(codes.PermissionDenied, "cluster is not owned by this tenant")
	}
	return nil
}

// requirePlatformReader admits service calls and operator sessions to figures
// that span every tenant.
func requirePlatformReader(ctx context.Context) error {
	if middleware.IsServiceCall(ctx) {
		return nil
	}
	return middleware.RequirePlatformOperatorJWT(ctx)
}
