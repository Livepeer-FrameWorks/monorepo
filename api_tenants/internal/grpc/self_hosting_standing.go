package grpc

import (
	"context"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// tenantMailboxClient answers whether a tenant has a verified mailbox.
type tenantMailboxClient interface {
	GetTenantPrimaryUser(ctx context.Context, tenantID string) (*commodorepb.GetTenantPrimaryUserResponse, error)
}

const selfHostingNeedsStanding = "verify an email address or add a payment before running your own cluster"

// requireSelfHostingStanding admits a tenant's own request for a cluster or an
// enrollment token once the tenant is verified or has a verified mailbox. A
// wallet account costs nothing to create, while each cluster takes a public
// certificate and DNS names, and its token enrolls a node. Service callers and
// platform operators act on behalf of a tenant they already know.
func (s *QuartermasterServer) requireSelfHostingStanding(ctx context.Context, tenantID string) error {
	if ctxkeys.GetAuthType(ctx) == "service" || ctxkeys.IsPlatformOperator(ctx) {
		return nil
	}
	known := true
	if s.tenantAdmission == nil {
		known = false
	} else if billing, err := s.tenantAdmission.status(ctx, tenantID); err != nil {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Could not read the verification of a tenant that wants to self-host")
		known = false
	} else if !billing.GetAccountUnverified() {
		return nil
	}
	if s.tenantMailbox == nil {
		known = false
	} else if user, err := s.tenantMailbox.GetTenantPrimaryUser(ctx, tenantID); err == nil {
		if user.GetVerifiedMailbox() {
			return nil
		}
	} else if status.Code(err) != codes.NotFound {
		s.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Could not read the mailbox of a tenant that wants to self-host")
		known = false
	}
	if !known {
		return status.Error(codes.Unavailable, "account verification is temporarily unavailable; try again")
	}
	return status.Error(codes.FailedPrecondition, selfHostingNeedsStanding)
}
