package datamigrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
)

const TenantVerificationClassificationID = "purser_tenant_verification_classification_v0_3_19"

// TenantVerificationClassificationReason is the audit reason of a tenant this
// migration verifies.
const TenantVerificationClassificationReason = "existing payment or paid tier at v0.3.19"

// TenantVerificationClassification classifies every existing tenant: a paid
// tier or any successful payment verifies it, and every other tenant stays
// unverified. Existing free tenants are not grandfathered. Each unverified
// tenant's media authority is recompiled so cells refuse its public playback
// now rather than at the authority's next scheduled refresh. The expand
// triggers verify tenants that pay while this runs.
func TenantVerificationClassification() datamigrate.Migration {
	return datamigrate.Migration{
		ID: TenantVerificationClassificationID, Service: "purser", IntroducedIn: "v0.3.19", RequiredBeforePhase: "postdeploy",
		Description: "verify existing tenants with a payment or paid tier and refresh the media authority of every unverified tenant",
		Run:         runTenantVerificationClassification, Verify: VerifyTenantVerificationClassification,
	}
}

type tenantVerificationCheckpoint struct {
	After string `json:"after"`
}

// tenantVerificationEvidenceSQL lists a batch of tenants after a cursor with
// the method their payment evidence verifies them by, or an empty string for none. The
// inventory spans tenants because classification is per tenant; every write
// below names one tenant.
const tenantVerificationEvidenceSQL = `WITH batch AS (
 SELECT DISTINCT tenant_id FROM purser.tenant_subscriptions
 WHERE ($1::text = '' OR tenant_id > $1::text::uuid)
 ORDER BY tenant_id LIMIT $2
)
SELECT b.tenant_id::text,
 CASE
  WHEN EXISTS (SELECT 1 FROM purser.tenant_subscriptions ts JOIN purser.billing_tiers bt ON bt.id = ts.tier_id
               WHERE ts.tenant_id = b.tenant_id AND ts.status <> 'cancelled' AND bt.tier_name <> 'free') THEN 'paid_tier'
  WHEN EXISTS (SELECT 1 FROM purser.balance_transactions tx
               WHERE tx.tenant_id = b.tenant_id AND tx.transaction_type = 'topup' AND tx.amount_cents > 0)
    OR EXISTS (SELECT 1 FROM purser.billing_payments bp
               WHERE bp.tenant_id = b.tenant_id AND bp.status = 'confirmed') THEN 'payment'
  ELSE ''
 END
FROM batch b ORDER BY b.tenant_id`

func runTenantVerificationClassification(ctx context.Context, db datamigrate.DB, opts datamigrate.RunOptions) (datamigrate.Progress, error) {
	var checkpoint tenantVerificationCheckpoint
	if len(opts.Checkpoint) > 0 {
		if err := json.Unmarshal(opts.Checkpoint, &checkpoint); err != nil {
			return datamigrate.Progress{}, fmt.Errorf("decode tenant verification checkpoint: %w", err)
		}
	}
	batch := opts.BatchSize
	if batch <= 0 {
		batch = 500
	}
	batch = min(batch, 5000)
	tenants, err := tenantVerificationEvidence(ctx, db, checkpoint.After, batch)
	if err != nil {
		return datamigrate.Progress{}, err
	}
	progress := datamigrate.Progress{Scanned: int64(len(tenants)), Done: len(tenants) < batch}
	for _, tenant := range tenants {
		checkpoint.After = tenant.id
		if opts.DryRun {
			if tenant.method != "" {
				progress.Changed++
			}
			continue
		}
		if tenant.method != "" {
			if _, verifyErr := db.ExecContext(ctx, `SELECT purser.verify_tenant_from_payment($1::text::uuid, $2, $3)`, tenant.id, tenant.method, TenantVerificationClassificationReason); verifyErr != nil {
				return datamigrate.Progress{}, fmt.Errorf("verify tenant %s: %w", tenant.id, verifyErr)
			}
			progress.Changed++
			continue
		}
		if _, refreshErr := db.ExecContext(ctx, `SELECT purser.enqueue_media_authority_refresh($1::text::uuid, 'tenant_verification_changed')`, tenant.id); refreshErr != nil {
			return datamigrate.Progress{}, fmt.Errorf("refresh media authority of unverified tenant %s: %w", tenant.id, refreshErr)
		}
		progress.Skipped++
	}
	encoded, err := json.Marshal(checkpoint)
	if err != nil {
		return datamigrate.Progress{}, err
	}
	progress.Checkpoint = encoded
	return progress, nil
}

type tenantEvidence struct {
	id, method string
}

func tenantVerificationEvidence(ctx context.Context, db datamigrate.DB, after string, limit int) ([]tenantEvidence, error) {
	rows, err := db.QueryContext(ctx, tenantVerificationEvidenceSQL, after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tenants []tenantEvidence
	for rows.Next() {
		var tenant tenantEvidence
		if err := rows.Scan(&tenant.id, &tenant.method); err != nil {
			return nil, err
		}
		tenants = append(tenants, tenant)
	}
	return tenants, rows.Err()
}

// VerifyTenantVerificationClassification rejects a tenant whose payment or
// paid tier left it unverified without an operator hold.
func VerifyTenantVerificationClassification(ctx context.Context, db datamigrate.DB) error {
	after := ""
	for {
		tenants, err := tenantVerificationEvidence(ctx, db, after, 500)
		if err != nil {
			return err
		}
		for _, tenant := range tenants {
			after = tenant.id
			if tenant.method == "" {
				continue
			}
			var verifiedOrHeld bool
			err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM purser.tenant_verifications
 WHERE tenant_id = $1::text::uuid AND (status = 'verified' OR operator_hold))`, tenant.id).Scan(&verifiedOrHeld)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if !verifiedOrHeld {
				return fmt.Errorf("tenant %s has a %s but is not verified", tenant.id, tenant.method)
			}
		}
		if len(tenants) < 500 {
			return nil
		}
	}
}
