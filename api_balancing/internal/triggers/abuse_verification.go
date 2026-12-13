package triggers

import (
	"context"

	"frameworks/api_balancing/internal/abuse"
)

// TenantVerification answers the abuse evaluator from the same trust level
// public playback admission uses. A tenant whose billing state cannot be
// read is VerificationUnknown, which never counts as unverified.
func (p *Processor) TenantVerification(ctx context.Context, tenantID string) abuse.Verification {
	if p == nil || tenantID == "" {
		return abuse.VerificationUnknown
	}
	billing := p.GetBillingStatus(ctx, "", tenantID)
	switch {
	case billing == nil || billing.State == BillingStatusUnavailable:
		return abuse.VerificationUnknown
	case billing.AccountUnverified:
		return abuse.VerificationUnverified
	default:
		return abuse.VerificationVerified
	}
}

var _ abuse.VerificationDirectory = (*Processor)(nil)
