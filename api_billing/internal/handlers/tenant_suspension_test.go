package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"
)

// The suspended tenant's settings are never read, so no charge is reserved.
// The attempt time moves, so the tenant does not keep one of the tick's slots.
func TestAutomaticTopupStartsNoChargeForSuspendedTenant(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const tenant = "5b0a8d4e-1f6c-4a3e-9d7b-2c8e1f0a9b3d"
	mock.ExpectExec("TouchAutomaticTopup").WithArgs(tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	svc := &Service{db: db, logger: logrus.New()}
	svc.SetTenantStates(new(tenantstatetest.Reader).Suspend(tenant).Guard())
	if err := svc.reserveAutomaticTopup(context.Background(), tenant); err != nil {
		t.Fatalf("reserve = %v, want the suspended tenant passed over", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticTopupStartsNoChargeWhenTenantStateIsUnreadable(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &Service{db: db, logger: logrus.New()}
	svc.SetTenantStates(new(tenantstatetest.Reader).Fail(errors.New("down")).Guard())
	if err := svc.reserveAutomaticTopup(context.Background(), "tenant-1"); status.Code(err) != codes.Unavailable {
		t.Fatalf("reserve = %v, want Unavailable", err)
	}
}

func x402SuspensionPayload() *X402PaymentPayload {
	return &X402PaymentPayload{X402Version: 1, Scheme: "exact", Network: "base", Payload: &X402ExactPayload{
		Signature: "0xsig",
		Authorization: &X402Authorization{
			From: "0x1111111111111111111111111111111111111111", To: "0x2222222222222222222222222222222222222222",
			Value: "5000000", ValidAfter: "1", ValidBefore: "9999999999",
			Nonce: "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		},
	}}
}

func TestX402StartsNoSettlementForSuspendedTenant(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT id::text AS id, network, tx_hash, tenant_id::text AS tenant_id").
		WillReturnRows(sqlmock.NewRows([]string{"id", "network", "tx_hash", "tenant_id", "amount_cents", "status", "auth_payload", "client_ip", "quote_id"}))
	handler := &X402Handler{db: db, logger: logrus.New()}
	handler.SetTenantStates(new(tenantstatetest.Reader).Suspend("tenant-1").Guard())
	result, err := handler.SettlePayment(context.Background(), "tenant-1", x402SuspensionPayload(), "127.0.0.1")
	if !grpcutil.IsAccountSuspended(err) {
		t.Fatalf("settle = %+v, %v; want ACCOUNT_SUSPENDED", result, err)
	}
}

// A payment submitted before the suspension is money that moved: its result
// stays readable and its credit stays recorded.
func TestX402ReportsEarlierSettlementOfSuspendedTenant(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT id::text AS id, network, tx_hash, tenant_id::text AS tenant_id").
		WillReturnRows(sqlmock.NewRows([]string{"id", "network", "tx_hash", "tenant_id", "amount_cents", "status", "auth_payload", "client_ip", "quote_id"}).
			AddRow("nonce-1", "base", "0xabc", "tenant-1", int64(2300), "confirmed", "", "127.0.0.1", ""))
	mock.ExpectQuery("SELECT EXISTS").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery("SELECT balance_cents FROM purser.prepaid_balances").
		WillReturnRows(sqlmock.NewRows([]string{"balance_cents"}).AddRow(int64(7300)))
	handler := &X402Handler{db: db, logger: logrus.New()}
	handler.SetTenantStates(new(tenantstatetest.Reader).Suspend("tenant-1").Guard())
	result, err := handler.SettlePayment(context.Background(), "tenant-1", x402SuspensionPayload(), "127.0.0.1")
	if err != nil || result == nil || !result.Success || result.CreditedCents != 2300 {
		t.Fatalf("settle = %+v, %v; want the recorded settlement", result, err)
	}
}
