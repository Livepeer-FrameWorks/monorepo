package grpc

import (
	"context"
	"fmt"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
)

func (s *PurserServer) tenantErasure() *erasureserver.Server {
	return &erasureserver.Server{
		Stores:    []erasureserver.Store{{Database: "purser", Conn: s.db}},
		Blockers:  s.erasureBlockers,
		Confirm:   s.confirmErasure,
		Outside:   s.outsideErasers(),
		Addresses: s.billingAddresses,
	}
}

// erasureBlockers names the billing work that still needs the account's data,
// and money that is still owed either way.
func (s *PurserServer) erasureBlockers(ctx context.Context, tenantID string) ([]*erasurepb.ErasureBlocker, error) {
	q := purserdb.New(s.db)
	open, err := q.GetTenantErasureBlockers(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	var blockers []*erasurepb.ErasureBlocker
	billing := func(format string, args ...any) {
		blockers = append(blockers, &erasurepb.ErasureBlocker{Code: erasureserver.BlockerOpenBilling, Detail: fmt.Sprintf(format, args...)})
	}
	if open.OpenInvoices > 0 {
		billing("invoices that are not settled: %d", open.OpenInvoices)
	}
	if open.OpenSubscriptions > 0 {
		billing("subscriptions that are not cancelled: %d", open.OpenSubscriptions)
	}
	if open.OpenPayments > 0 {
		billing("top-ups or crypto deposits that are not finished: %d", open.OpenPayments)
	}
	if open.OpenCredits > 0 {
		billing("credits of the account as cluster operator that are not paid out: %d", open.OpenCredits)
	}
	if open.OpenPayouts > 0 {
		billing("payouts to the account as cluster operator that are not finished: %d", open.OpenPayouts)
	}
	if open.ClosureUnfinished {
		billing("closing the billing account has not finished")
	}
	balances, err := q.ListTenantNonZeroBalances(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, balance := range balances {
		blockers = append(blockers, &erasurepb.ErasureBlocker{
			Code: erasureserver.BlockerPrepaidBalance, Detail: fmt.Sprintf("prepaid balance is not zero: %d cents %s", balance.BalanceCents, balance.Currency),
		})
	}
	return blockers, nil
}
