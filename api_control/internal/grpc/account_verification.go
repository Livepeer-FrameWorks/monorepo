package grpc

import (
	"context"
	"errors"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// accountVerificationURL is where an unverified account's owner verifies.
func (s *CommodoreServer) accountVerificationURL() string {
	return grpcutil.AccountVerificationURL(s.settings().Branding.WebAppURL)
}

// requireVerifiedAccount refuses a write an unverified account may not make:
// a restream target, a pull source or a video import. It fails closed when Purser cannot say.
func (s *CommodoreServer) requireVerifiedAccount(ctx context.Context, tenantID string, action grpcutil.VerifiedAction) error {
	if s.streamAdmissionBilling == nil {
		return status.Error(codes.Unavailable, "account verification status unavailable")
	}
	billing, err := s.streamAdmissionBilling.GetTenantBillingStatus(ctx, tenantID)
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Account verification status unavailable")
		return status.Error(codes.Unavailable, "account verification status unavailable")
	}
	if billing.GetAccountUnverified() {
		return grpcutil.AccountVerificationRequiredError(action, s.accountVerificationURL())
	}
	return nil
}

// tenantAccountUnverified reports whether a running stream's restream targets
// and pull source must stay off. When Purser cannot answer, the trust level
// of the tenant's current signed media authority decides, so a verified
// tenant keeps them through the outage; a tenant without a readable signed
// authority is treated as unverified.
func (s *CommodoreServer) tenantAccountUnverified(ctx context.Context, tenantID string) bool {
	if s.streamAdmissionBilling == nil {
		return false
	}
	billing, err := s.streamAdmissionBilling.GetTenantBillingStatus(ctx, tenantID)
	if err == nil {
		return billing.GetAccountUnverified()
	}
	unverified, signedErr := s.signedTenantAccountUnverified(ctx, tenantID)
	s.logger.WithFields(logging.Fields{
		"tenant_id": tenantID, "error": err, "signed_authority_error": signedErr, "account_unverified": unverified,
	}).Warn("Account verification status unavailable for a running stream; using the signed tenant authority")
	return unverified
}

// signedTenantAccountUnverified reads the trust level of the tenant's current
// signed media authority. It reports unverified when there is none.
func (s *CommodoreServer) signedTenantAccountUnverified(ctx context.Context, tenantID string) (bool, error) {
	if s.db == nil {
		return true, errors.New("no media authority database")
	}
	current, err := commodoredb.New(s.db).GetCurrentMediaAuthorityPayload(ctx, commodoredb.GetCurrentMediaAuthorityPayloadParams{
		AuthorityKind: "tenant", AuthorityID: tenantID,
	})
	if err != nil {
		return true, err
	}
	tenant := &mediaauthoritypb.TenantAuthority{}
	if err := proto.Unmarshal(current.Payload, tenant); err != nil {
		return true, err
	}
	if tenant.GetTenantId() != tenantID {
		return true, errors.New("signed tenant authority identity mismatch")
	}
	return tenant.GetAccountUnverified(), nil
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
