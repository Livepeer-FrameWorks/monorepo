//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"frameworks/api_billing/internal/fx"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// seedTaxedStripeTopup credits a USD 121.00 top-up that carried 21% Dutch VAT: EUR 80.00 net service credit,
// EUR 16.80 VAT and a funded advance invoice, mapped to its Stripe charge.
func seedTaxedStripeTopup(t *testing.T, db *sql.DB) (service *Service, tenant, topup, pi, charge string) {
	t.Helper()
	ctx := context.Background()
	tenant = seedPrepaidLedgerTenant(t, db)
	topup = uuid.NewString()
	now := time.Now().UTC()
	money, cash, err := quoteAdvanceMoney(10000, 2100, fx.Rate{Currency: "USD", UnitsPerEUR: decimal.RequireFromString("1.25"), Source: "ecb", ReferenceDate: fx.Date(now)})
	if err != nil {
		t.Fatal(err)
	}
	a := invoiceTaxAssessment{Advance: &money, DocumentKind: "full", Decision: vatDecision{Country: "NL", RateBPS: 2100, Treatment: "domestic_vat", Source: "Dutch VAT", CheckedOn: now.Format(time.DateOnly), EffectiveFrom: "2026-01-01"}, Customer: CryptoBillingProfile{CustomerType: "consumer", Name: "Original Buyer", Email: "buyer@example.test", Address: json.RawMessage(`{"street":"Main1","city":"Leiden","postal_code":"1234","country":"NL"}`)}, Supplier: DocumentSupplier{Name: "DDVTech B.V.", Address: "Leiden, NL", VATNumber: "NL123456789B01", RegistrationNumber: "12345678"}, Net: money.NetEUR, VAT: money.VATEUR, Gross: money.GrossEUR, TaxPoint: now}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	pi = "pi_advance_" + topup
	if _, err = db.ExecContext(ctx, `INSERT INTO purser.pending_topups(id,tenant_id,provider,amount_cents,currency,status,expires_at,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date,net_eur_cents,vat_eur_cents,gross_eur_cents,tax_assessment) VALUES($1,$2,'stripe',12100,'USD','pending',NOW()+INTERVAL '1 hour',12100,'USD',9680,1.25,'ecb',CURRENT_DATE,8000,1680,9680,$3)`, topup, tenant, raw); err != nil {
		t.Fatal(err)
	}
	service = &Service{db: db, logger: logging.NewLogger()}
	if err = service.handlePrepaidCheckoutCompleted(ctx, "cs_"+topup, pi, tenant, topup, cash.OriginalMinor, "usd", ProviderStripe, true); err != nil {
		t.Fatalf("settle taxed top-up: %v", err)
	}
	charge = "ch_advance_" + topup
	mapStripeCharge(t, db, charge, tenant, pi)
	return service, tenant, topup, pi, charge
}

func deliverStripeDispute(t *testing.T, service *Service, kind, id, charge, status string, amount int64) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"id": id, "charge": charge, "amount": amount, "currency": "usd", "status": status})
	if err != nil {
		t.Fatal(err)
	}
	payload := StripeWebhookPayload{Type: kind}
	payload.Data.Object = raw
	if err = service.handleStripeChargeDispute(payload); err != nil {
		t.Fatalf("%s %s: %v", kind, id, err)
	}
}

// fundingInventory is the spendable taxed advance the tenant holds: the remaining net and VAT of every funding lot.
func fundingInventory(t *testing.T, db *sql.DB, tenant string) (net, vat int64) {
	t.Helper()
	if err := db.QueryRow(`SELECT COALESCE(SUM(remaining_net_eur_cents),0), COALESCE(SUM(remaining_vat_eur_cents),0)
FROM purser.prepaid_funding_lots WHERE tenant_id = $1`, tenant).Scan(&net, &vat); err != nil {
		t.Fatal(err)
	}
	return net, vat
}

// returnedAdvanceInvoice reads the advance invoice issued again when the provider returned reversal providerReversalID.
type returnedAdvanceInvoice struct {
	count                                    int
	id, status, taxStatus                    string
	net, vat, gross, documentGross, lotCount int64
}

