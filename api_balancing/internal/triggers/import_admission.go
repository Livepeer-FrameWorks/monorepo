package triggers

import "context"

// TenantMayImport reports whether a queued VOD import of the tenant may start.
// It refuses what Commodore refuses when an import is requested: an unverified,
// suspended or closed account. A negative prepaid balance is not refused. An
// account whose state cannot be read is not refused either, because a refusal
// ends the import and Commodore admitted the account when it was requested.
func (p *Processor) TenantMayImport(ctx context.Context, tenantID string) bool {
	billing := p.GetBillingStatus(ctx, "", tenantID)
	if billing == nil || billing.State == BillingStatusUnavailable {
		return true
	}
	if billing.AccountUnverified || billing.IsSuspended {
		return false
	}
	return billing.State != BillingStatusDenied || billing.IsBalanceNegative
}
