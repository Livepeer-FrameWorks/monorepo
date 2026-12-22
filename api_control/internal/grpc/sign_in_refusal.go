package grpc

import (
	"context"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// inactiveUserError refuses the proven credential of a user whose is_active is
// false. That holds for a deactivated user and for every user of a suspended
// tenant, so the tenant's state decides which of the two is reported.
func (s *CommodoreServer) inactiveUserError(ctx context.Context, q *commodoredb.Queries, tenantID string) error {
	suspended, err := s.tenantSuspensions.tenantSuspended(ctx, tenantID, q.IsTenantSuspended)
	if err != nil {
		return failRequest(ctx, s.logger.WithField("tenant_id", tenantID), err,
			"Failed to read tenant suspension for a refused sign-in", status.Error(codes.Unavailable, "tenant state unavailable"))
	}
	if suspended {
		return grpcutil.AccountSuspendedSignInError()
	}
	return grpcutil.AccountDeactivatedError()
}

// onlyUserDeactivated reports whether an inactive user's tenant is not
// suspended. It decides wording only, so a failed read answers false.
func (s *CommodoreServer) onlyUserDeactivated(ctx context.Context, tenantID string) bool {
	suspended, err := s.tenantSuspensions.tenantSuspended(ctx, tenantID, commodoredb.New(s.db).IsTenantSuspended)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to read tenant suspension for a refused credential")
	}
	return err == nil && !suspended
}

// walletRefusalReason names why a wallet that proved its key was refused, or
// "" when err is not such a refusal.
func walletRefusalReason(err error) string {
	_, limited := grpcutil.SignupRateLimited(err)
	switch {
	case grpcutil.IsSignupRefused(err):
		return "wallet_blocked"
	case grpcutil.IsNetworkRefused(err):
		return "network_refused"
	case grpcutil.IsSignupsPaused(err):
		return "signups_paused"
	case limited:
		return "signup_rate_limited"
	case grpcutil.IsSuspendedSignIn(err):
		return "account_suspended"
	case grpcutil.IsAccountDeactivated(err):
		return "account_inactive"
	}
	return ""
}

// observeWalletRefusal logs and counts a refused wallet sign-in. The caller is
// not told the reason, so support finds it here by wallet address.
func (s *CommodoreServer) observeWalletRefusal(ctx context.Context, walletAddress string, err error) {
	reason := walletRefusalReason(err)
	if reason == "" {
		return
	}
	if s.metrics != nil && s.metrics.WalletSignInRefusals != nil {
		s.metrics.WalletSignInRefusals.WithLabelValues(reason).Inc()
	}
	s.logger.WithFields(logging.Fields{
		"refusal_reason": reason, "wallet_address": walletAddress, "client_ip": requestClientIP(ctx),
	}).Warn("Refused a wallet sign-in")
}
