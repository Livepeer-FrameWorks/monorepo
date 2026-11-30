//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// TestBaseFeeReplayForgetsTheRolledBackInvoice_RealPG fails the COMMIT that inserts a base-fee invoice with SQLSTATE
// 40001, raised by a deferred trigger. Another transaction, already queued on the subscription lock, commits before
// the replay, which then has nothing to insert. The rolled-back invoice must be neither reported nor charged.
func TestBaseFeeReplayForgetsTheRolledBackInvoice_RealPG(t *testing.T) {
	const commitGate = 731_905
	for _, tt := range []struct {
		name      string
		newBase   string
		competing func(context.Context, *tierChangeFixture, *JobManager, time.Time) error
		invoices  int
	}{
		{"another worker created the invoice", "200.00", chargeBaseFeeConcurrently, 1},
		{"the account closed", "200.00", func(ctx context.Context, f *tierChangeFixture, _ *JobManager, at time.Time) error {
			// The closure event's first statements, in its order.
			return database.WithRetryablePostgresTx(ctx, f.db, nil, func(tx *sql.Tx) error {
				q := purserdb.New(tx)
				if err := q.LockSubscriptionForPeriodClose(ctx, f.tenantID); err != nil {
					return err
				}
				return q.RecordTenantBillingClosure(ctx, purserdb.RecordTenantBillingClosureParams{TenantID: f.tenantID, ClosedAt: at, EventID: uuid.NewString()})
			})
		}, 0},
		{"another worker consumed the only credit of a free period", "0.00", chargeBaseFeeConcurrently, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newTierChangeFixture(t, "100.00", firstBaseFeePaid)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			exec(`UPDATE purser.tenant_subscriptions SET tier_id=$2, billing_period_start=$3, billing_period_end=$4 WHERE tenant_id=$1`,
				f.tenantID, insertTierChangeTier(t, f.db, tt.newBase), now, now.AddDate(0, 1, 0))
			f.stripe.route(http.MethodPost, "/v1/payment_intents", func(r recordedProviderRequest) (int, any) {
				invoice := strings.TrimSuffix(strings.TrimPrefix(r.idempotencyKey, "stripe-overage:"), ":1")
				var exists bool
				if err := f.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM purser.billing_invoices WHERE id::text=$1)`, invoice).Scan(&exists); err != nil || !exists {
					t.Errorf("charged %s, which is not a committed invoice (%v)", r.idempotencyKey, err)
				}
				return http.StatusOK, map[string]any{"id": "pi_" + uuid.NewString(), "object": "payment_intent", "status": "processing"}
			})
			exec(`CREATE SEQUENCE purser.base_fee_commits`)
			exec(`CREATE FUNCTION purser.fail_first_base_fee_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF nextval('purser.base_fee_commits') = 1 THEN
    PERFORM pg_advisory_xact_lock(731905);
    RAISE EXCEPTION 'injected serialization failure' USING ERRCODE = '40001';
  END IF;
  RETURN NULL;
END $$`)
			exec(`CREATE CONSTRAINT TRIGGER fail_first_base_fee_commit AFTER INSERT ON purser.billing_invoices
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION purser.fail_first_base_fee_commit()`)
			gate, err := f.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Close()
			if _, err = gate.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, commitGate); err != nil {
				t.Fatal(err)
			}
			waitForBlocked := func(want int, ended <-chan error) {
				t.Helper()
				for blocked := 0; blocked < want; {
					if err := gate.QueryRowContext(ctx, `SELECT count(DISTINCT pid) FROM pg_locks WHERE NOT granted`).Scan(&blocked); err != nil {
						t.Fatal(err)
					}
					select {
					case err := <-ended:
						t.Fatalf("ended before %d sessions waited: %v", want, err)
					case <-time.After(10 * time.Millisecond):
					}
				}
			}

			logger, logs := logtest.NewNullLogger()
			replayed := &JobManager{db: f.db, logger: logger, billing: f.service}
			done, competed := make(chan error, 1), make(chan error, 1)
			go func() { done <- replayed.chargeAdvanceBaseFee(ctx, f.tenantID, now) }()
			waitForBlocked(1, done)
			other := &JobManager{db: f.db, logger: logging.NewLogger(), billing: f.service}
			go func() { competed <- tt.competing(ctx, f, other, now) }()
			waitForBlocked(2, competed)
			if _, err = gate.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, commitGate); err != nil {
				t.Fatal(err)
			}
			if err = <-competed; err != nil {
				t.Fatalf("competing transaction: %v", err)
			}
			if err = <-done; err != nil {
				t.Errorf("replay with nothing to insert returned %v", err)
			}
			for _, entry := range logs.AllEntries() {
				if entry.Message == "Created advance base-fee invoice" {
					t.Errorf("reported invoice %v as created", entry.Data["invoice_id"])
				}
			}
			var invoices int
			var inserts int64
			if err = f.db.QueryRowContext(ctx, `SELECT count(*), (SELECT last_value FROM purser.base_fee_commits) FROM purser.billing_invoices WHERE tenant_id=$1 AND base_fee_period_start=$2`, f.tenantID, now).Scan(&invoices, &inserts); err != nil {
				t.Fatal(err)
			}
			if invoices != tt.invoices || inserts != int64(1+tt.invoices) {
				t.Errorf("%d invoices after %d insert commits, want %d after %d", invoices, inserts, tt.invoices, 1+tt.invoices)
			}
		})
	}
}

func chargeBaseFeeConcurrently(ctx context.Context, f *tierChangeFixture, other *JobManager, now time.Time) error {
	return other.chargeAdvanceBaseFee(ctx, f.tenantID, now)
}
