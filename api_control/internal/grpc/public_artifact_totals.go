package grpc

import (
	"context"
	"sort"
	"strings"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxPublicArtifactClusters = 200

// GetPublicArtifactTotals sums artifacts across every tenant for Bridge's
// public network summary. It is the public topology scope: only a platform
// service may call it, Bridge passes only public-topology cluster ids, and
// the answer carries counts and bytes per cluster with no tenant or artifact
// identity, so no tenant's catalog can be read through it.
func (s *CommodoreServer) GetPublicArtifactTotals(ctx context.Context, req *commodorepb.GetPublicArtifactTotalsRequest) (*commodorepb.GetPublicArtifactTotalsResponse, error) {
	if !middleware.IsServiceCall(ctx) {
		return nil, status.Error(codes.PermissionDenied, "service authentication required")
	}
	clusterIDs := normalizePublicClusterIDs(req.GetClusterIds())
	if len(clusterIDs) > maxPublicArtifactClusters {
		return nil, status.Errorf(codes.InvalidArgument, "too many cluster ids (%d > %d)", len(clusterIDs), maxPublicArtifactClusters)
	}
	if len(clusterIDs) == 0 {
		return &commodorepb.GetPublicArtifactTotalsResponse{}, nil
	}
	rows, err := commodoredb.New(s.db).GetPublicArtifactTotals(ctx, clusterIDs)
	if err != nil {
		s.logger.WithError(err).Error("Public artifact totals query failed")
		return nil, status.Error(codes.Internal, "public artifact totals unavailable")
	}
	byCluster := map[string]*commodorepb.PublicClusterArtifactTotals{}
	for _, row := range rows {
		entry := byCluster[row.ClusterID]
		if entry == nil {
			entry = &commodorepb.PublicClusterArtifactTotals{ClusterId: row.ClusterID}
			byCluster[row.ClusterID] = entry
		}
		totals := &commodorepb.PublicArtifactTotals{Count: nonNegative(row.ArtifactCount), Bytes: nonNegative(row.TotalBytes)}
		switch row.ArtifactType {
		case "vod":
			entry.Vod = totals
		case "clip":
			entry.Clip = totals
		case "dvr":
			entry.Dvr = totals
		}
	}
	resp := &commodorepb.GetPublicArtifactTotalsResponse{}
	for _, entry := range byCluster {
		resp.Clusters = append(resp.Clusters, entry)
	}
	sort.Slice(resp.Clusters, func(i, j int) bool { return resp.Clusters[i].GetClusterId() < resp.Clusters[j].GetClusterId() })
	return resp, nil
}

func normalizePublicClusterIDs(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func nonNegative(v int64) uint64 {
	if v < 0 {
		return 0
	}
	return uint64(v)
}
