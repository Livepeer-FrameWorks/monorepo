package datamigrations

import (
	"context"
	"encoding/json"
	"strings"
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

// The classification reads each tenant's evidence from the database function
// the billing reads fall back to for a tenant without a row, and defines no
// predicate of its own, so the two cannot disagree on who is verified.
func TestTenantVerificationClassificationUsesSharedEvidenceFunction(t *testing.T) {
	if !strings.Contains(tenantVerificationEvidenceSQL, "purser.tenant_verification_evidence(b.tenant_id)") {
		t.Fatal("classification does not read purser.tenant_verification_evidence")
	}
	for _, inline := range []string{"billing_payments", "balance_transactions", "billing_tiers"} {
		if strings.Contains(tenantVerificationEvidenceSQL, inline) {
			t.Fatalf("classification inlines its own evidence predicate over %s", inline)
		}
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
