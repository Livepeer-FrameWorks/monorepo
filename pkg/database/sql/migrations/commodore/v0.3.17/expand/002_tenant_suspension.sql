-- A suspended tenant keeps its users, wallets and API tokens; suspended_at alone
-- decides whether the tenant's access is refused.
ALTER TABLE commodore.tenant_account_states ADD COLUMN IF NOT EXISTS suspended_at TIMESTAMPTZ;
ALTER TABLE commodore.tenant_account_states ADD COLUMN IF NOT EXISTS suspended_by TEXT;
ALTER TABLE commodore.tenant_account_states ADD COLUMN IF NOT EXISTS suspension_reason TEXT;
