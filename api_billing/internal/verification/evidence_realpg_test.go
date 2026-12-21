//go:build schema_verify

package verification

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/google/uuid"
)

// evidenceFixture writes one tenant's billing history the way the billing
// paths do, so the database triggers decide its trust level.
type evidenceFixture struct {
	t     *testing.T
	db    *sql.DB
	tiers map[string]string
}

type evidenceTenant struct {
	id, subscription string
}

func newEvidenceFixture(t *testing.T, db *sql.DB) evidenceFixture {
	t.Helper()
	f := evidenceFixture{t: t, db: db, tiers: map[string]string{}}
	for _, tier := range []struct {
		name     string
		price    int
		contract bool
	}{{"free", 0, false}, {"payg", 0, false}, {"supporter", 79, false}, {"enterprise", 0, true}} {
		f.tiers[tier.name] = uuid.NewString()
		f.exec(`INSERT INTO purser.billing_tiers (id, tier_name, display_name, base_price, is_enterprise) VALUES ($1, $2, $2, $3, $4)`,
			f.tiers[tier.name], tier.name, tier.price, tier.contract)
	}
	return f
}

func (f evidenceFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, query)
	}
}

func (f evidenceFixture) tenant(tier string) evidenceTenant {
	f.t.Helper()
	tenant := evidenceTenant{id: uuid.NewString(), subscription: uuid.NewString()}
	f.exec(`INSERT INTO purser.tenant_subscriptions (id, tenant_id, tier_id, status, billing_model) VALUES ($1, $2, $3, 'active', 'prepaid')`,
		tenant.subscription, tenant.id, f.tiers[tier])
	return tenant
}

func (f evidenceFixture) move(tenant evidenceTenant, tier string) {
	f.t.Helper()
	f.exec(`UPDATE purser.tenant_subscriptions SET tier_id = $2 WHERE id = $1`, tenant.subscription, f.tiers[tier])
}

func (f evidenceFixture) transaction(tenant evidenceTenant, cents int64, kind, referenceType, reference string) string {
	f.t.Helper()
	id := uuid.NewString()
	f.exec(`INSERT INTO purser.balance_transactions (id, tenant_id, amount_cents, balance_after_cents, transaction_type, reference_type, reference_id)
VALUES ($1, $2, $3, 0, $4, $5, $6)`, id, tenant.id, cents, kind, referenceType, reference)
	return id
}

func (f evidenceFixture) cardTopup(tenant evidenceTenant, cents int64) string {
	f.t.Helper()
	topup := uuid.NewString()
	f.exec(`INSERT INTO purser.pending_topups (id, tenant_id, provider, amount_cents, currency, status, expires_at,
    original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date)
VALUES ($1, $2, 'stripe', $3, 'EUR', 'completed', NOW(), $3, 'EUR', $3, 1, 'identity', CURRENT_DATE)`, topup, tenant.id, cents)
	f.transaction(tenant, cents, "topup", "topup", topup)
	return topup
}

func (f evidenceFixture) invoicePayment(tenant evidenceTenant, cents int64) string {
	f.t.Helper()
	invoice, payment := uuid.NewString(), uuid.NewString()
	f.exec(`INSERT INTO purser.billing_invoices (id, tenant_id, status, currency, amount, due_date) VALUES ($1, $2, 'paid', 'EUR', $3::numeric / 100, NOW())`,
		invoice, tenant.id, cents)
	f.exec(`INSERT INTO purser.billing_payments (id, invoice_id, tenant_id, method, amount, currency, status,
    original_amount_cents, original_currency, eur_amount_cents, fx_units_per_eur, fx_source, fx_reference_date)
VALUES ($1, $2, $3, 'card', $4::numeric / 100, 'EUR', 'confirmed', $4::bigint, 'EUR', $4::bigint, 1, 'identity', CURRENT_DATE)`,
		payment, invoice, tenant.id, cents)
	return payment
}

func (f evidenceFixture) stripeDocument(tenant evidenceTenant, kind, status string, cents int64, source string) string {
	f.t.Helper()
	id := kind + "_" + uuid.NewString()
	f.exec(`INSERT INTO purser.provider_billing_documents (tenant_id, provider, provider_account_id, livemode, document_kind, provider_document_id,
    original_number, source_invoice_id, status, currency, gross_minor, tax_status, tax_groups, supplier_snapshot, customer_snapshot, raw_facts, issued_at)
VALUES ($1, 'stripe', 'acct_test', TRUE, $2, $3, $3, NULLIF($4, ''), $5, 'EUR', $6, 'legacy_unknown', '[]', '{}', '{}', '{}', NOW())`,
		tenant.id, kind, id, source, status, cents)
	return id
}

func (f evidenceFixture) grant(tenant evidenceTenant) {
	f.t.Helper()
	f.exec(`INSERT INTO purser.subscription_operator_grants (subscription_id, base_price, waive_usage, reason, granted_by) VALUES ($1, 0, TRUE, 'sponsored', 'operator')`,
		tenant.subscription)
}

