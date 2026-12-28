package verification

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/DATA-DOG/go-sqlmock"
)

const tenant = "00000000-0000-4000-8000-0000000000aa"

func lockRow(status string, hold bool) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"status", "operator_hold", "card_fingerprint"}).AddRow(status, hold, "")
}

func expectCardLock(mock sqlmock.Sqlmock) {
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
}

func newService(t *testing.T) (*Service, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return New(db, cardBlocklist{}), mock
}

// A card saved through Stripe card verification verifies an unverified
// tenant, records the card, audits it and queues a media authority refresh.
func TestVerifyByCardVerifiesTenant(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WithArgs(tenant).WillReturnRows(lockRow("unverified", false))
	expectCardLock(mock)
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
	expectCardLock(mock)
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

// Two tenants verifying the same card at once cannot both pass the
// duplicate-card check: the card's claim is locked across tenants before the
// check, so the second attempt reads the first's committed claim.
func TestVerifyByCardLocksCardFingerprintBeforeDuplicateCheck(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WithArgs(tenant).WillReturnRows(lockRow("unverified", false))
	mock.ExpectExec(`pg_advisory_xact_lock\(hashtextextended\('purser-card-fingerprint:'`).WithArgs("fp_1").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT EXISTS`).WithArgs(sql.NullString{String: "fp_1", Valid: true}, tenant).
		WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(true))
	mock.ExpectExec(`SET last_refusal`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	outcome, err := svc.VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_1"})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Verified || outcome.Refusal != RefusalDuplicateCard {
		t.Fatalf("outcome = %+v, want the duplicate-card refusal", outcome)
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
	svc := New(db, cardBlocklist{}, blocklist{"fp_bad": "risky_card"})
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WillReturnRows(lockRow("unverified", false))
	expectCardLock(mock)
	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(false))
	mock.ExpectExec(`SET last_refusal`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	outcome, err := svc.VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_bad"})
	if err != nil || outcome.Refusal != "risky_card" {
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

// A tenant without a verification row and without payment evidence is
// unverified.
func TestGetWithoutRowOrEvidenceIsUnverified(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectQuery(`FROM purser.tenant_verifications`).WithArgs(tenant).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT purser\.tenant_verification_evidence\(`).WithArgs(tenant).
		WillReturnRows(sqlmock.NewRows([]string{"method"}).AddRow(""))
	state, err := svc.Get(context.Background(), tenant, false)
	if err != nil || state.Verified {
		t.Fatalf("state = %+v, %v; want unverified", state, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A paying tenant whose verification row the classification has not written
// yet reads verified by its payment evidence.
func TestGetWithoutRowReadsPaymentEvidence(t *testing.T) {
	for _, method := range []string{MethodPayment, MethodPaidTier} {
		svc, mock := newService(t)
		mock.ExpectQuery(`FROM purser.tenant_verifications`).WithArgs(tenant).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`SELECT purser\.tenant_verification_evidence\(`).WithArgs(tenant).
			WillReturnRows(sqlmock.NewRows([]string{"method"}).AddRow(method))
		state, err := svc.Get(context.Background(), tenant, false)
		if err != nil || !state.Verified || state.Method != method {
			t.Fatalf("state = %+v, %v; want verified by %s", state, err, method)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

// An explicit unverified row wins over payment evidence: an operator unverify
// holds a paying tenant unverified, and the evidence is not consulted.
func TestGetExplicitUnverifiedRowWinsOverEvidence(t *testing.T) {
	svc, mock := newService(t)
	mock.ExpectQuery(`FROM purser.tenant_verifications`).WithArgs(tenant).WillReturnRows(sqlmock.NewRows([]string{
		"tenant_id", "status", "method", "verified_at", "card_brand", "card_last4", "operator_hold", "last_refusal", "last_refusal_at", "updated_at",
	}).AddRow(tenant, "unverified", MethodOperator, nil, "", "", true, "", nil, time.Now()))
	state, err := svc.Get(context.Background(), tenant, false)
	if err != nil || state.Verified || !state.OperatorHold {
		t.Fatalf("state = %+v, %v; want held unverified", state, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// cardBlocklist answers Commodore's platform blocklist for card fingerprints.
type cardBlocklist struct {
	blocked map[string]bool
	err     error
	asked   []string
}

func (b cardBlocklist) IsBlocked(_ context.Context, entryType, value string) (bool, string, error) {
	if entryType != "card_fingerprint" {
		return false, "", errors.New("unexpected blocklist type " + entryType)
	}
	return b.blocked[value], "entry-1", b.err
}

// A blocklisted card does not verify the tenant. The tenant sees the generic
// card_unavailable refusal; only the operator audit names the blocklist.
func TestVerifyByCardRefusesBlocklistedCardWithGenericRefusal(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	svc := New(db, cardBlocklist{blocked: map[string]bool{"fp_blocked": true}})
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WithArgs(tenant).WillReturnRows(lockRow("unverified", false))
	expectCardLock(mock)
	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(false))
	mock.ExpectExec(`SET last_refusal`).WithArgs(sql.NullString{String: RefusalCardUnavailable, Valid: true}, tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WithArgs(tenant, "refused", MethodCard, ActorTenant, "", RefusalBlockedCard, "fp_blocked").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	outcome, err := svc.VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_blocked"})
	if err != nil || outcome.Verified || outcome.Refusal != RefusalBlockedCard {
		t.Fatalf("outcome = %+v, %v; want a blocklist refusal", outcome, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type probingBlocklist struct {
	db            *sql.DB
	asked, inside int
}

func (p *probingBlocklist) IsBlocked(context.Context, string, string) (bool, string, error) {
	p.asked++
	if p.db.Stats().InUse > 0 {
		p.inside++
	}
	return true, "entry-1", nil
}

// The blocklist is another service's: the tenant and the card are not locked
// while it answers.
func TestVerifyByCardAsksTheBlocklistBeforeItsTransaction(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WillReturnRows(lockRow("unverified", false))
	expectCardLock(mock)
	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(false))
	mock.ExpectExec(`SET last_refusal`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO purser.tenant_verification_events`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	list := &probingBlocklist{db: db}
	outcome, err := New(db, list).VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_1"})
	if err != nil || outcome.Refusal != RefusalBlockedCard {
		t.Fatalf("outcome = %+v, %v; want a blocklist refusal", outcome, err)
	}
	if list.asked != 1 || list.inside != 0 {
		t.Fatalf("the blocklist was asked %d times, %d of them inside the transaction", list.asked, list.inside)
	}
}

// When the blocklist cannot be asked, or no blocklist is configured, the card
// does not verify the tenant: the attempt fails and is retried.
func TestVerifyByCardFailsClosedWithoutBlocklistAnswer(t *testing.T) {
	for name, list := range map[string]Blocklist{
		"commodore unavailable": cardBlocklist{err: errors.New("commodore unavailable")},
		"no blocklist":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			mock.ExpectBegin()
			mock.ExpectQuery(`INSERT INTO purser.tenant_verifications`).WillReturnRows(lockRow("unverified", false))
			expectCardLock(mock)
			mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(false))
			mock.ExpectRollback()
			outcome, err := New(db, list).VerifyByCard(context.Background(), tenant, Card{Fingerprint: "fp_1"})
			if err == nil || outcome.Verified {
				t.Fatalf("outcome = %+v, %v; want a failed attempt", outcome, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
