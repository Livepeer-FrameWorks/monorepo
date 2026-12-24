package grpc

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"strings"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/resourcelimits"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// refuseStreamOverLimit refuses another stream for a tenant that keeps the
// most it may. It holds the tenant's limit lock until tx ends.
func refuseStreamOverLimit(ctx context.Context, q *commodoredb.Queries, tenantID string) error {
	if err := q.LockTenantResourceLimits(ctx, tenantID); err != nil {
		return txStatus(status.Error(codes.Internal, "failed to check the stream limit"), err)
	}
	streams, err := q.CountTenantStreams(ctx, tenantID)
	if err != nil {
		return txStatus(status.Error(codes.Internal, "failed to check the stream limit"), err)
	}
	if streams >= resourcelimits.StreamsPerTenant {
		return grpcutil.ResourceLimitError(grpcutil.LimitedStreams, resourcelimits.StreamsPerTenant)
	}
	return nil
}

// refusePushTargetOverLimit refuses another restream destination for a stream
// that has onStream of them, disabled ones included. The caller holds the
// tenant's limit lock.
func refusePushTargetOverLimit(ctx context.Context, q *commodoredb.Queries, tenantID string, onStream int) error {
	if onStream >= resourcelimits.RestreamTargetsPerStream {
		return grpcutil.ResourceLimitError(grpcutil.LimitedStreamRestreamTargets, resourcelimits.RestreamTargetsPerStream)
	}
	onTenant, err := q.CountTenantPushTargets(ctx, tenantID)
	if err != nil {
		return err
	}
	if onTenant >= resourcelimits.RestreamTargetsPerTenant {
		return grpcutil.ResourceLimitError(grpcutil.LimitedTenantRestreamTargets, resourcelimits.RestreamTargetsPerTenant)
	}
	return nil
}

// refuseEnablingOverLimit refuses enabling a disabled destination when its
// stream already has the most that can run at once. A stream can hold that
// many only if its destinations were stored without a limit. A destination the
// caller cannot update is left to the update, which reports it missing.
func refuseEnablingOverLimit(ctx context.Context, q *commodoredb.Queries, id, tenantID, userID string, tenantManager bool) error {
	if err := q.LockTenantResourceLimits(ctx, tenantID); err != nil {
		return err
	}
	target, err := q.GetPushTargetEnablement(ctx, commodoredb.GetPushTargetEnablementParams{
		ID: id, TenantID: tenantID, UserID: userID, TenantManager: tenantManager,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !target.IsEnabled && target.EnabledSiblings >= resourcelimits.RestreamTargetsPerStream {
		return grpcutil.ResourceLimitError(grpcutil.LimitedEnabledTargets, resourcelimits.RestreamTargetsPerStream)
	}
	return nil
}

// refuseAPITokenOverLimit refuses another API token for a tenant that has the
// most usable ones it may. It holds the tenant's limit lock until tx ends.
func refuseAPITokenOverLimit(ctx context.Context, q *commodoredb.Queries, tenantID string) error {
	if err := q.LockTenantResourceLimits(ctx, tenantID); err != nil {
		return err
	}
	tokens, err := q.CountUsableTenantAPITokens(ctx, tenantID)
	if err != nil {
		return err
	}
	if tokens >= resourcelimits.APITokensPerTenant {
		return grpcutil.ResourceLimitError(grpcutil.LimitedAPITokens, resourcelimits.APITokensPerTenant)
	}
	return nil
}

// refuseWalletOverLimit refuses linking another wallet to a user who has the
// most they may. It holds the tenant's limit lock until tx ends.
func refuseWalletOverLimit(ctx context.Context, q *commodoredb.Queries, tenantID, userID string) error {
	if err := q.LockTenantResourceLimits(ctx, tenantID); err != nil {
		return err
	}
	wallets, err := q.CountUserWallets(ctx, commodoredb.CountUserWalletsParams{TenantID: tenantID, UserID: userID})
	if err != nil {
		return err
	}
	if wallets >= resourcelimits.WalletsPerUser {
		return grpcutil.ResourceLimitError(grpcutil.LimitedLinkedWallets, resourcelimits.WalletsPerUser)
	}
	return nil
}

// One client network may create walletSignupBurst wallet accounts at once and
// one more per walletSignupRefill. An office or a host running several agents
// shares one address, so the burst covers a whole team starting together.
const (
	walletSignupBurst  = 10
	walletSignupRefill = 10 * time.Minute
)

// unknownSignupNetwork is the one budget of every creation whose client
// address is missing or unreadable, so leaving the address out never avoids
// the limit.
const unknownSignupNetwork = "unknown"

func walletSignupNetwork(clientIP string) string {
	clientIP = strings.TrimSpace(clientIP)
	if _, err := netip.ParseAddr(clientIP); err != nil {
		return unknownSignupNetwork
	}
	return middleware.IPRateLimitKey(clientIP)
}

// takeWalletSignup spends one account creation of the client's network, or
// refuses it with the time until the next one. The budget is one database row
// per network, so it holds across replicas.
func (s *CommodoreServer) takeWalletSignup(ctx context.Context, network string) error {
	q := commodoredb.New(s.db)
	refillSeconds := int64(walletSignupRefill / time.Second)
	var taken int64
	// Sign-ups of one network contend for its row, and the database can abort
	// one of them. An aborted statement spent nothing, so it is replayed.
	err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		var takeErr error
		taken, takeErr = q.TakeWalletSignup(ctx, commodoredb.TakeWalletSignupParams{
			Network: network, RefillSeconds: refillSeconds, Burst: walletSignupBurst,
		})
		return takeErr
	})
	if err != nil {
		s.logger.WithError(err).Error("Failed to read the wallet sign-up budget")
		return status.Error(codes.Unavailable, "sign-up limit unavailable")
	}
	if taken > 0 {
		return nil
	}
	retryAfter := walletSignupRefill
	if fullIn, readErr := q.GetWalletSignupFullIn(ctx, network); readErr == nil {
		retryAfter = time.Duration(fullIn-(walletSignupBurst-1)*refillSeconds) * time.Second
	}
	s.logger.WithFields(logging.Fields{"network": network, "retry_after_seconds": int64(retryAfter / time.Second)}).
		Warn("Refused a new wallet account: its network spent its sign-up budget")
	return grpcutil.SignupRateLimitedError(retryAfter)
}

// returnWalletSignup gives back a creation that produced no account, so a
// failure on this side does not count against the network.
func (s *CommodoreServer) returnWalletSignup(ctx context.Context, network string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	q := commodoredb.New(s.db)
	if err := database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		return q.ReturnWalletSignup(ctx, commodoredb.ReturnWalletSignupParams{
			RefillSeconds: int64(walletSignupRefill / time.Second), Network: network,
		})
	}); err != nil {
		s.logger.WithError(err).Warn("Failed to return a wallet sign-up to its network's budget")
	}
}
