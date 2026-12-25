//go:build schema_verify

package grpc

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	"github.com/google/uuid"
)

// GetPendingTopup and ListPendingTopups return the card a top-up was paid with, and no card for one that has none.
func TestPendingTopupReturnsItsCard_RealPG(t *testing.T) {
	db := startOperatorGrantDatabase(t)
	tenant, paid, unpaid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, row := range []struct {
		id, checkout string
		card         bool
	}{{paid, "cs_paid", true}, {unpaid, "cs_unpaid", false}} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.pending_topups(id,tenant_id,provider,checkout_id,amount_cents,currency,status,expires_at,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date,card_brand,card_last4,card_exp_month,card_exp_year)
VALUES($1,$2,'stripe',$3,1000,'EUR','completed',NOW(),1000,'EUR',1000,1,'identity',CURRENT_DATE,
       CASE WHEN $4 THEN 'visa' END, CASE WHEN $4 THEN '4242' END, CASE WHEN $4 THEN 12 END, CASE WHEN $4 THEN 2030 END)`,
			row.id, tenant, row.checkout, row.card); err != nil {
			t.Fatal(err)
		}
	}
	server := &PurserServer{db: db, logger: logging.NewLogger()}
	want := func(label string, card *purserpb.PaymentCard) {
		t.Helper()
		if card.GetBrand() != "visa" || card.GetLast4() != "4242" || card.GetExpMonth() != 12 || card.GetExpYear() != 2030 {
			t.Fatalf("%s card = %+v, want visa 4242 12/2030", label, card)
		}
	}
	byID, err := server.GetPendingTopup(serviceCallContext(), &purserpb.GetPendingTopupRequest{Lookup: &purserpb.GetPendingTopupRequest_TopupId{TopupId: paid}})
	if err != nil {
		t.Fatal(err)
	}
	want("by id", byID.GetCard())
	byCheckout, err := server.GetPendingTopup(serviceCallContext(), &purserpb.GetPendingTopupRequest{Provider: "stripe", Lookup: &purserpb.GetPendingTopupRequest_CheckoutId{CheckoutId: "cs_paid"}})
	if err != nil {
		t.Fatal(err)
	}
	want("by checkout", byCheckout.GetCard())
	listed, err := server.ListPendingTopups(t.Context(), &purserpb.ListPendingTopupsRequest{TenantId: tenant})
	if err != nil || len(listed.GetTopups()) != 2 {
		t.Fatalf("list = %+v, %v", listed, err)
	}
	for _, topup := range listed.GetTopups() {
		switch topup.GetId() {
		case paid:
			want("listed", topup.GetCard())
		case unpaid:
			if topup.Card != nil {
				t.Fatalf("top-up without a card listed with %+v", topup.Card)
			}
		}
	}
}
