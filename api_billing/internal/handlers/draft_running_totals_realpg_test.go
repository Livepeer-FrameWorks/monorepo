//go:build schema_verify

package handlers

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/rating"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/google/uuid"
)

func sortedQuantities(byCluster map[string][]rating.DimensionedQuantity) map[string][]string {
	out := map[string][]string{}
	for cluster, quantities := range byCluster {
		for _, q := range quantities {
			dimensions, _ := json.Marshal(q.Dimensions)
			out[cluster] = append(out[cluster], fmt.Sprintf("%s|%s|%s|%s", q.Meter, q.Unit, dimensions, q.Quantity))
		}
		slices.SortFunc(out[cluster], cmp.Compare[string])
	}
	return out
}

// Over a whole period, with late reports, corrections, peaks, several clusters
// and dimensions, and usage of the phase before, the running totals are at
// every step what a full read of the phase gives, to the last digit.
func TestRunningUsageTotalsEqualTheFullReadOverAPeriod_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	tenant := uuid.NewString()
	random := rand.New(rand.NewPCG(7, 11)) //nolint:gosec // A fixed sequence, not a secret.
	chain := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	start := chain.AddDate(0, 0, 9)
	phase := usagePhase{start: start, end: chain.AddDate(0, 1, 0), chainFrom: chain}
	meters := []struct{ name, unit string }{
		{"egress_gb", "gibibyte"}, {"peak_bandwidth_mbps", "megabit_per_second"}, {"max_viewers", "count"},
		{"storage_gb_seconds_hot", "gibibyte_second"}, {"unique_users", "count"}, {"media_seconds", "second"},
	}
	dimensions := []string{`{}`, `{"codec": "h264"}`, `{"codec": "av1", "process": "livepeer"}`}
	insert := func(now time.Time, i int) {
		meter := meters[random.IntN(len(meters))]
		dimension := dimensions[random.IntN(len(dimensions))]
		value := fmt.Sprintf("%d.%06d", random.IntN(5000), random.IntN(1_000_000))
		// Most reports are minutes old, some reach Purser days late.
		reported := now.Add(-time.Duration(5+random.IntN(60)) * time.Minute)
		if random.IntN(6) == 0 {
			reported = now.Add(-time.Duration(random.IntN(12*24)) * time.Hour)
		}
		cluster := fmt.Sprintf("cluster-%d", random.IntN(3))
		var err error
		if random.IntN(8) == 0 {
			_, err = db.Exec(`INSERT INTO purser.usage_adjustments(tenant_id,cluster_id,usage_type,unit,dimensions,delta_value,period_start,period_end,source_system,source_id,created_at)
				VALUES($1,$2,$3,$4,$5::jsonb,$6::numeric,$7,$8,'test',$9,$10)`, tenant, cluster, meter.name, meter.unit, dimension, "-"+value, reported, reported.Add(5*time.Minute), fmt.Sprint(i), now)
		} else {
			_, err = db.Exec(`INSERT INTO purser.usage_records(tenant_id,cluster_id,usage_type,unit,dimensions,dimension_key,source_id,report_id,usage_value,period_start,period_end,granularity,value_kind,created_at)
				VALUES($1,$2,$3,$4,$5::text::jsonb,encode(digest($5::text,'sha256'),'hex'),$6,$6,$7::numeric,$8,$9,'minute_5',$10,($11::timestamptz)::timestamp)`,
				tenant, cluster, meter.name, meter.unit, dimension, fmt.Sprint(i), value, reported, reported.Add(5*time.Minute),
				[]string{"delta", "delta", "delta", "delta", "ignored"}[random.IntN(5)], now)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	steps, i := 0, 0
	for now := chain.Add(time.Hour); now.Before(phase.end.Add(6 * time.Hour)); now = now.Add(time.Duration(20+random.IntN(400)) * time.Minute) {
		for range 1 + random.IntN(3) {
			insert(now, i)
			i++
		}
		if now.Before(start) {
			continue
		}
		steps++
		wantUsage, wantQuantities, err := collectPhaseUsage(ctx, db, tenant, phase)
		if err != nil {
			t.Fatal(err)
		}
		gotUsage, gotQuantities, err := collectRunningPhaseUsage(ctx, db, tenant, phase, now)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotUsage, wantUsage) {
			t.Fatalf("at %s running totals = %v, full read = %v", now, gotUsage, wantUsage)
		}
		if got, want := sortedQuantities(gotQuantities), sortedQuantities(wantQuantities); !reflect.DeepEqual(got, want) {
			t.Fatalf("at %s running quantities = %v, full read = %v", now, got, want)
		}
	}
	var counted time.Time
	if err := db.QueryRow(`SELECT counted_before FROM purser.usage_running_totals WHERE tenant_id=$1`, tenant).Scan(&counted); err != nil {
		t.Fatal(err)
	}
	if steps < 100 || counted.Before(phase.end) {
		t.Fatalf("compared %d steps, counted before %s; want a whole period", steps, counted)
	}

	// The phase that follows starts its own totals.
	next := usagePhase{start: phase.end, end: phase.end.AddDate(0, 1, 0), chainFrom: phase.end}
	insert(phase.end.Add(8*time.Hour), i)
	want, _, err := collectPhaseUsage(ctx, db, tenant, next)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, nextErr := collectRunningPhaseUsage(ctx, db, tenant, next, phase.end.Add(8*time.Hour)); nextErr != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("the next phase's totals = %v %v, want %v", got, nextErr, want)
	}
}