// expect checks the recorded method ("" without a verified row) and the
// evidence a tenant without a row would read.
func (f evidenceFixture) expect(stage string, tenant evidenceTenant, recorded, evidence string) {
	f.t.Helper()
	var gotRecorded, gotEvidence string
	if err := f.db.QueryRowContext(f.t.Context(), `SELECT
    COALESCE((SELECT method FROM purser.tenant_verifications WHERE tenant_id = $1 AND status = 'verified'), ''),
    purser.tenant_verification_evidence($1)`, tenant.id).Scan(&gotRecorded, &gotEvidence); err != nil {
		f.t.Fatal(err)
	}
	if gotRecorded != recorded || gotEvidence != evidence {
		f.t.Errorf("%s: verified by %q with evidence %q, want %q and %q", stage, gotRecorded, gotEvidence, recorded, evidence)
	}
}

// A tenant is verified by a payment, a tier it committed to, or an operator
// grant. No sequence of plan changes and credit that costs nothing verifies it.
func TestVerificationNeedsPaymentCommitmentOrGrant_RealPG(t *testing.T) {
	f := newEvidenceFixture(t, startVerificationRealPG(t))

	wallet := f.tenant("payg")
	f.expect("zero-balance wallet account", wallet, "", "")
	f.move(wallet, "free")
	f.expect("wallet account moved to Free", wallet, "", "")
	f.move(wallet, "payg")
	f.expect("free and back to pay as you go", wallet, "", "")
	f.transaction(wallet, 1000, "adjustment", "manual_adjustment", uuid.NewString())
	f.expect("operator credit", wallet, "", "")
	f.transaction(wallet, 0, "topup", "crypto_payment", uuid.NewString())
	f.expect("zero top-up", wallet, "", "")
	f.invoicePayment(wallet, 0)
	f.expect("zero invoice payment", wallet, "", "")
	f.stripeDocument(wallet, "provider_invoice", "paid", 0, "")
	f.stripeDocument(wallet, "provider_invoice", "open", 900, "")
	f.expect("zero and unpaid Stripe invoices", wallet, "", "")
	f.exec(`UPDATE purser.tenant_subscriptions SET pending_tier_id = $2 WHERE id = $1`, wallet.subscription, f.tiers["supporter"])
	f.expect("pending checkout", wallet, "", "")
	f.cardTopup(wallet, 500)
	f.expect("settled top-up", wallet, "payment", "payment")

	trial := f.tenant("free")
	f.exec(`UPDATE purser.tenant_subscriptions SET tier_id = $2, trial_ends_at = NOW() + INTERVAL '14 days' WHERE id = $1`, trial.subscription, f.tiers["supporter"])
	f.expect("trial without a payment method", trial, "", "")
	f.exec(`UPDATE purser.tenant_subscriptions SET payment_method = 'stripe' WHERE id = $1`, trial.subscription)
	f.expect("trial with a payment method", trial, "paid_tier", "paid_tier")

	paid := f.tenant("free")
	f.move(paid, "supporter")
	f.expect("committed tier", paid, "paid_tier", "paid_tier")
	f.expect("enterprise contract", f.tenant("enterprise"), "paid_tier", "paid_tier")

	invoiced := f.tenant("free")
	f.invoicePayment(invoiced, 1000)
	f.expect("invoice payment", invoiced, "payment", "payment")
	clusterSubscriber := f.tenant("payg")
	f.stripeDocument(clusterSubscriber, "provider_invoice", "paid", 900, "")
	f.expect("paid Stripe cluster invoice", clusterSubscriber, "payment", "payment")

	sponsored := f.tenant("payg")
	f.grant(sponsored)
	f.expect("operator grant on pay as you go", sponsored, "paid_tier", "paid_tier")
	f.exec(`DELETE FROM purser.subscription_operator_grants WHERE subscription_id = $1`, sponsored.subscription)
	f.expect("ended operator grant", sponsored, "paid_tier", "paid_tier")
	assigned := f.tenant("free")
	f.grant(assigned)
	f.expect("grant on Free", assigned, "", "")
	f.move(assigned, "payg")
	f.expect("grant that assigns pay as you go", assigned, "paid_tier", "paid_tier")

	held := f.tenant("free")
	f.exec(`INSERT INTO purser.tenant_verifications (tenant_id, status, method, operator_hold) VALUES ($1, 'unverified', 'operator', TRUE)`, held.id)
	f.cardTopup(held, 500)
	f.invoicePayment(held, 1000)
	f.stripeDocument(held, "provider_invoice", "paid", 900, "")
	f.move(held, "supporter")
	f.grant(held)
	f.expect("operator hold", held, "", "paid_tier")
}

