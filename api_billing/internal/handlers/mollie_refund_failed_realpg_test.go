//go:build schema_verify

package handlers

import (
	"net/http"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/shopspring/decimal"
)

// A Mollie refund that fails never paid the customer. Read from the payment's refund list, it is returned like a
// failed Stripe refund: the invoice payment counts again and the invoice is paid again, the refund's reversal ends
// failed with a refund_failed anomaly, and a repeated webhook moves nothing twice. A later refund of the same payment
// is recorded under its own ID for its own amount.
func TestMollieRefundFailedRestoresInvoicePayment_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	fixture, client := installMollieFixture(t)
	service := &Service{db: db, logger: logging.NewLogger(), mollieClient: client}
	source, invoice := mollieInvoiceSource(t, db, seedPrepaidLedgerTenant(t, db))
	created := time.Now().UTC().Add(-time.Hour)

	type refund struct {
		id, status string
		cents      int64
		at         time.Time
	}
	var refunds []refund
	fixture.route(http.MethodGet, "/v2/payments/"+source.payment+"/refunds", func(recordedProviderRequest) (int, any) {
		listed := make([]map[string]any, 0, len(refunds))
		for _, r := range refunds {
			listed = append(listed, map[string]any{"resource": "refund", "id": r.id, "status": r.status, "paymentId": source.payment,
				"amount": map[string]string{"currency": "EUR", "value": decimal.New(r.cents, -2).StringFixed(2)}, "createdAt": r.at.Format(time.RFC3339)})
		}
		return http.StatusOK, map[string]any{"count": len(listed), "_embedded": map[string]any{"refunds": listed}, "_links": map[string]any{}}
	})
	webhook := func(refundedCents int64) {
		t.Helper()
		payment := &mollie.Payment{ID: source.payment,
			AmountRefunded: &mollie.Amount{Value: decimal.New(refundedCents, -2).StringFixed(2), Currency: "EUR"},
			Links:          mollie.PaymentLinks{Refunds: &mollie.URL{Href: "https://api.mollie.com/v2/payments/" + source.payment + "/refunds"}}}
		if _, err := service.applyMolliePaymentReversalsIfAny(t.Context(), payment); err != nil {
			t.Fatalf("Mollie payment webhook: %v", err)
		}
	}
	state := func() (reversed int64, status string) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT p.reversed_amount_cents, i.status FROM purser.billing_payments p JOIN purser.billing_invoices i ON i.id=p.invoice_id WHERE p.id=$1`, source.id).Scan(&reversed, &status); err != nil {
			t.Fatal(err)
		}
		return reversed, status
	}
	reversalStatus := func(id string) string {
		t.Helper()
		var status string
		if err := db.QueryRowContext(t.Context(), `SELECT status FROM purser.payment_reversals WHERE provider='mollie' AND provider_reversal_id=$1`, id).Scan(&status); err != nil {
			t.Fatalf("reversal %s: %v", id, err)
		}
		return status
	}

	refunds = []refund{{"re_fails", "pending", 2000, created}}
	webhook(2000)
	if reversed, status := state(); reversed != 2000 || status != "pending" || reversalStatus("re_fails") != "succeeded" {
		t.Fatalf("after the refund: reversed %d, invoice %s; want 2000 and pending", reversed, status)
	}

	refunds[0].status = "failed"
	for range 2 {
		webhook(0)
		if reversed, status := state(); reversed != 0 || status != "paid" {
			t.Fatalf("after the refund failed: reversed %d, invoice %s; want 0 and paid", reversed, status)
		}
		if got := reversalStatus("re_fails"); got != "failed" {
			t.Fatalf("failed refund reversal is %s, want failed", got)
		}
		if open := refundFailedAnomalies(t, db, "re_fails"); open != 1 {
			t.Fatalf("open refund_failed anomalies = %d, want 1", open)
		}
	}

	refunds = append(refunds, refund{"re_later", "refunded", 500, created.Add(time.Minute)})
	webhook(500)
	if reversed, _ := state(); reversed != 500 || reversalStatus("re_later") != "succeeded" {
		t.Fatalf("a later refund reversed %d, want its own 500", reversed)
	}
	_ = invoice
}