// draftUsage is the read of a phase's usage for its draft.
func draftUsage(ctx context.Context, db purserdb.DBTX, tenant string, phase usagePhase) error {
	_, _, err := collectRunningPhaseUsage(ctx, db, tenant, phase, time.Now())
	return err
}

// A draft late in the period reads recent usage, not the period's.
func TestDraftReadsOnlyRecentUsage_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Hour).Add(-20 * 24 * time.Hour)
	phase := usagePhase{start: start, end: billing.NextMonthlyAnniversary(start), chainFrom: start}
	tenant := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO purser.usage_records(tenant_id,cluster_id,usage_type,unit,dimension_key,source_id,report_id,usage_value,period_start,period_end,granularity,value_kind,created_at)
		SELECT $1,'cluster-1','egress_gb','gibibyte',repeat('0',64),'test',n::text,1,$2::timestamptz+n*INTERVAL '5 minutes',$2::timestamptz+(n+1)*INTERVAL '5 minutes','minute_5','delta',
		       ($2::timestamptz+(n+2)*INTERVAL '5 minutes')::timestamp FROM generate_series(0,5750) n`, tenant, start); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ANALYZE purser.usage_records`); err != nil {
		t.Fatal(err)
	}
	if err := draftUsage(ctx, db, tenant, phase); err != nil {
		t.Fatal(err)
	}
	// The counters may still hold the first read of the same connection.
	count := func(tx *sql.Tx) (rows int64, err error) {
		err = tx.QueryRow(`SELECT COALESCE(seq_tup_read,0)+COALESCE(idx_tup_fetch,0) FROM pg_stat_xact_user_tables WHERE schemaname='purser' AND relname='usage_records'`).Scan(&rows)
		return rows, err
	}
	var read int64
	if err := withTx(ctx, db, func(tx *sql.Tx) error {
		before, err := count(tx)
		if err != nil {
			return err
		}
		if err = draftUsage(ctx, tx, tenant, phase); err != nil {
			return err
		}
		after, err := count(tx)
		read = after - before
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if read == 0 || read > 100 {
		t.Fatalf("a draft 20 days into the period read %d usage records of 5751", read)
	}
}

// A top-up in progress holds the balance row. Drafts are written meanwhile
// and take no invoice number once the draft exists.
func TestPostpaidDraftNeverWaitsForTheBalance_RealPG(t *testing.T) {
	appconfigtest.Set(t, "WAIVE_USAGE_CHARGES", "false")
	db := startPurserUsageRealPG(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Hour).Add(-10 * 24 * time.Hour)
	tenant := newPhaseTenant(t, db, "postpaid", start, billing.NextMonthlyAnniversary(start), 5000)
	tenant.receive(t, egressReport(tenant.id, strings.Repeat("a", 64), start.Add(time.Hour), 100))
	draft := func() (number, amount string) {
		if err := db.QueryRow(`SELECT invoice_number, amount::text FROM purser.billing_invoices WHERE tenant_id=$1 AND status='draft'`, tenant.id).Scan(&number, &amount); err != nil {
			t.Fatal(err)
		}
		return number, amount
	}
	lastNumber := func() (n int64) {
		if err := db.QueryRow(`SELECT last_value FROM purser.billing_invoice_number_seq`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	firstNumber, firstAmount := draft()
	before := lastNumber()

	topUp, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer topUp.Rollback() //nolint:errcheck // Ends the held top-up.
	if _, err = topUp.Exec(`UPDATE purser.prepaid_balances SET balance_cents=balance_cents+100 WHERE tenant_id=$1`, tenant.id); err != nil {
		t.Fatal(err)
	}
	report := egressReport(tenant.id, strings.Repeat("b", 64), start.Add(2*time.Hour), 100)
	if _, _, err = tenant.jobs.receiveUsageSummary(ctx, report, "kafka-test"); err != nil {
		t.Fatal(err)
	}
	draftCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err = tenant.jobs.updateInvoiceDraft(draftCtx, tenant.id); err != nil {
		t.Fatalf("the draft waited for a top-up: %v", err)
	}
	if err = topUp.Commit(); err != nil {
		t.Fatal(err)
	}
	number, amount := draft()
	if number != firstNumber || amount == firstAmount {
		t.Fatalf("draft = %s at %s, want %s with the second report (first %s)", number, amount, firstNumber, firstAmount)
	}
	if used := lastNumber() - before; used != 0 {
		t.Fatalf("updating a draft took %d invoice numbers", used)
	}
	if got := tenant.balance(t); got != 5100 {
		t.Fatalf("balance = %d, want the top-up alone (5100)", got)
	}
}