// Returned money is no evidence, and it does not unverify a tenant either: the
// recorded trust level stays until an operator changes it.
func TestReturnedPaymentIsNoEvidenceButKeepsTheRow_RealPG(t *testing.T) {
	f := newEvidenceFixture(t, startVerificationRealPG(t))

	refunded := f.tenant("payg")
	topup := f.cardTopup(refunded, 500)
	f.exec(`UPDATE purser.pending_topups SET refunded_amount_cents = 200 WHERE id = $1`, topup)
	f.expect("partly refunded top-up", refunded, "payment", "payment")
	f.exec(`UPDATE purser.pending_topups SET refunded_amount_cents = 500 WHERE id = $1`, topup)
	f.expect("refunded top-up", refunded, "payment", "")

	reorged := f.tenant("payg")
	credit := f.transaction(reorged, 500, "topup", "crypto_payment", uuid.NewString())
	reversal := f.transaction(reorged, -500, "reversal", "crypto_reorg", uuid.NewString())
	f.exec(`UPDATE purser.balance_transactions SET reverses_transaction_id = $2 WHERE id = $1`, reversal, credit)
	f.expect("reorged crypto top-up", reorged, "payment", "")

	failed := f.tenant("payg")
	nonce := uuid.NewString()
	f.transaction(failed, 500, "topup", "x402_payment", nonce)
	f.transaction(failed, -500, "reversal", "x402_failed", nonce)
	f.expect("failed x402 payment", failed, "payment", "")

	reversed := f.tenant("free")
	payment := f.invoicePayment(reversed, 1000)
	f.exec(`UPDATE purser.billing_payments SET reversed_amount_cents = 1000 WHERE id = $1`, payment)
	f.expect("reversed invoice payment", reversed, "payment", "")

	credited := f.tenant("payg")
	invoice := f.stripeDocument(credited, "provider_invoice", "paid", 900, "")
	f.stripeDocument(credited, "provider_credit_note", "issued", 900, invoice)
	f.expect("credited Stripe invoice", credited, "payment", "")
}

// A tenant already recorded as verified by the zero-priced tier stays verified,
// also after it moves to Free, and the operator review counts and lists it on
// either plan until an operator confirms it.
func TestVerificationReviewListsTierVerificationsWithoutEvidence_RealPG(t *testing.T) {
	db := startVerificationRealPG(t)
	f := newEvidenceFixture(t, db)
	record := func(tenant evidenceTenant) {
		f.exec(`INSERT INTO purser.tenant_verifications (tenant_id, status, method, verified_at) VALUES ($1, 'verified', 'paid_tier', NOW())
ON CONFLICT (tenant_id) DO NOTHING`, tenant.id)
	}
	first, second, paying, topped := f.tenant("payg"), f.tenant("payg"), f.tenant("supporter"), f.tenant("payg")
	for _, tenant := range []evidenceTenant{first, second, paying, topped} {
		record(tenant)
	}
	f.exec(`UPDATE purser.tenant_verifications SET verified_at = verified_at - INTERVAL '1 hour' WHERE tenant_id = $1`, first.id)
	f.cardTopup(topped, 500)
	f.expect("existing verified tenant on pay as you go", second, "paid_tier", "")
	f.move(first, "free")
	f.expect("existing verified tenant after moving to Free", first, "paid_tier", "")

	review := func(limit int32) []purserdb.ListTenantVerificationsWithoutEvidenceRow {
		t.Helper()
		rows, err := purserdb.New(db).ListTenantVerificationsWithoutEvidence(t.Context(), limit)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	rows := review(10)
	if len(rows) != 2 || rows[0].Total != 2 || rows[0].TenantID != first.id || rows[1].TenantID != second.id || rows[0].TierName != "free" || rows[1].TierName != "payg" {
		t.Fatalf("review = %+v, want the two tenants without evidence", rows)
	}
	if limited := review(1); len(limited) != 1 || limited[0].Total != 2 {
		t.Fatalf("limited review = %+v, want one of two", limited)
	}
	if _, err := New(db, cardBlocklist{}).SetByOperator(context.Background(), first.id, true, "operator", "known customer"); err != nil {
		t.Fatal(err)
	}
	if rows = review(10); len(rows) != 1 || rows[0].TenantID != second.id {
		t.Fatalf("review after confirming one tenant = %+v", rows)
	}
}

// One card verifies one account. A holder that only sits on zero-balance pay
// as you go blocks its card like a free holder; one that paid does not.
func TestCardOfUnpaidPayAsYouGoTenantVerifiesNoOther_RealPG(t *testing.T) {
	db := startVerificationRealPG(t)
	f := newEvidenceFixture(t, db)
	svc := New(db, cardBlocklist{})
	card := Card{Fingerprint: "fp_wallet", Brand: "visa", Last4: "4242"}
	holder, other := f.tenant("payg"), f.tenant("payg")
	if outcome, err := svc.VerifyByCard(t.Context(), holder.id, card); err != nil || !outcome.Verified {
		t.Fatalf("wallet account card verification = %+v, %v; want verified", outcome, err)
	}
	if outcome, err := svc.VerifyByCard(t.Context(), other.id, card); err != nil || outcome.Refusal != RefusalDuplicateCard {
		t.Fatalf("second wallet account with the card = %+v, %v; want the duplicate-card refusal", outcome, err)
	}
	f.cardTopup(holder, 500)
	if outcome, err := svc.VerifyByCard(t.Context(), other.id, card); err != nil || !outcome.Verified {
		t.Fatalf("card of a paying holder = %+v, %v; want verified", outcome, err)
	}
}
