package grpc

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
)

// tenantErasure erases Commodore's rows through the given pool.
func (s *CommodoreServer) tenantErasure(db *sql.DB) *erasureserver.Server {
	return &erasureserver.Server{
		Stores:   []erasureserver.Store{{Database: "commodore", Conn: db}},
		Blockers: s.erasureBlockers,
		Confirm:  s.confirmErasure,
	}
}

// erasureBlockers names why the account must stay: it is still open, the
// platform itself depends on it, or an operator decided something about its
// abuse. The last keeps an erasure from ending that decision, unless an operator
// settled that very decision in the erasure request.
func (s *CommodoreServer) erasureBlockers(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	q := commodoredb.New(s.dbFor(ctx))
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
	cards, err := s.erasureCardFingerprints(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	holds, err := q.ListTenantAbuseHolds(ctx, commodoredb.ListTenantAbuseHoldsParams{TenantID: tenantID, CardFingerprints: cards})
	if err != nil {
		return nil, err
	}
	for _, hold := range holds {
		name := hold.Kind
		if hold.ID != "" {
			name += ":" + hold.ID
		}
		blockers = append(blockers, &erasurepb.ErasureBlocker{Code: hold.Kind, Detail: hold.Detail, Name: name})
	}
	request, err := q.GetAccountErasure(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return blockers, nil
	}
	if err != nil {
		return nil, err
	}
	settled, err := parseErasureSettlements(request.SettledBlockers)
	if err != nil {
		return nil, err
	}
	return openErasureBlockers(blockers, settled), nil
}