func readReturnedAdvanceInvoice(t *testing.T, db *sql.DB, tenant, providerReversalID string) returnedAdvanceInvoice {
	t.Helper()
	var invoice returnedAdvanceInvoice
	if err := db.QueryRow(`SELECT COUNT(*) OVER (), invoice.id::text, invoice.status, invoice.tax_status,
       invoice.net_eur_cents, invoice.vat_eur_cents, invoice.gross_eur_cents, invoice.document_gross_minor,
       (SELECT COUNT(*) FROM purser.prepaid_funding_lots lot WHERE lot.source_document_id = invoice.id)
FROM purser.billing_invoices invoice
JOIN purser.payment_reversals reversal ON reversal.id::text = invoice.source_reference_id
WHERE invoice.tenant_id = $1 AND invoice.source_reference_type = 'payment_reversal_returned'
  AND reversal.provider_reversal_id = $2`, tenant, providerReversalID).Scan(&invoice.count, &invoice.id, &invoice.status,
		&invoice.taxStatus, &invoice.net, &invoice.vat, &invoice.gross, &invoice.documentGross, &invoice.lotCount); err != nil {
		t.Fatalf("read the advance invoice issued again for %s: %v", providerReversalID, err)
	}
	return invoice
}

// A won dispute of a top-up that carried VAT returns what the dispute took: the net service credit to the wallet and,
// because the dispute's credit note cancelled the original supply, a new advance invoice for the same net and VAT at
// the original tax decision, with its funding lot. Replays issue nothing more, and a later dispute is credited against
// that new invoice.
func TestStripeTaxedTopupDisputeReinstatedReissuesTheAdvance_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	service, tenant, topup, _, charge := seedTaxedStripeTopup(t, db)

	deliverStripeDispute(t, service, "charge.dispute.funds_withdrawn", "dp_taxed", charge, "needs_response", 12100)
	if got := admissionBalanceCents(t, db, tenant); got != 0 {
		t.Fatalf("balance after the withdrawal = %d, want 0", got)
	}
	if net, vat := fundingInventory(t, db, tenant); net != 0 || vat != 0 {
		t.Fatalf("funding inventory after the withdrawal = %d/%d, want 0/0", net, vat)
	}

	for range 2 {
		deliverStripeDispute(t, service, "charge.dispute.funds_reinstated", "dp_taxed", charge, "won", 12100)
	}
	if got := admissionBalanceCents(t, db, tenant); got != 8000 {
		t.Fatalf("balance after the win = %d, want the 8000 net credit back", got)
	}
	var refunded int64
	if err := db.QueryRow(`SELECT refunded_amount_cents FROM purser.pending_topups WHERE id = $1`, topup).Scan(&refunded); err != nil {
		t.Fatal(err)
	}
	if row := readReversal(t, db, "dp_taxed"); row.status != "reinstated" || !row.flagged || refunded != 0 {
		t.Fatalf("won taxed dispute = %+v with %d refunded, want reinstated, flagged and 0", row, refunded)
	}
	invoice := readReturnedAdvanceInvoice(t, db, tenant, "dp_taxed")
	if invoice.count != 1 || invoice.status != "paid" || invoice.taxStatus != "ready" || invoice.net != 8000 || invoice.vat != 1680 ||
		invoice.gross != 9680 || invoice.documentGross != 12100 || invoice.lotCount != 1 {
		t.Fatalf("advance issued again = %+v; want one paid ready invoice of 8000+1680=9680 EUR, 12100 USD, with one funding lot", invoice)
	}
	if net, vat := fundingInventory(t, db, tenant); net != 8000 || vat != 1680 {
		t.Fatalf("funding inventory after the win = %d/%d, want 8000/1680", net, vat)
	}

	deliverStripeDispute(t, service, "charge.dispute.funds_withdrawn", "dp_taxed_again", charge, "needs_response", 12100)
	if got := admissionBalanceCents(t, db, tenant); got != 0 {
		t.Fatalf("balance after a second dispute = %d, want 0", got)
	}
	var source string
	if err := db.QueryRow(`SELECT note.source_document_id::text FROM purser.credit_notes note
JOIN purser.payment_reversals reversal ON reversal.id::text = note.reversal_reference_id
WHERE note.tenant_id = $1 AND reversal.provider_reversal_id = 'dp_taxed_again'`, tenant).Scan(&source); err != nil {
		t.Fatalf("read the second dispute's credit note: %v", err)
	}
	if source != invoice.id {
		t.Fatalf("second dispute credited invoice %s, want the advance issued again %s", source, invoice.id)
	}
	if net, vat := fundingInventory(t, db, tenant); net != 0 || vat != 0 {
		t.Fatalf("funding inventory after a second dispute = %d/%d, want 0/0", net, vat)
	}
}
