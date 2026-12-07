//go:build schema_verify

package handlers

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"frameworks/api_billing/internal/database/purserdb"
	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// v0317AutomaticTopup holds the statements a v0.3.17 Purser sends, verbatim apart from
// placeholders, so the fence is tested against what an old replica runs during a rollout.
var v0317AutomaticTopup = struct {
	insertAttempt, submitAttempt, enable, disable, pause, cancelAttempt string
}{
	insertAttempt: `INSERT INTO purser.automatic_topup_attempts(id,tenant_id,settings_revision,topup_id,gross_amount_minor,currency,budget_month,customer_id,payment_method_id,profile_snapshot,consent_snapshot)
VALUES($1::text::uuid,$2::text::uuid,$3::text::uuid,$4::text::uuid,1210,'EUR',date_trunc('month',NOW() AT TIME ZONE 'UTC')::date,'cus_fence','pm_fence','{}'::jsonb,'{}'::jsonb)`,
	submitAttempt: `UPDATE purser.automatic_topup_attempts SET status='submitted',provider_payment_id=NULLIF('',''),updated_at=NOW()
WHERE tenant_id=$1::text::uuid AND id=$2::text::uuid AND status NOT IN ('settled','failed','cancelled')`,
	enable: `INSERT INTO purser.automatic_topup_settings(tenant_id,enabled,threshold_eur_cents,net_amount_minor,currency,monthly_gross_limit_minor,consent_version,consent_actor,revision,stripe_customer_id,stripe_payment_method_id,profile_snapshot)
VALUES($1::text::uuid,true,0,1000,'EUR',1210,'prepaid_auto_topup_v1','owner',$2::text::uuid,'cus_fence','pm_fence','{}'::jsonb)
ON CONFLICT(tenant_id) DO UPDATE SET enabled=true,threshold_eur_cents=EXCLUDED.threshold_eur_cents,net_amount_minor=EXCLUDED.net_amount_minor,currency=EXCLUDED.currency,monthly_gross_limit_minor=EXCLUDED.monthly_gross_limit_minor,consent_version=EXCLUDED.consent_version,consent_actor=EXCLUDED.consent_actor,consent_at=NOW(),revision=EXCLUDED.revision,stripe_customer_id=EXCLUDED.stripe_customer_id,stripe_payment_method_id=EXCLUDED.stripe_payment_method_id,profile_snapshot=EXCLUDED.profile_snapshot,paused_reason=NULL,updated_at=NOW()`,
	disable:       `UPDATE purser.automatic_topup_settings SET enabled=false,revision=gen_random_uuid(),consent_actor=$2,updated_at=NOW() WHERE tenant_id=$1::text::uuid`,
	pause:         `UPDATE purser.automatic_topup_settings SET paused_reason='paused by test',last_attempt_at=NOW(),updated_at=NOW() WHERE tenant_id=$1::text::uuid`,
	cancelAttempt: `UPDATE purser.automatic_topup_attempts SET status='cancelled',provider_payment_id=NULLIF('',''),updated_at=NOW() WHERE tenant_id=$1::text::uuid AND id=$2::text::uuid AND status NOT IN ('settled','failed','cancelled')`,
}

