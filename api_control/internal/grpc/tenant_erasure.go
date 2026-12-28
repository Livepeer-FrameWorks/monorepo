package grpc

import (
	"context"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
)

func (s *CommodoreServer) tenantErasure() *erasureserver.Server {
	return &erasureserver.Server{
		Stores:   []erasureserver.Store{{Database: "commodore", Conn: s.db}},
		Blockers: s.erasureBlockers,
	}
}

// erasureBlockers names why the account must stay: it is still open, the
// platform itself depends on it, or an operator decided something about its
// abuse. The last keeps an erasure from ending that decision.
func (s *CommodoreServer) erasureBlockers(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	q := commodoredb.New(s.db)
	var blockers []*erasurepb.ErasureBlocker
	protection, err := s.containmentProtection(ctx, q, tenantID)
	if err != nil {
		return nil, err
	}
	switch protection {
	case protectedSystemTenant:
		blockers = append(blockers, &erasurepb.ErasureBlocker{Code: erasureserver.BlockerSystemTenant, Detail: "this tenant runs the platform"})
	case protectedPlatformOperator:
		blockers = append(blockers, &erasurepb.ErasureBlocker{Code: erasureserver.BlockerPlatformOperator, Detail: "an active user of the account is a platform operator"})
	}
	closed, err := q.IsTenantAccountClosed(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if !closed {
		blockers = append(blockers, &erasurepb.ErasureBlocker{Code: erasureserver.BlockerAccountOpen, Detail: "the account is not closed"})
	}
	holds, err := q.ListTenantAbuseHolds(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, hold := range holds {
		blockers = append(blockers, &erasurepb.ErasureBlocker{Code: hold.Kind, Detail: hold.Detail})
	}
	return blockers, nil
}
