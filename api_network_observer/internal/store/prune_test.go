package store

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// Pruning drains every full batch in its own transaction and never takes the
// scheduler lock; sqlmock rejects any statement not expected here.
func TestPruneDrainsBoundedBatchesWithoutSchedulerLock(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tenant := "00000000-0000-0000-0000-000000000001"
	batch := func(pattern string, deleted int64) {
		mock.ExpectBegin()
		mock.ExpectExec(pattern).WithArgs(tenant, pruneBatchSize).WillReturnResult(sqlmock.NewResult(0, deleted))
		mock.ExpectCommit()
	}
	inbox := `(?s)DELETE FROM network_observer\.observation_inbox d .*status!='pending' AND i\.completed_at<now\(\)-interval '30 days'\s+ORDER BY i\.completed_at LIMIT \$2\)`
	receipts := `(?s)DELETE FROM network_observer\.ingest_receipts d .*r\.received_at<now\(\)-interval '30 days'\s+AND NOT EXISTS\(SELECT 1 FROM network_observer\.observation_inbox i WHERE i\.tenant_id=\$1 AND i\.id=r\.id\)\s+ORDER BY r\.received_at LIMIT \$2\)`
	batch(inbox, pruneBatchSize)
	batch(inbox, 7)
	batch(receipts, pruneBatchSize)
	batch(receipts, pruneBatchSize)
	batch(receipts, 0)
	deleted, err := (&Store{DB: db, TenantID: tenant}).Prune(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(3*pruneBatchSize + 7); deleted != want {
		t.Fatalf("deleted=%d want %d", deleted, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
