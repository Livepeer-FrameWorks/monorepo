package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"frameworks/api_tenants/internal/database/quartermasterdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
)

func (s *QuartermasterServer) tenantErasure() *erasureserver.Server {
	return &erasureserver.Server{
		Stores:   []erasureserver.Store{{Database: "quartermaster", Conn: s.db}},
		Blockers: s.erasureBlockers,
		Confirm:  s.confirmErasure,
		// Quartermaster names no address of the account, but knows those of the
		// people who run other clusters.
		Addresses: func(ctx context.Context, tenantID string, candidates []string) ([]string, []string, error) {
			elsewhere, err := quartermasterdb.New(s.db).ListClusterCertificateAddresses(ctx, quartermasterdb.ListClusterCertificateAddressesParams{TenantID: tenantID, Addresses: slices.Concat([]string{}, candidates)})
			return nil, elsewhere, err
		},
	}
}

// erasureBlockers names the infrastructure that still belongs to the tenant.
func (s *QuartermasterServer) erasureBlockers(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	q := quartermasterdb.New(s.db)
	var blockers []*erasurepb.ErasureBlocker
	tenant, err := q.GetContainmentTenant(ctx, tenantID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if tenant.IsSystem {
		blockers = append(blockers, &erasurepb.ErasureBlocker{Code: erasureserver.BlockerSystemTenant, Detail: "this tenant runs the platform"})
	}
	clusters, err := q.ListTenantErasureClusters(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, cluster := range clusters {
		detail := fmt.Sprintf("cluster %s of the account is still in use", cluster.ClusterID)
		if cluster.OtherTenants > 0 {
			detail += fmt.Sprintf("; other accounts with access: %d", cluster.OtherTenants)
		}
		blockers = append(blockers, &erasurepb.ErasureBlocker{Code: erasureserver.BlockerOwnedClusters, Detail: detail})
	}
	nodes, err := q.ListTenantErasureNodes(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, node := range nodes {
		blockers = append(blockers, &erasurepb.ErasureBlocker{
			Code: erasureserver.BlockerOwnedNodes, Detail: fmt.Sprintf("node %s in cluster %s still belongs to the account", node.NodeID, node.ClusterID),
		})
	}
	return blockers, nil
}
