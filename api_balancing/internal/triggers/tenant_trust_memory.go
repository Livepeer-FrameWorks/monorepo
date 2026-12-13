package triggers

import (
	"context"
	"database/sql"
	"errors"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// TenantTrustMemory keeps the last trust level a billing read returned for
// each tenant, across restarts.
type TenantTrustMemory interface {
	RememberTenantTrust(ctx context.Context, tenantID string, accountUnverified bool) error
	// RecallTenantTrust returns the remembered level; known is false when no
	// billing read ever answered for the tenant.
	RecallTenantTrust(ctx context.Context, tenantID string) (accountUnverified, known bool, err error)
}

// DBTenantTrustMemory keeps trust levels in foghorn.tenant_trust_levels.
type DBTenantTrustMemory struct {
	DB *sql.DB
}

// RememberTenantTrust implements TenantTrustMemory.
func (m DBTenantTrustMemory) RememberTenantTrust(ctx context.Context, tenantID string, accountUnverified bool) error {
	if m.DB == nil {
		return errors.New("tenant trust memory has no database")
	}
	return foghorndb.New(m.DB).RememberTenantTrust(ctx, foghorndb.RememberTenantTrustParams{
		TenantID: tenantID, AccountUnverified: accountUnverified,
	})
}

// RecallTenantTrust implements TenantTrustMemory.
func (m DBTenantTrustMemory) RecallTenantTrust(ctx context.Context, tenantID string) (bool, bool, error) {
	if m.DB == nil {
		return false, false, errors.New("tenant trust memory has no database")
	}
	unverified, err := foghorndb.New(m.DB).RecallTenantTrust(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return unverified, true, nil
}

// rememberTenantTrust records a trust level a billing read returned. The
// memory is written only when the level differs from the one this process
// last recorded, so steady reads cost no write.
func (p *Processor) rememberTenantTrust(ctx context.Context, tenantID string, accountUnverified bool) {
	if previous, ok := p.knownTrust.Load(tenantID); ok && previous.(bool) == accountUnverified { //nolint:errcheck // knownTrust holds only bool values
		return
	}
	if p.trustMemory != nil {
		writeCtx, cancel := context.WithTimeout(ctx, localTenantReadTimeout)
		err := p.trustMemory.RememberTenantTrust(writeCtx, tenantID, accountUnverified)
		cancel()
		if err != nil {
			p.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Recording tenant trust level failed")
			return
		}
	}
	p.knownTrust.Store(tenantID, accountUnverified)
}

// recallTenantTrust returns whether a tenant whose billing cannot be read is
// held to owner preview: its last observed trust level, or true when no level
// was ever observed or the memory cannot answer.
func (p *Processor) recallTenantTrust(ctx context.Context, tenantID string) bool {
	if known, ok := p.knownTrust.Load(tenantID); ok {
		return known.(bool) //nolint:errcheck // knownTrust holds only bool values
	}
	if p.trustMemory == nil {
		return true
	}
	readCtx, cancel := context.WithTimeout(ctx, localTenantReadTimeout)
	unverified, known, err := p.trustMemory.RecallTenantTrust(readCtx, tenantID)
	cancel()
	if err != nil {
		p.logger.WithError(err).WithField("tenant_id", tenantID).Warn("Reading remembered tenant trust level failed; holding to owner preview")
		return true
	}
	if !known {
		return true
	}
	p.knownTrust.Store(tenantID, unverified)
	return unverified
}

// SetTenantTrustMemory installs where remembered trust levels are kept.
func (p *Processor) SetTenantTrustMemory(memory TenantTrustMemory) {
	if p != nil {
		p.trustMemory = memory
	}
}
