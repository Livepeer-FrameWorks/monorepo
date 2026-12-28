//go:build schema_verify

package handlers

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"

	"github.com/google/uuid"
)

// A usage read that overlaps the adoption of a stored record saves nothing: its
// totals may hold the record as it was.
func TestRunningTotalsReadBeforeAnAdoptionAreNotSaved_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := t.Context()
	queries := purserdb.New(db)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	window := purserdb.SaveUsageRunningTotalsParams{WindowStart: start, WindowEnd: start.AddDate(0, 1, 0), ChainFrom: start, CountedBefore: start.Add(time.Hour), Totals: []byte(`[]`)}
	for name, had := range map[string]bool{"first totals": false, "extended totals": true} {
		t.Run(name, func(t *testing.T) {
			save := window
			save.TenantID = uuid.NewString()
			read := purserdb.GetUsageRunningTotalsParams{TenantID: save.TenantID, WindowStart: save.WindowStart, WindowEnd: save.WindowEnd, ChainFrom: save.ChainFrom}
			if had {
				if err := queries.SaveUsageRunningTotals(ctx, save); err != nil {
					t.Fatal(err)
				}
				row, err := queries.GetUsageRunningTotals(ctx, read)
				if err != nil || !row.SameWindow {
					t.Fatalf("saved totals = %+v %v", row, err)
				}
				save.ReadVersion = sql.NullTime{Time: row.UpdatedAt, Valid: true}
			}
			if err := queries.DiscardUsageRunningTotals(ctx, save.TenantID); err != nil {
				t.Fatal(err)
			}
			if err := queries.SaveUsageRunningTotals(ctx, save); err != nil {
				t.Fatal(err)
			}
			row, err := queries.GetUsageRunningTotals(ctx, read)
			if err != nil || row.SameWindow {
				t.Fatalf("totals of before the adoption were saved: %+v %v", row, err)
			}
			save.ReadVersion = sql.NullTime{Time: row.UpdatedAt, Valid: true}
			if err = queries.SaveUsageRunningTotals(ctx, save); err != nil {
				t.Fatal(err)
			}
			if row, err = queries.GetUsageRunningTotals(ctx, read); err != nil || !row.SameWindow {
				t.Fatalf("totals counted after the adoption were not saved: %+v %v", row, err)
			}
		})
	}
}

// A report in the legacy envelope is stored in a fixed number of statements:
// its subscription row is locked. A repeated identity keeps its last record.
func TestLegacyReportIsWrittenAsASet_RealPG(t *testing.T) {
	db := startPurserUsageRealPG(t)
	ctx := t.Context()
	tenant, provider := uuid.NewString(), uuid.NewString()
	from := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `INSERT INTO purser.usage_records(tenant_id,cluster_id,usage_type,unit,dimensions,dimension_key,source_id,report_id,usage_value,usage_details,period_start,period_end,granularity,value_kind)
		VALUES($1,'cluster-1','egress_gb','unit','{}',repeat('0',64),'legacy',repeat('0',64),3,'{}',$2,$3,'minute_5','delta')`, tenant, from, from.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	empty := usageDimensionKey([]byte(`{}`))
	receipt := &usageReceipt{
		tenantID: tenant, clusterID: "cluster-1", reportID: "report", source: legacyKafkaSource, periodStart: from, periodEnd: from.Add(5 * time.Minute),
		records: purserdb.InsertCanonicalUsageRecordsParams{
			TenantID: tenant, ClusterID: "cluster-1", SourceID: "periscope-default", ReportID: "report", PeriodStart: from, PeriodEnd: from.Add(5 * time.Minute), Granularity: "minute_5", ValueKind: "delta",
			UsageTypes: []string{"egress_gb", "delivered_minutes", "api_requests"}, Units: []string{"gibibyte", "minute", "count"},
			Dimensions: []string{`{}`, `{}`, `{}`}, DimensionKeys: []string{empty, empty, empty}, UsageValues: []float64{3, 120, 7}, UsageDetails: []string{`{}`, `{}`, `{}`},
		},
		provider: purserdb.InsertProviderUsageRecordsParams{
			ProviderTenantIds: []string{provider, provider, provider}, ProviderClusterIds: []string{"s", "s", "s"},
			UsageTypes: []string{"storage_gb_seconds_hot", "storage_gb_seconds_cold", "storage_gb_seconds_hot"}, Units: []string{"gibibyte_second", "gibibyte_second", "gibibyte_second"},
			UsageValues: []float64{1, 2, 3}, Dimensions: []string{`{}`, `{}`, `{}`}, DimensionKeys: []string{empty, empty, empty}, UsageDetails: []string{`{}`, `{}`, `{}`},
		},
	}
	for range 2 {
		statements := &statementCounter{DBTX: db}
		if err := receipt.writeLegacyTx(ctx, purserdb.New(statements)); err != nil {
			t.Fatal(err)
		}
		if statements.n > 4 {
			t.Fatalf("a report of 3 records and 3 provider records took %d statements", statements.n)
		}
	}
	rows := func(query string) (out []string) {
		t.Helper()
		result, err := db.QueryContext(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		for result.Next() {
			var row string
			if err = result.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		if err = result.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got, want := rows(`SELECT concat_ws('|',usage_type,unit,source_id,report_id,usage_value::float8) FROM purser.usage_records ORDER BY 1`), []string{
		"api_requests|count|periscope-default|report|7", "delivered_minutes|minute|periscope-default|report|120", "egress_gb|gibibyte|legacy|report|3",
	}; !slices.Equal(got, want) {
		t.Fatalf("records = %v, want %v", got, want)
	}
	if got, want := rows(`SELECT concat_ws('|',usage_type,source_id,usage_value::float8) FROM purser.provider_usage_records ORDER BY 1`), []string{
		"storage_gb_seconds_cold|legacy|2", "storage_gb_seconds_hot|legacy|3",
	}; !slices.Equal(got, want) {
		t.Fatalf("provider records = %v, want %v", got, want)
	}
}

type statementCounter struct {
	purserdb.DBTX
	n int
}

func (c *statementCounter) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c.n++
	return c.DBTX.ExecContext(ctx, query, args...)
}

func (c *statementCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.n++
	return c.DBTX.QueryContext(ctx, query, args...)
}

func (c *statementCounter) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.n++
	return c.DBTX.QueryRowContext(ctx, query, args...)
}
