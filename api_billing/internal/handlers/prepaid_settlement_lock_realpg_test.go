//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/database/purserdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// stallingQuartermaster holds the first ownership lookup until release is
// closed, and closes entered when it arrives.
type stallingQuartermaster struct {
	phaseQuartermaster
	first            chan struct{}
	entered, release chan struct{}
}

func newStallingQuartermaster() *stallingQuartermaster {
	q := &stallingQuartermaster{first: make(chan struct{}, 1), entered: make(chan struct{}), release: make(chan struct{})}
	q.first <- struct{}{}
	return q
}

func (q *stallingQuartermaster) GetCluster(ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error) {
	select {
	case <-q.first:
		close(q.entered)
		<-q.release
	default:
	}
	return q.phaseQuartermaster.GetCluster(ctx, clusterID)
}

// withQuartermaster is the tenant's jobs with their own Quartermaster.
func (p *phaseTenant) withQuartermaster(qm *stallingQuartermaster) *JobManager {
	svc := *p.svc
	svc.qmClient = qm
	return &JobManager{db: p.db, logger: p.jobs.logger, billing: &svc}
}

// topUp credits the balance the way a paid card or x402 top-up does.
func (p *phaseTenant) topUp(ctx context.Context, cents int64) error {
	return withTx(ctx, p.db, func(tx *sql.Tx) error {
		if _, err := purserdb.New(tx).AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{TenantID: p.id, Currency: billing.LedgerCurrency, AmountCents: cents}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO purser.balance_transactions (tenant_id, amount_cents, balance_after_cents, transaction_type, description)
			SELECT tenant_id, $2, balance_cents, 'topup', 'top-up' FROM purser.prepaid_balances WHERE tenant_id = $1`, p.id, cents)
		return err
	})
}

// assertLivePathsRun runs what a person waits for against the tenant's rows
// and fails when one waits.
func (p *phaseTenant) assertLivePathsRun(t *testing.T, work string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.topUp(ctx, 100); err != nil {
		t.Errorf("a top-up waited for %s: %v", work, err)
	}
	planCtx, cancelPlan := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelPlan()
	if err := withTx(planCtx, p.db, func(tx *sql.Tx) error {
		return purserdb.New(tx).LockSubscriptionForPeriodClose(planCtx, p.id)
	}); err != nil {
		t.Errorf("a plan change waited for %s: %v", work, err)
	}
}

// ledgerTotals is the sum of the tenant's ledger rows and of its settlements.
func (p *phaseTenant) ledgerTotals(t *testing.T) (ledgerCents, settledMicro int64) {
	t.Helper()
	if err := p.db.QueryRowContext(context.Background(), `
		SELECT (SELECT COALESCE(SUM(amount_cents), 0)::bigint FROM purser.balance_transactions WHERE tenant_id = $1),
		       (SELECT COALESCE(SUM(amount_micro), 0)::bigint FROM purser.prepaid_usage_settlements WHERE tenant_id = $1)`, p.id).
		Scan(&ledgerCents, &settledMicro); err != nil {
		t.Fatal(err)
	}
	return ledgerCents, settledMicro
}

// newPrepaidPeriod is a prepaid tenant ten days into its period.
func newPrepaidPeriod(t *testing.T, db *sql.DB, balanceCents int64) *phaseTenant {
	t.Helper()
	periodStart := time.Now().UTC().Truncate(time.Hour).Add(-10 * 24 * time.Hour)
	periodEnd := billing.NextMonthlyAnniversary(periodStart)
	return newPhaseTenant(t, db, "prepaid", periodStart, periodEnd, balanceCents)
}

// Settling usage and closing a prepaid phase look up cluster owners in
// Quartermaster. A top-up or plan change of the tenant runs meanwhile.
func TestUsageSettlementLeavesTopUpsAndPlanChangesFree_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	tenant := newPrepaidPeriod(t, db, 1000)
	report := egressReport(tenant.id, strings.Repeat("a", 64), tenant.periodStart.Add(2*time.Hour), 200)
	accepted, model, err := tenant.jobs.receiveUsageSummary(ctx, report, "kafka-test")
	if err != nil || model != "prepaid" {
		t.Fatalf("receive = %q %v", model, err)
	}
	qm := newStallingQuartermaster()
	jobs := tenant.withQuartermaster(qm)
	settled := make(chan error, 1)
	go func() { settled <- jobs.processPrepaidUsage(ctx, report, accepted) }()
	<-qm.entered
	tenant.assertLivePathsRun(t, "a usage settlement")
	close(qm.release)
	if err = <-settled; err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := tenant.balance(t); !t.Failed() && got != 1000+100-200 {
		t.Fatalf("balance = %d, want the top-up kept and the 200 GiB charged once (%d)", got, 1000+100-200)
	}
}

// What changes between rating a settlement and applying it: every order charges
// exactly what the period's usage costs at the price in force.
func TestUsageSettlementStaysExactAroundConcurrentChanges_RealPG(t *testing.T) { //nolint:funlen // One table of interleavings.
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	hour := func(tenant *phaseTenant, n int) time.Time {
		return tenant.periodStart.Add(time.Duration(n) * time.Hour)
	}
	for name, tc := range map[string]struct {
		during func(t *testing.T, tenant *phaseTenant)
		// want is the balance after 100 GiB before and 200 GiB in the settlement
		// that is interrupted, from 10.00 EUR at 0.01 EUR a GiB.
		want        int64
		settlements int
	}{
		"nothing": {during: func(*testing.T, *phaseTenant) {}, want: 1000 - 300, settlements: 2},
		"a top-up": {during: func(t *testing.T, tenant *phaseTenant) {
			if err := tenant.topUp(ctx, 5000); err != nil {
				t.Fatal(err)
			}
		}, want: 1000 + 5000 - 300, settlements: 2},
		"another report's settlement": {during: func(t *testing.T, tenant *phaseTenant) {
			tenant.receive(t, egressReport(tenant.id, strings.Repeat("c", 32)+tenant.id[:32], hour(tenant, 5), 50))
		}, want: 1000 - 350, settlements: 3},
		"another report that is not settled yet": {during: func(t *testing.T, tenant *phaseTenant) {
			late := egressReport(tenant.id, strings.Repeat("d", 32)+tenant.id[:32], hour(tenant, 6), 50)
			if _, _, err := tenant.jobs.receiveUsageSummary(ctx, late, "kafka-test"); err != nil {
				t.Fatal(err)
			}
		}, want: 1000 - 300, settlements: 2},
		"a price change": {during: func(t *testing.T, tenant *phaseTenant) {
			if _, err := db.ExecContext(ctx, `
				INSERT INTO purser.subscription_pricing_overrides (subscription_id, meter, unit_price)
				SELECT id, 'egress_gb', 0.02 FROM purser.tenant_subscriptions WHERE tenant_id = $1`, tenant.id); err != nil {
				t.Fatal(err)
			}
		}, want: 1000 - 600, settlements: 2},
		"a switch to postpaid": {during: func(t *testing.T, tenant *phaseTenant) {
			tenant.switchToPostpaid(t)
		}, want: 1000 - 300, settlements: 2},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := newPrepaidPeriod(t, db, 1000)
			tenant.receive(t, egressReport(tenant.id, strings.Repeat("a", 32)+tenant.id[:32], hour(tenant, 2), 100))
			report := egressReport(tenant.id, strings.Repeat("b", 32)+tenant.id[:32], hour(tenant, 3), 200)
			accepted, model, err := tenant.jobs.receiveUsageSummary(ctx, report, "kafka-test")
			if err != nil || model != "prepaid" {
				t.Fatalf("receive = %q %v", model, err)
			}
			qm := newStallingQuartermaster()
			settled := make(chan error, 1)
			go func() { settled <- tenant.withQuartermaster(qm).processPrepaidUsage(ctx, report, accepted) }()
			<-qm.entered
			tc.during(t, tenant)
			close(qm.release)
			if err = <-settled; err != nil {
				t.Fatalf("settle: %v", err)
			}
			// A redelivered report settles nothing more.
			if err = tenant.jobs.processPrepaidUsage(ctx, report, accepted); err != nil {
				t.Fatalf("settle again: %v", err)
			}
			var settlements int
			if err = db.QueryRowContext(ctx, `SELECT count(*) FROM purser.prepaid_usage_settlements WHERE tenant_id = $1`, tenant.id).Scan(&settlements); err != nil {
				t.Fatal(err)
			}
			balance := tenant.balance(t)
			ledger, _ := tenant.ledgerTotals(t)
			if balance != tc.want || settlements != tc.settlements || ledger != balance-1000 {
				t.Fatalf("balance = %d (ledger moved %d) with %d settlements; want %d with %d", balance, ledger, settlements, tc.want, tc.settlements)
			}
			if name == "another report that is not settled yet" {
				late := egressReport(tenant.id, strings.Repeat("d", 32)+tenant.id[:32], hour(tenant, 6), 50)
				tenant.receive(t, late)
				if balance = tenant.balance(t); balance != 1000-350 {
					t.Fatalf("balance = %d after the late report settled, want %d", balance, 1000-350)
				}
			}
		})
	}
}

// Many reports of one tenant settle at once, as from several consumers.
func TestParallelUsageSettlementsChargeThePeriodOnce_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	tenant := newPrepaidPeriod(t, db, 10_000)
	const reports = 6
	done := make(chan error, reports)
	for i := range reports {
		report := egressReport(tenant.id, fmt.Sprintf("%064d", i), tenant.periodStart.Add(time.Duration(i+1)*time.Hour), 33.333333)
		go func() {
			accepted, _, err := tenant.jobs.receiveUsageSummary(ctx, report, "kafka-test")
			for attempt := 0; err == nil && attempt < 20; attempt++ {
				// A report whose settlement gave up is delivered again.
				if err = tenant.jobs.processPrepaidUsage(ctx, report, accepted); err == nil {
					break
				}
				err = nil
			}
			done <- err
		}()
	}
	for range reports {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	// 6 x 33.333333 GiB at 0.01 EUR is 1.99999998 EUR, 2.000000 at micro precision.
	ledger, micro := tenant.ledgerTotals(t)
	if micro != 2_000_000 || ledger != -200 || tenant.balance(t) != 10_000-200 {
		t.Fatalf("settled %d micro, ledger %d, balance %d", micro, ledger, tenant.balance(t))
	}
	var settlements int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM purser.prepaid_usage_settlements WHERE tenant_id = $1`, tenant.id).Scan(&settlements); err != nil || settlements != reports {
		t.Fatalf("%d settlements (%v), want %d", settlements, err, reports)
	}
}

// unreachableQuartermaster answers nothing.
type unreachableQuartermaster struct{ phaseQuartermaster }

func (unreachableQuartermaster) GetCluster(context.Context, string) (*quartermasterpb.ClusterResponse, error) {
	return nil, errors.New("quartermaster is unreachable")
}

// A switch rates its closing statement before it takes the tenant's locks, and
// asks no other service while it holds them. What changed since is stated
// exactly, or the statement is refused and rated again.
func TestPrepaidPhaseCloseUsesOnlyWhatItRatedBefore_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		during  func(t *testing.T, tenant *phaseTenant)
		refused bool
		want    int64
	}{
		"nothing": {during: func(*testing.T, *phaseTenant) {}, want: 1000 - 300},
		// The boundary is the preparation's time: a later top-up stays on the
		// balance and belongs to the phase that follows.
		"a top-up": {during: func(t *testing.T, tenant *phaseTenant) {
			if err := tenant.topUp(ctx, 5000); err != nil {
				t.Fatal(err)
			}
		}, want: 1000 + 5000 - 300},
		// Received after the boundary, that report is the next phase's: the
		// statement returns what its settlement took.
		"a report received and settled": {during: func(t *testing.T, tenant *phaseTenant) {
			tenant.receive(t, egressReport(tenant.id, strings.Repeat("c", 32)+tenant.id[:32], tenant.periodStart.Add(5*time.Hour), 50))
		}, want: 1000 - 300},
		"the waiting report settled": {during: func(t *testing.T, tenant *phaseTenant) {
			report := egressReport(tenant.id, strings.Repeat("b", 32)+tenant.id[:32], tenant.periodStart.Add(3*time.Hour), 200)
			tenant.receive(t, report)
		}, want: 1000 - 300},
		"a price change": {during: func(t *testing.T, tenant *phaseTenant) {
			if _, err := db.ExecContext(ctx, `
				INSERT INTO purser.subscription_pricing_overrides (subscription_id, meter, unit_price)
				SELECT id, 'egress_gb', 0.02 FROM purser.tenant_subscriptions WHERE tenant_id = $1`, tenant.id); err != nil {
				t.Fatal(err)
			}
		}, refused: true, want: 1000 - 600},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := newPrepaidPeriod(t, db, 1000)
			tenant.receive(t, egressReport(tenant.id, strings.Repeat("a", 32)+tenant.id[:32], tenant.periodStart.Add(2*time.Hour), 100))
			unsettled := egressReport(tenant.id, strings.Repeat("b", 32)+tenant.id[:32], tenant.periodStart.Add(3*time.Hour), 200)
			if _, _, err := tenant.jobs.receiveUsageSummary(ctx, unsettled, "kafka-test"); err != nil {
				t.Fatal(err)
			}
			svc := *tenant.svc
			closing, err := PreparePrepaidPhaseClose(ctx, db, tenant.jobs.logger, &svc, tenant.id)
			if err != nil {
				t.Fatal(err)
			}
			tc.during(t, tenant)
			svc.qmClient = unreachableQuartermaster{}
			closed, err := tenant.commitSwitchToPostpaid(closing)
			if errors.Is(err, ErrPrepaidPhaseChanged) != tc.refused || !tc.refused && (err != nil || !closed) {
				t.Fatalf("close = %v %v; want refused %v", closed, err, tc.refused)
			}
			if tc.refused {
				tenant.switchToPostpaid(t)
			}
			balance := tenant.balance(t)
			ledger, micro := tenant.ledgerTotals(t)
			details := tenant.statementDetails(t, tenant.periodStart)
			if balance != tc.want || ledger != balance-1000 || details["topup_cents"] != float64(0) ||
				details["paid_from_balance_micro"] != float64(micro) || details["period_end_balance_cents"] == nil {
				t.Fatalf("balance %d, ledger %d, settled %d, statement %v; want balance %d", balance, ledger, micro, details, tc.want)
			}
		})
	}
}
