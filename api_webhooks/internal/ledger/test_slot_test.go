package ledger

import (
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// A test counts against its tenant, so deleting and creating endpoints does
// not reset the limit. Over it, the endpoint's own slot is not used up.
func TestClaimTestSlotStopsAtTheTenantLimit(t *testing.T) {
	const tenant, endpoint = "0190aaaa-0000-7000-8000-00000000000a", "0190aaaa-0000-7000-8000-00000000000b"
	for _, tc := range []struct {
		name    string
		counted int64
		want    error
	}{{"below", 1, nil}, {"reached", 0, ErrTenantTestRateLimited}} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			columns := strings.Split("id,tenant_id,url,description,event_types,api_version,status,disabled_reason,disabled_at,consecutive_failures,failing_since,last_success_at,last_failure_at,previous,created_at,updated_at", ",")
			row := []driver.Value{endpoint, tenant, "https://receiver.example/hook", "", `["*"]`, "v1", "enabled", "", nil, 0, nil, nil, nil, nil, time.Now(), time.Now()}
			mock.ExpectBegin()
			mock.ExpectQuery("UPDATE bosun.webhook_endpoints").WithArgs(tenant, endpoint, TestInterval.Seconds()).
				WillReturnRows(sqlmock.NewRows(columns).AddRow(row...))
			mock.ExpectExec("UPDATE bosun.webhook_tenants").WithArgs(tenant, TenantTestLimit, TenantTestWindow.Seconds()).
				WillReturnResult(sqlmock.NewResult(0, tc.counted))
			if tc.want == nil {
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			ep, err := (&Store{DB: db}).ClaimTestSlot(t.Context(), tenant, endpoint)
			if !errors.Is(err, tc.want) || (err == nil) != (ep.ID == endpoint) {
				t.Fatalf("endpoint %q, err = %v; want %v", ep.ID, err, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
