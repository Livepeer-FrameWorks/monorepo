package jobs

import (
	"context"
	"database/sql"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"
)

// housekeepingLease is how long a claim of the stream cleanup, staging cleanup
// and thumbnail recovery jobs stays with its replica. Each job renews the
// claims it is still working on (outbox.LeaseKeeper), so a batch may take many
// leases to work through; the lease only bounds how long the rows of a replica
// that died or was cut off stay claimed.
const housekeepingLease = time.Minute

// leaseSeconds is lease in whole seconds, at least one, as the claim and renew
// statements take it.
func leaseSeconds(lease time.Duration) int64 {
	return max(int64(lease/time.Second), 1)
}

// streamCleanupLeaseRenewer renews one claimed stream cleanup obligation,
// keyed by its asset key.
func streamCleanupLeaseRenewer(db *sql.DB) outbox.LeaseRenewer {
	return outbox.LeaseRenewerFunc(func(ctx context.Context, assetKey, token string, lease time.Duration) (bool, error) {
		n, err := foghorndb.New(db).RenewStreamCleanupObligationLease(ctx, foghorndb.RenewStreamCleanupObligationLeaseParams{
			LeaseSeconds: leaseSeconds(lease), AssetKey: assetKey, LeaseToken: sql.NullString{String: token, Valid: true},
		})
		return n == 1, err
	})
}

// thumbnailRecoveryLeaseRenewer renews one claimed recovery attempt, keyed by
// its attempt id.
func thumbnailRecoveryLeaseRenewer(db *sql.DB) outbox.LeaseRenewer {
	return outbox.LeaseRenewerFunc(func(ctx context.Context, attemptID, token string, lease time.Duration) (bool, error) {
		n, err := foghorndb.New(db).RenewThumbnailRecoveryLease(ctx, foghorndb.RenewThumbnailRecoveryLeaseParams{
			LeaseSeconds: leaseSeconds(lease), AttemptID: attemptID, LeaseToken: sql.NullString{String: token, Valid: true},
		})
		return n == 1, err
	})
}

// stagingCleanupLeaseRenewer renews a claimed staging cleanup batch, keyed by
// its token: the batch holds while any of its rows does, since one delete
// request removes all of them together.
func stagingCleanupLeaseRenewer(db *sql.DB, objectKeys []string) outbox.LeaseRenewer {
	return outbox.LeaseRenewerFunc(func(ctx context.Context, token, _ string, lease time.Duration) (bool, error) {
		n, err := foghorndb.New(db).RenewStagingCleanupItems(ctx, foghorndb.RenewStagingCleanupItemsParams{
			LeaseSeconds: leaseSeconds(lease), ObjectKeys: objectKeys, LeaseToken: token,
		})
		return n > 0, err
	})
}
