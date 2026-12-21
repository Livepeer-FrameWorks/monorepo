//go:build schema_verify

package datamigrations

import (
	"context"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/google/uuid"
)

// contractTenant is a tenant on a tier it committed to: the ledger fixture's
// tier has no price, which is no evidence of payment.
func (f ledgerFixture) contractTenant(tenantID string) {
	f.t.Helper()
	f.tenant(tenantID)
	f.exec(`UPDATE purser.billing_tiers SET is_enterprise = TRUE
WHERE id = (SELECT tier_id FROM purser.tenant_subscriptions WHERE tenant_id = $1)`, tenantID)
}

// Existing tenants are classified by their history: a paid tier or a
// successful payment verifies a tenant, and an existing free tenant without
// one stays unverified, with its media authority queued for recompilation.
func TestTenantVerificationClassificationVerifiesOnlyPayingTenants_RealPG(t *testing.T) {
	db := startPreContractPurserRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	f := ledgerFixture{t: t, db: db}
	freeTier := uuid.NewString()
	f.exec(`INSERT INTO purser.billing_tiers (id, tier_name, display_name, currency) VALUES ($1, 'free', 'Free', 'EUR')`, freeTier)
	const (
		freeTenant     = "13000000-0000-4000-8000-0000000000b1"
		toppedUpTenant = "13000000-0000-4000-8000-0000000000b2"
		paidTenant     = "13000000-0000-4000-8000-0000000000b3"
		invoicedTenant = "13000000-0000-4000-8000-0000000000b4"
	)
	for _, tenant := range []string{freeTenant, toppedUpTenant, invoicedTenant} {
		f.exec(`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model) VALUES ($1, $2, 'active', 'postpaid')`, tenant, freeTier)
	}
	f.contractTenant(paidTenant)
	f.creditedTopup(toppedUpTenant, "EUR", 500, time.Now())
	invoice := uuid.NewString()
	f.exec(`INSERT INTO purser.billing_invoices (id, tenant_id, status, currency, amount, due_date) VALUES ($1, $2, 'paid', 'EUR', 10, NOW())`, invoice, invoicedTenant)
	f.exec(`INSERT INTO purser.billing_payments (invoice_id, tenant_id, method, amount, currency, status) VALUES ($1, $2, 'card', 10, 'EUR', 'confirmed')`, invoice, invoicedTenant)
	// History written before the expand triggers existed: no verification rows.
	f.exec(`DELETE FROM purser.tenant_verifications`)
	f.exec(`DELETE FROM purser.media_authority_refresh_outbox`)

	migration := TenantVerificationClassification()
	var checkpoint []byte
	for {
		progress, err := migration.Run(ctx, db, datamigrate.RunOptions{BatchSize: 2, Checkpoint: checkpoint})
		if err != nil {
			t.Fatalf("run classification: %v", err)
		}
		checkpoint = progress.Checkpoint
		if progress.Done {
			break
		}
	}
	if err := migration.Verify(ctx, db); err != nil {
		t.Fatalf("verify classification: %v", err)
	}
	for tenant, want := range map[string]string{freeTenant: "", toppedUpTenant: "payment", paidTenant: "paid_tier", invoicedTenant: "payment"} {
		var method string
		err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT method FROM purser.tenant_verifications WHERE tenant_id = $1 AND status = 'verified'), '')`, tenant).Scan(&method)
		if err != nil {
			t.Fatal(err)
		}
		if method != want {
			t.Fatalf("tenant %s verified by %q, want %q", tenant, method, want)
		}
	}
	if n := f.count(`SELECT COUNT(*) FROM purser.media_authority_refresh_outbox WHERE tenant_id = $1 AND reason = 'tenant_verification_changed'`, freeTenant); n != 1 {
		t.Fatalf("unverified free tenant has %d queued authority refreshes, want 1", n)
	}
}

// The expand triggers verify a tenant in the transaction that records its
// first payment, whichever code path wrote it.
func TestPaymentsVerifyTenantInTheirOwnTransaction_RealPG(t *testing.T) {
	db := startPreContractPurserRealPG(t)
	f := ledgerFixture{t: t, db: db}
	freeTier := uuid.NewString()
	f.exec(`INSERT INTO purser.billing_tiers (id, tier_name, display_name, currency) VALUES ($1, 'free', 'Free', 'EUR')`, freeTier)
	tenant := uuid.NewString()
	f.exec(`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model) VALUES ($1, $2, 'active', 'prepaid')`, tenant, freeTier)
	if n := f.count(`SELECT COUNT(*) FROM purser.tenant_verifications WHERE tenant_id = $1`, tenant); n != 0 {
		t.Fatalf("a free sign-up has %d verification rows, want none", n)
	}
	f.creditedTopup(tenant, "EUR", 100, time.Now())
	if n := f.count(`SELECT COUNT(*) FROM purser.tenant_verifications WHERE tenant_id = $1 AND status = 'verified' AND method = 'payment'`, tenant); n != 1 {
		t.Fatal("a wallet top-up did not verify the tenant")
	}
	if n := f.count(`SELECT COUNT(*) FROM purser.media_authority_refresh_outbox WHERE tenant_id = $1 AND reason = 'tenant_verification_changed'`, tenant); n != 1 {
		t.Fatal("verification did not queue a media authority refresh")
	}

	held := uuid.NewString()
	f.exec(`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model) VALUES ($1, $2, 'active', 'prepaid')`, held, freeTier)
	f.exec(`INSERT INTO purser.tenant_verifications (tenant_id, status, method, operator_hold) VALUES ($1, 'unverified', 'operator', TRUE)`, held)
	f.creditedTopup(held, "EUR", 100, time.Now())
	if n := f.count(`SELECT COUNT(*) FROM purser.tenant_verifications WHERE tenant_id = $1 AND status = 'verified'`, held); n != 0 {
		t.Fatal("a payment verified a tenant an operator unverified")
	}
}

// A tenant reads the same trust level before the classification writes its
// row as after: the billing reads answer a tenant without a row from
// purser.tenant_verification_evidence, the predicate the classification
// verifies by. A paying tenant therefore never reads unverified during the
// upgrade, and an explicit row, an operator unverify included, always wins.
func TestTenantTrustLevelAgreesBeforeAndAfterClassification_RealPG(t *testing.T) {
	db := startPreContractPurserRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	f := ledgerFixture{t: t, db: db}
	freeTier := uuid.NewString()
	f.exec(`INSERT INTO purser.billing_tiers (id, tier_name, display_name, currency) VALUES ($1, 'free', 'Free', 'EUR')`, freeTier)
	const (
		freeTenant     = "13000000-0000-4000-8000-0000000000c1"
		toppedUpTenant = "13000000-0000-4000-8000-0000000000c2"
		paidTenant     = "13000000-0000-4000-8000-0000000000c3"
		invoicedTenant = "13000000-0000-4000-8000-0000000000c4"
		heldTenant     = "13000000-0000-4000-8000-0000000000c5"
	)
	for _, tenant := range []string{freeTenant, toppedUpTenant, invoicedTenant} {
		f.exec(`INSERT INTO purser.tenant_subscriptions (tenant_id, tier_id, status, billing_model) VALUES ($1, $2, 'active', 'postpaid')`, tenant, freeTier)
	}
	f.contractTenant(paidTenant)
	f.contractTenant(heldTenant)
	f.creditedTopup(toppedUpTenant, "EUR", 500, time.Now())
	invoice := uuid.NewString()
	f.exec(`INSERT INTO purser.billing_invoices (id, tenant_id, status, currency, amount, due_date) VALUES ($1, $2, 'paid', 'EUR', 10, NOW())`, invoice, invoicedTenant)
	f.exec(`INSERT INTO purser.billing_payments (invoice_id, tenant_id, method, amount, currency, status) VALUES ($1, $2, 'card', 10, 'EUR', 'confirmed')`, invoice, invoicedTenant)
	f.exec(`DELETE FROM purser.tenant_verifications`)
	f.exec(`INSERT INTO purser.tenant_verifications (tenant_id, status, method, operator_hold) VALUES ($1, 'unverified', 'operator', TRUE)`, heldTenant)

	want := map[string]bool{freeTenant: false, toppedUpTenant: true, paidTenant: true, invoicedTenant: true, heldTenant: false}
	read := func(stage string) {
		t.Helper()
		queries := purserdb.New(db)
		for tenant, verified := range want {
			admission, err := queries.GetTenantAdmissionStatus(ctx, purserdb.GetTenantAdmissionStatusParams{TenantID: tenant, Currency: "EUR"})
			if err != nil {
				t.Fatalf("%s: admission of %s: %v", stage, tenant, err)
			}
			if admission.AccountVerified != verified {
				t.Errorf("%s: admission reads tenant %s verified=%v, want %v", stage, tenant, admission.AccountVerified, verified)
			}
			billingStatus, err := queries.GetTenantBillingStatus(ctx, purserdb.GetTenantBillingStatusParams{TenantID: tenant, Currency: "EUR"})
			if err != nil {
				t.Fatalf("%s: billing status of %s: %v", stage, tenant, err)
			}
			if billingStatus.AccountVerified != verified {
				t.Errorf("%s: billing status reads tenant %s verified=%v, want %v", stage, tenant, billingStatus.AccountVerified, verified)
			}
		}
	}
	read("before classification")

	migration := TenantVerificationClassification()
	for checkpoint := []byte(nil); ; {
		progress, err := migration.Run(ctx, db, datamigrate.RunOptions{BatchSize: 2, Checkpoint: checkpoint})
		if err != nil {
			t.Fatalf("run classification: %v", err)
		}
		checkpoint = progress.Checkpoint
		if progress.Done {
			break
		}
	}
	read("after classification")
	if n := f.count(`SELECT COUNT(*) FROM purser.tenant_verifications WHERE tenant_id = $1 AND operator_hold AND status = 'unverified'`, heldTenant); n != 1 {
		t.Fatal("classification lifted an operator hold")
	}

	// Locking a paying tenant without a row for a card verification writes it
	// verified, so a refused card cannot turn it unverified.
	lockTenant := "13000000-0000-4000-8000-0000000000c6"
	f.contractTenant(lockTenant)
	f.exec(`DELETE FROM purser.tenant_verifications WHERE tenant_id = $1`, lockTenant)
	locked, err := purserdb.New(db).LockTenantVerification(ctx, lockTenant)
	if err != nil || locked.Status != "verified" {
		t.Fatalf("lock of a paying tenant without a row = %+v, %v; want verified", locked, err)
	}
}
