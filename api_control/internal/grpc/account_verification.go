package grpc

import (
	"context"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// accountVerificationURL is where an unverified account's owner verifies.
func (s *CommodoreServer) accountVerificationURL() string {
	return grpcutil.AccountVerificationURL(s.settings().Branding.WebAppURL)
}

// requireVerifiedAccount refuses a write an unverified account may not make:
// a restream target or a pull source. It fails closed when Purser cannot say.
func (s *CommodoreServer) requireVerifiedAccount(ctx context.Context, tenantID string) error {
	if s.streamAdmissionBilling == nil {
		return status.Error(codes.Unavailable, "account verification status unavailable")
	}
	billing, err := s.streamAdmissionBilling.GetTenantBillingStatus(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Account verification status unavailable")
		return status.Error(codes.Unavailable, "account verification status unavailable")
	}
	if billing.GetAccountUnverified() {
		return grpcutil.AccountVerificationRequiredError(s.accountVerificationURL())
	}
	return nil
}

// tenantAccountUnverified reports whether a running stream's restream targets
// and pull source must stay off. A Purser outage keeps them running: the
// account's trust level is also in its signed media authority, which every
// Foghorn enforces on its own.
func (s *CommodoreServer) tenantAccountUnverified(ctx context.Context, tenantID string) bool {
	if s.streamAdmissionBilling == nil {
		return false
	}
	billing, err := s.streamAdmissionBilling.GetTenantBillingStatus(ctx, tenantID)
	if err != nil {
		s.logger.WithFields(logging.Fields{"tenant_id": tenantID, "error": err}).Warn("Account verification status unavailable for a running stream")
		return false
	}
	return billing.GetAccountUnverified()
}

// ownerPreviewToken mints a short-lived token for an authenticated caller's
// own tenant. Foghorn admits it only for that tenant's streams, and only
// needs it while the tenant is unverified; it ignores the token otherwise.
// An anonymous viewer, which carries no user or tenant, gets none.
func (s *CommodoreServer) ownerPreviewToken(ctx context.Context) *string {
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" || ctxkeys.GetUserID(ctx) == "" || s.mediaAuthorityKeyID == "" || len(s.mediaAuthorityPrivateKey) == 0 {
		return nil
	}
	token, err := mediaauthority.SignOwnerPreview(s.mediaAuthorityPrivateKey, s.mediaAuthorityKeyID, tenantID, time.Now())
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Failed to sign owner preview token")
		return nil
	}
	return &token
}
