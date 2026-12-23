package grpc

import (
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

// A new account has no billing details. Its first card top-up must come back
// with the code and fields that let the balance page link to the profile.
func TestCardTopupNamesTheMissingBillingDetails(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		email        any
		customer     any
		address      []byte
	}{
		{name: "new account", fields: "name,email,street,city,postal_code,country"},
		{name: "only the address is missing", fields: "street,city,postal_code,country", email: "payer@example.test", customer: "A Person"},
		{name: "unusable country", fields: "country", email: "payer@example.test", customer: "A Person",
			address: []byte(`{"street":"Main 1","city":"Amsterdam","postal_code":"1000AA","country":"Nowhere"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			expectCollectionProfile(mock, "tenant-1", "EUR")
			mock.ExpectQuery("-- name: GetTenantBillingDetails").WithArgs("tenant-1").WillReturnRows(sqlmock.NewRows([]string{
				"billing_email", "billing_name", "billing_company", "tax_id", "billing_address", "updated_at", "presentment_currency", "customer_type", "tax_review_required",
			}).AddRow(tc.email, tc.customer, nil, nil, tc.address, time.Now(), "EUR", "", false))

			_, err = (&PurserServer{db: db}).CreateCardTopup(t.Context(), &purserpb.CreateCardTopupRequest{
				TenantId: "tenant-1", AmountCents: 600, Provider: "stripe",
				SuccessUrl: "https://app.example.test/ok", CancelUrl: "https://app.example.test/no",
			})
			st, _ := status.FromError(err)
			if st.Code() != codes.FailedPrecondition || len(st.Details()) != 1 {
				t.Fatalf("refusal = %v with details %v, want FailedPrecondition with one detail", err, st.Details())
			}
			info, ok := st.Details()[0].(*errdetails.ErrorInfo)
			if !ok || info.GetReason() != "BILLING_PROFILE_REQUIRED" || info.GetDomain() != "billing.frameworks.network" ||
				info.GetMetadata()["required_fields"] != tc.fields || info.GetMetadata()["public_message"] == "" {
				t.Fatalf("refusal detail = %v, want BILLING_PROFILE_REQUIRED for %s", st.Details()[0], tc.fields)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
