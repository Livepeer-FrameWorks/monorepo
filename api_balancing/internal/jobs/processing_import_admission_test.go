package jobs

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

type fakeImportAdmission struct {
	allowed bool
	asked   []string
}

func (f *fakeImportAdmission) TenantMayImport(_ context.Context, tenantID string) bool {
	f.asked = append(f.asked, tenantID)
	return f.allowed
}

// An import that waited in the queue is judged again when its job starts: the
// job of an account that may no longer import fails before any node gets it.
func TestDispatchJudgesAQueuedImportAgain(t *testing.T) {
	const tenant, job, hash = "5eed517e-ba5e-da7a-517e-ba5eda7a0001", "job-import", "hash-import"
	const lookup = `SELECT a\.status, vm\.filename, vm\.title, vm\.description`
	importRow := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"status", "filename", "title", "description"}).AddRow("processing", "v.mp4", "", "")
	}
	expectSent := func(mock sqlmock.Sqlmock) {
		mock.ExpectExec(`UPDATE foghorn.processing_jobs\s+SET processing_node_id = `).
			WithArgs(job, sqlmock.AnyArg(), tenant).WillReturnResult(sqlmock.NewResult(0, 1))
		// The registry has no connection, so the send itself fails.
		mock.ExpectExec(`UPDATE foghorn.processing_jobs\s+SET status = 'queued', processing_node_id = NULL`).
			WithArgs(job).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("UPDATE foghorn.artifacts").
			WithArgs("queued", hash, tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	for _, tc := range []struct {
		name, artifactType string
		allowed            bool
		wantAsked          int
		expect             func(sqlmock.Sqlmock)
	}{
		{"import of a refused account", "vod", false, 1, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(lookup).WithArgs(hash, tenant).WillReturnRows(importRow())
			mock.ExpectBegin()
			mock.ExpectQuery(`SELECT pj.status.*FROM foghorn.processing_jobs pj`).WithArgs(job, tenant).
				WillReturnRows(sqlmock.NewRows([]string{"status", "processing_node_id", "artifact_hash", "artifact_type", "tenant_id", "stream_id", "stream_internal_name"}).AddRow("dispatched", "", "", "", tenant, "", ""))
			mock.ExpectExec(`UPDATE foghorn.processing_jobs SET status = 'failed'`).
				WithArgs(job, "the account may not import videos from a URL", tenant).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
		}},
		{"import of an allowed account", "vod", true, 1, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(lookup).WithArgs(hash, tenant).WillReturnRows(importRow())
			expectSent(mock)
		}},
		{"upload of a refused account", "vod", false, 0, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(lookup).WithArgs(hash, tenant).WillReturnError(sql.ErrNoRows)
			expectSent(mock)
		}},
		{"clip of a refused account", "clip", false, 0, expectSent},
		{"import that cannot be looked up", "vod", true, 0, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(lookup).WithArgs(hash, tenant).WillReturnError(errors.New("connection lost"))
			mock.ExpectExec(`UPDATE foghorn.processing_jobs\s+SET status = 'queued', processing_node_id = NULL`).
				WithArgs(job).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec("UPDATE foghorn.artifacts").
				WithArgs("queued", hash, tenant).WillReturnResult(sqlmock.NewResult(0, 1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := control.SetupTestRegistry("", nil)
			t.Cleanup(restore)
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			seedProcessingNode(t, sm, "import-node")
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			tc.expect(mock)

			admission := &fakeImportAdmission{allowed: tc.allowed}
			d := NewProcessingDispatcher(ProcessingDispatcherConfig{DB: db, Logger: logging.NewLogger()})
			d.SetImportAdmission(admission)
			d.dispatchJob(t.Context(), &processingJob{
				JobID: job, TenantID: tenant, JobType: "process", OriginCluster: dispatchTestCluster,
				ArtifactHash: sql.NullString{String: hash, Valid: true},
				ArtifactType: sql.NullString{String: tc.artifactType, Valid: true},
			})
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
			if len(admission.asked) != tc.wantAsked {
				t.Errorf("the account was asked about %q, want %d questions", admission.asked, tc.wantAsked)
			}
		})
	}
}
