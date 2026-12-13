package datamigrations

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
)

// A tenant with payment evidence is verified through the same database
// function the payment triggers use; a tenant without evidence stays
// unverified and only has its media authority queued for recompilation.
func TestTenantVerificationClassificationVerifiesEvidenceAndRefreshesTheRest(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	const paying, free = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	mock.ExpectQuery(`WITH batch AS`).WithArgs("", 10).WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "method"}).
		AddRow(paying, "paid_tier").AddRow(free, ""))
	mock.ExpectExec(`SELECT purser.verify_tenant_from_payment`).WithArgs(paying, "paid_tier", TenantVerificationClassificationReason).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`SELECT purser.enqueue_media_authority_refresh`).WithArgs(free).WillReturnResult(sqlmock.NewResult(0, 1))

	progress, err := TenantVerificationClassification().Run(context.Background(), db, datamigrate.RunOptions{BatchSize: 10})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !progress.Done || progress.Changed != 1 || progress.Skipped != 1 {
		t.Fatalf("progress = %+v, want done with one verified and one left unverified", progress)
	}
	var checkpoint tenantVerificationCheckpoint
	if err := json.Unmarshal(progress.Checkpoint, &checkpoint); err != nil || checkpoint.After != free {
		t.Fatalf("checkpoint = %s (%v), want the last tenant", progress.Checkpoint, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A dry run classifies without writing.
func TestTenantVerificationClassificationDryRunWritesNothing(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectQuery(`WITH batch AS`).WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "method"}).
		AddRow("00000000-0000-4000-8000-000000000001", "payment"))
	progress, err := TenantVerificationClassification().Run(context.Background(), db, datamigrate.RunOptions{BatchSize: 10, DryRun: true})
	if err != nil || progress.Changed != 1 {
		t.Fatalf("dry run = %+v, %v", progress, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
