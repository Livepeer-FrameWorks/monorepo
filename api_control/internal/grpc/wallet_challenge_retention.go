package grpc

import (
	"context"
	"fmt"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
)

const walletChallengeRetentionBatch int32 = 100

// sweepWalletChallengeRetention deletes one bounded batch of wallet sign-in
// challenges whose expiry or consumption is older than 24 hours. Every
// challenge is either unconsumed or consumed, so the two discovery queries
// together reach every row once it leaves the window. It also deletes one batch
// of wallet sign-up budgets that are full again.
func (s *CommodoreServer) sweepWalletChallengeRetention(ctx context.Context) (int64, error) {
	queries := commodoredb.New(s.dbFor(ctx))
	var deleted int64
	expired, err := queries.ListExpiredWalletChallengeKeys(ctx, walletChallengeRetentionBatch)
	if err != nil {
		return deleted, fmt.Errorf("discover expired wallet challenges: %w", err)
	}
	for _, id := range expired {
		count, deleteErr := queries.DeleteRetainedWalletChallenge(ctx, id)
		if deleteErr != nil {
			return deleted, fmt.Errorf("delete expired wallet challenge: %w", deleteErr)
		}
		deleted += count
	}
	consumed, err := queries.ListConsumedWalletChallengeKeys(ctx, walletChallengeRetentionBatch)
	if err != nil {
		return deleted, fmt.Errorf("discover consumed wallet challenges: %w", err)
	}
	for _, id := range consumed {
		count, deleteErr := queries.DeleteRetainedWalletChallenge(ctx, id)
		if deleteErr != nil {
			return deleted, fmt.Errorf("delete consumed wallet challenge: %w", deleteErr)
		}
		deleted += count
	}
	budgets, err := queries.DeleteFullWalletSignupBudgets(ctx, walletChallengeRetentionBatch)
	if err != nil {
		return deleted, fmt.Errorf("delete full wallet sign-up budgets: %w", err)
	}
	return deleted + budgets, nil
}

func (s *CommodoreServer) runWalletChallengeRetention(ctx context.Context) {
	if s.db == nil {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		sweepCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		deleted, err := s.sweepWalletChallengeRetention(sweepCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			s.logger.WithError(err).Warn("Wallet challenge retention sweep failed")
		} else if deleted > 0 {
			s.logger.WithField("deleted", deleted).Debug("Retired wallet challenges removed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
