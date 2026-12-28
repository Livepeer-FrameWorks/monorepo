package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
)

// billingBasisMargin is how far before the start of a rating the usage,
// settlements and ledger rows are looked at again when its result is written.
// Rows are dated when their transaction began, so a row that was not committed
// yet while the rating read is found as long as its transaction ran shorter
// than this; usageWriteTimeout keeps the ones that write usage and settlements
// far below it. ReadPrepaidBasis applies the same two hours.
const billingBasisMargin = 2 * time.Hour

// usageWriteTimeout bounds the transactions that receive and settle usage,
// waiting for the tenant's row locks included. A report that runs into it is
// delivered again.
const usageWriteTimeout = 5 * time.Minute

// errPrepaidBasisChanged means that what an amount was computed from changed
// before the amount was charged; it is computed again.
var errPrepaidBasisChanged = errors.New("prices, period or settlements changed while prepaid usage was rated")

// prepaidBasis is what a prepaid usage amount was computed from, read before
// the computation started. Computing it reads the period's usage and asks
// Quartermaster for cluster owners, so it happens without a lock; the
// transaction that charges the amount calls checkTx under its locks first.
type prepaidBasis struct {
	tenantID string
	row      purserdb.ReadPrepaidBasisRow
	// clusterIDs priced the usage at the versions in force at pricedAt.
	clusterIDs      []string
	pricedAt        time.Time
	clusterVersions string
}

// readPrepaidBasis starts a computation. sql.ErrNoRows means no subscription.
func readPrepaidBasis(ctx context.Context, queries *purserdb.Queries, tenantID string) (*prepaidBasis, error) {
	row, err := queries.ReadPrepaidBasis(ctx, purserdb.ReadPrepaidBasisParams{TenantID: tenantID})
	if err != nil {
		return nil, fmt.Errorf("read what prepaid usage is rated from: %w", err)
	}
	return &prepaidBasis{tenantID: tenantID, row: row}, nil
}

// readClusterVersions records the price versions of the usage's clusters before
// they are resolved.
func (b *prepaidBasis) readClusterVersions(ctx context.Context, queries *purserdb.Queries, clusterIDs []string, at time.Time) error {
	b.clusterIDs, b.pricedAt = clusterIDs, at
	versions, err := b.currentClusterVersions(ctx, queries)
	b.clusterVersions = versions
	return err
}

func (b *prepaidBasis) currentClusterVersions(ctx context.Context, queries *purserdb.Queries) (string, error) {
	if len(b.clusterIDs) == 0 {
		return "", nil
	}
	versions, err := queries.ReadClusterPriceVersions(ctx, purserdb.ReadClusterPriceVersionsParams{ClusterIds: b.clusterIDs, AsOf: b.pricedAt})
	if err != nil {
		return "", fmt.Errorf("read cluster price versions: %w", err)
	}
	return versions, nil
}

// checkTx returns errPrepaidBasisChanged unless prices, period and settlements
// are the ones the amount was computed from. The caller holds the subscription
// row lock and the prepaid balance lock, which keeps settlements out.
func (b *prepaidBasis) checkTx(ctx context.Context, queries *purserdb.Queries) error {
	settlements, err := b.checkPricesTx(ctx, queries)
	if err != nil {
		return err
	}
	if settlements != b.row.Settlements {
		return errPrepaidBasisChanged
	}
	return nil
}

// checkPricesTx is checkTx for prices and period alone. It returns how many
// settlements there are since the basis was read.
func (b *prepaidBasis) checkPricesTx(ctx context.Context, queries *purserdb.Queries) (int64, error) {
	current, err := queries.ReadPrepaidBasis(ctx, purserdb.ReadPrepaidBasisParams{
		TenantID: b.tenantID, ObservedSince: sql.NullTime{Time: b.row.ObservedSince, Valid: true},
	})
	if err != nil {
		return 0, fmt.Errorf("read what prepaid usage was rated from again: %w", err)
	}
	versions, err := b.currentClusterVersions(ctx, queries)
	if err != nil {
		return 0, err
	}
	if current.Prices != b.row.Prices || versions != b.clusterVersions ||
		!sameNullTime(current.BillingPeriodStart, b.row.BillingPeriodStart) || !sameNullTime(current.BillingPeriodEnd, b.row.BillingPeriodEnd) {
		return 0, errPrepaidBasisChanged
	}
	return current.Settlements, nil
}

// usageClusterIDs are the clusters whose prices rate the usage.
func usageClusterIDs[V any](perCluster map[string]V) []string {
	ids := make([]string, 0, len(perCluster))
	for clusterID := range perCluster {
		if clusterID != "" {
			ids = append(ids, clusterID)
		}
	}
	return ids
}
