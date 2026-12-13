package verification

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/DATA-DOG/go-sqlmock"
)

const tenant = "00000000-0000-4000-8000-0000000000aa"

func lockRow(status string, hold bool) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"status", "operator_hold", "card_fingerprint"}).AddRow(status, hold, "")
}

func newService(t *testing.T) (*Service, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return New(db), mock
}

// A card saved through Stripe card verification verifies an unverified
// tenant, records the card, audits it and queues a media authority refresh.
func TestVerifyByCardVerifiesTenant(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WithArgs(tenant).WillReturnRows(lockRow("unverified", false))
	mock.ExpectQuery(`SELECT EXISTS`).WithArgs(sql.NullString{String: "fp_1", Valid: true}, tenant).
		WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(false))
	mock.ExpectExec(`UPDATE purser.tenant_verifications\s+SET status = 'verified', method = 'card'`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WithArgs(tenant, "verified", MethodCard, ActorTenant, "", "card verification", "fp_1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`enqueue_media_authority_refresh`).WithArgs(tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	outcome, err := svc.VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_1", Brand: "visa", Last4: "4242", SetupIntentID: "seti_1"})
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Verified || !outcome.Changed || outcome.Refusal != "" {
		t.Fatalf("outcome = %+v, want a verified change", outcome)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A card that already verifies another free account does not verify a second
// one; the refusal is recorded for the verification page and audited.
func TestVerifyByCardRefusesDuplicateFingerprint(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WithArgs(tenant).WillReturnRows(lockRow("unverified", false))
	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(true))
	mock.ExpectExec(`SET last_refusal`).WithArgs(sql.NullString{String: RefusalDuplicateCard, Valid: true}, tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WithArgs(tenant, "refused", MethodCard, ActorTenant, "", RefusalDuplicateCard, "fp_dup").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	outcome, err := svc.VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_dup"})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Verified || outcome.Refusal != RefusalDuplicateCard {
		t.Fatalf("outcome = %+v, want a duplicate-card refusal", outcome)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An operator hold outranks a card.
func TestVerifyByCardRespectsOperatorHold(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WillReturnRows(lockRow("unverified", true))
	mock.ExpectExec(`SET last_refusal`).WithArgs(sql.NullString{String: RefusalOperatorHold, Valid: true}, tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	outcome, err := svc.VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_1"})
	if err != nil || outcome.Verified || outcome.Refusal != RefusalOperatorHold {
		t.Fatalf("outcome = %+v, %v; want an operator-hold refusal", outcome, err)
	}
}

// An extra checker, such as an operator card blocklist, refuses after the
// duplicate rule passes.
func TestVerifyByCardAppliesExtraCheckers(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	svc := New(db, blocklist{"fp_bad": "blocked_card"})
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WillReturnRows(lockRow("unverified", false))
	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(false))
	mock.ExpectExec(`SET last_refusal`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	outcome, err := svc.VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_bad"})
	if err != nil || outcome.Refusal != "blocked_card" {
		t.Fatalf("outcome = %+v, %v; want the blocklist refusal", outcome, err)
	}
}

type blocklist map[string]string

func (b blocklist) CardRefusal(_ context.Context, _ purserdb.DBTX, _, fingerprint string) (string, error) {
	return b[fingerprint], nil
}

// An operator verify is audited with its actor and reason and refreshes the
// tenant's media authority.
func TestSetByOperatorVerifiesWithAudit(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WillReturnRows(lockRow("unverified", false))
	mock.ExpectExec(`UPDATE purser.tenant_verifications`).WithArgs(true, tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WithArgs(tenant, "verified", MethodOperator, ActorOperator, "operator-1", "known customer", "").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`enqueue_media_authority_refresh`).WithArgs(tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	outcome, err := svc.SetByOperator(context.Background(), tenant, true, "operator-1", "known customer")
	if err != nil || !outcome.Verified || !outcome.Changed {
		t.Fatalf("outcome = %+v, %v", outcome, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetByOperatorRequiresReason(t *testing.T) {
	svc, _ := newService(t)
	if _, err := svc.SetByOperator(context.Background(), tenant, false, "operator-1", "  "); err == nil {
		t.Fatal("an operator change without a reason was accepted")
	}
}

// A tenant without a verification row is unverified.
func TestGetWithoutRowIsUnverified(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectQuery(`FROM purser.tenant_verifications`).WithArgs(tenant).WillReturnError(sql.ErrNoRows)
	state, err := svc.Get(context.Background(), tenant, false)
	if err != nil || state.Verified {
		t.Fatalf("state = %+v, %v; want unverified", state, err)
	}
}