// fencedTopupTx runs fn in a transaction that carries the writer marker current Purser code sets.
func fencedTopupTx(t *testing.T, db *sql.DB, fn func(tx *sql.Tx)) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := purserdb.New(tx).MarkAutomaticTopupWriter(t.Context()); err != nil {
		t.Fatal(err)
	}
	fn(tx)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func insertFenceTestTopup(t *testing.T, db *sql.DB, tenant string) string {
	t.Helper()
	topup := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO purser.pending_topups(id,tenant_id,provider,amount_cents,currency,status,expires_at,original_amount_cents,original_currency,eur_amount_cents,fx_units_per_eur,fx_source,fx_reference_date)VALUES($1,$2,'stripe',1210,'EUR','pending',NOW()+INTERVAL '1 day',1210,'EUR',1210,1,'identity',CURRENT_DATE)`, topup, tenant); err != nil {
		t.Fatal(err)
	}
	return topup
}

// seedFencedAttempt writes enabled settings and one attempt in status through the fenced path.
func seedFencedAttempt(t *testing.T, db *sql.DB, tenant, status, providerPaymentID string) (attempt, topup string) {
	t.Helper()
	attempt, topup, revision := uuid.NewString(), insertFenceTestTopup(t, db, tenant), uuid.NewString()
	fencedTopupTx(t, db, func(tx *sql.Tx) {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{v0317AutomaticTopup.enable, []any{tenant, revision}},
			{v0317AutomaticTopup.insertAttempt, []any{attempt, tenant, revision, topup}},
			{`UPDATE purser.automatic_topup_attempts SET status=$3,provider_payment_id=NULLIF($4,'') WHERE tenant_id=$1::uuid AND id=$2::uuid`, []any{tenant, attempt, status, providerPaymentID}},
		} {
			if _, err := tx.Exec(stmt.query, stmt.args...); err != nil {
				t.Fatalf("seeding a %s attempt: %v", status, err)
			}
		}
	})
	return attempt, topup
}

func attemptStatus(t *testing.T, db *sql.DB, tenant, attempt string) string {
	t.Helper()
	var status string
	if err := db.QueryRow(`SELECT status FROM purser.automatic_topup_attempts WHERE tenant_id=$1 AND id=$2`, tenant, attempt).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestOldPurserStatementsAreRefusedByTopupFence_RealPG(t *testing.T) {
	runOldPurserStatementsAreRefusedByTopupFence(t)
}

func TestOldPurserStatementsAreRefusedByTopupFence_RealYugabyte(t *testing.T) {
	runOldPurserStatementsAreRefusedByTopupFence(t)
}

func runOldPurserStatementsAreRefusedByTopupFence(t *testing.T) {
	db := startProviderReservationDatabase(t)
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "automatic top-up fence") {
			t.Fatalf("an old Purser's %s was not refused by the fence: %v", what, err)
		}
	}

	fresh := uuid.NewString()
	_, err := db.Exec(v0317AutomaticTopup.enable, fresh, uuid.NewString())
	refused("first enable", err)

	disabled := uuid.NewString()
	reservedAttempt, _ := seedFencedAttempt(t, db, disabled, "reserved", "")
	if _, err := db.Exec(v0317AutomaticTopup.disable, disabled, "owner"); err != nil {
		t.Fatalf("an old Purser's disable must keep working: %v", err)
	}
	_, err = db.Exec(v0317AutomaticTopup.enable, disabled, uuid.NewString())
	refused("re-enable after a disable", err)
	_, err = db.Exec(v0317AutomaticTopup.submitAttempt, disabled, reservedAttempt)
	refused("reserved to submitted", err)
	if _, err := db.Exec(v0317AutomaticTopup.cancelAttempt, disabled, reservedAttempt); err != nil {
		t.Fatalf("an old Purser must still cancel a reserved attempt: %v", err)
	}
	_, err = db.Exec(v0317AutomaticTopup.insertAttempt, uuid.NewString(), disabled, uuid.NewString(), insertFenceTestTopup(t, db, disabled))
	refused("new attempt", err)

	enabled := uuid.NewString()
	seedFencedAttempt(t, db, enabled, "settled", "pi_fence_settled")
	_, err = db.Exec(v0317AutomaticTopup.enable, enabled, uuid.NewString())
	refused("re-consent with a new revision", err)
	if _, err := db.Exec(v0317AutomaticTopup.pause, enabled); err != nil {
		t.Fatalf("an old Purser must still pause: %v", err)
	}

	fencedTopupTx(t, db, func(tx *sql.Tx) {
		if _, err := tx.Exec(v0317AutomaticTopup.enable, fresh, uuid.NewString()); err != nil {
			t.Fatalf("the marked writer was refused: %v", err)
		}
	})
	_, err = db.Exec(`UPDATE purser.automatic_topup_settings SET last_attempt_at=NOW() WHERE tenant_id=$1`, fresh)
	if err != nil {
		t.Fatalf("an unmarked write that enables nothing was refused: %v", err)
	}
}

func TestDisableClosesSubmittedAttemptWithoutPayment_RealPG(t *testing.T) {
	db := startProviderReservationDatabase(t)
	svc := &Service{db: db, logger: logging.NewLogger()}

	submittedTenant := uuid.NewString()
	submitted, submittedTopup := seedFencedAttempt(t, db, submittedTenant, "submitted", "")
	if err := svc.DisableAutomaticTopup(t.Context(), submittedTenant, "owner"); err != nil {
		t.Fatal(err)
	}
	if got := attemptStatus(t, db, submittedTenant, submitted); got != "needs_review" {
		t.Fatalf("a submitted attempt without a payment is %q after disable, want needs_review", got)
	}
	var topupStatus string
	if err := db.QueryRow(`SELECT status FROM purser.pending_topups WHERE tenant_id=$1 AND id=$2`, submittedTenant, submittedTopup).Scan(&topupStatus); err != nil {
		t.Fatal(err)
	}
	if topupStatus != "pending" {
		t.Fatalf("the held attempt's top-up is %q, want pending so a late capture still credits", topupStatus)
	}

	reservedTenant := uuid.NewString()
	reserved, reservedTopup := seedFencedAttempt(t, db, reservedTenant, "reserved", "")
	if err := svc.DisableAutomaticTopup(t.Context(), reservedTenant, "owner"); err != nil {
		t.Fatal(err)
	}
	if got := attemptStatus(t, db, reservedTenant, reserved); got != "cancelled" {
		t.Fatalf("a reserved attempt is %q after disable, want cancelled", got)
	}
	if err := db.QueryRow(`SELECT status FROM purser.pending_topups WHERE tenant_id=$1 AND id=$2`, reservedTenant, reservedTopup).Scan(&topupStatus); err != nil {
		t.Fatal(err)
	}
	if topupStatus != "failed" {
		t.Fatalf("the cancelled attempt's top-up is %q, want failed", topupStatus)
	}

	paidTenant := uuid.NewString()
	paid, _ := seedFencedAttempt(t, db, paidTenant, "submitted", "pi_fence_paid")
	if err := svc.DisableAutomaticTopup(t.Context(), paidTenant, "owner"); err != nil {
		t.Fatal(err)
	}
	if got := attemptStatus(t, db, paidTenant, paid); got != "submitted" {
		t.Fatalf("a submitted attempt with a provider payment is %q after disable, want submitted so it settles", got)
	}
}

func TestAutomaticTopupFencePrecheckListsInFlightAttempts_RealPG(t *testing.T) {
	db := startProviderReservationDatabase(t)
	raw, err := dbsql.Content.ReadFile("prechecks/purser/v0.3.18/expand/001_automatic_topup_fence.sql")
	if err != nil {
		t.Fatal(err)
	}
	listed := func(tenant string) []string {
		t.Helper()
		rows, err := db.Query(`SELECT row_to_json(p)::text FROM (` + strings.TrimSuffix(strings.TrimSpace(string(raw)), ";") + `) p`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			var fields struct {
				TenantID string `json:"tenant_id"`
				Status   string `json:"status"`
			}
			if err := json.Unmarshal([]byte(row), &fields); err != nil {
				t.Fatal(err)
			}
			if fields.TenantID == tenant {
				out = append(out, fields.Status)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	for _, tc := range []struct {
		status, payment string
		listed          bool
	}{
		{"reserved", "", true},
		{"submitted", "", true},
		{"submitted", "pi_precheck", false},
		{"needs_review", "", false},
		{"settled", "pi_precheck_settled", false},
	} {
		tenant := uuid.NewString()
		seedFencedAttempt(t, db, tenant, tc.status, tc.payment)
		got := listed(tenant)
		if tc.listed && (len(got) != 1 || got[0] != tc.status) {
			t.Fatalf("precheck listed %v for a %s attempt with payment %q, want it listed", got, tc.status, tc.payment)
		}
		if !tc.listed && len(got) != 0 {
			t.Fatalf("precheck listed %v for a %s attempt with payment %q, want nothing", got, tc.status, tc.payment)
		}
	}
}
