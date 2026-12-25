package grpc

import (
	"context"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

// foreignTenantAdmission is what a user token learns about another tenant's
// admission. A v0.3.24 gateway asks with the viewer's token after the viewer
// paid for the owner's stream, and refuses the viewer without an answer. It
// decides on these fields only; the tier matters to it as free or not. The
// owner's balance, plan, payment provider and grants stay out.
func foreignTenantAdmission(full *purserpb.GetTenantAdmissionStatusResponse) *purserpb.GetTenantAdmissionStatusResponse {
	tier := full.GetTierName()
	switch {
	case tier == "":
	case strings.EqualFold(tier, "free"):
		tier = "free"
	default:
		tier = "paid"
	}
	return &purserpb.GetTenantAdmissionStatusResponse{
		BillingModel:      full.GetBillingModel(),
		IsSuspended:       full.GetIsSuspended(),
		IsBalanceNegative: full.GetIsBalanceNegative(),
		CollectionReady:   full.GetCollectionReady(),
		TierName:          tier,
	}
}

func (s *PurserServer) recordForeignTenantCompatRead(ctx context.Context, method, requestedTenantID string) {
	if s.metrics != nil && s.metrics.ForeignTenantCompatReads != nil {
		s.metrics.ForeignTenantCompatReads.WithLabelValues(method).Inc()
	}
	s.logger.WithFields(logging.Fields{
		"method": method, "tenant_id": ctxkeys.GetTenantID(ctx), "requested_tenant_id": requestedTenantID, "auth_type": ctxkeys.GetAuthType(ctx),
	}).Warn("Answered a user token about another tenant for a gateway of the previous release")
}
