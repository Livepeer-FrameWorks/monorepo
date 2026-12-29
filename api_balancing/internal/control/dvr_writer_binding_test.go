package control

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestStaleRecordingWriterCannotFinalizeOrPromoteSuccessor(t *testing.T) {
	const current = "live+stream_fw1p_84ed1d3113d2468db7b5ef132d4e3ee9"
	ctx := dvrWriterReportContext(t.Context(), "live+stream_fw1p_faed1d3113d2468db7b5ef132d4e3ee9")
	t.Run("progress", func(t *testing.T) {
		_, mock := setupRepoTest(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT status,`).WithArgs("recording").WillReturnRows(sqlmock.NewRows([]string{"status", "tenant_id", "stream_id", "stream_internal_name", "dispatch_node", "source_runtime_name", "dispatch_state"}).AddRow("recording", progressTenant, "stream-id", "stream", "edge", current, "source_handoff_pending"))
		mock.ExpectRollback()
		applied, _, err := (&dvrRepositoryDB{}).UpdateDVRProgressByHash(ctx, "recording", "recording", 100, 1, "edge")
		if applied || !errors.Is(err, errStaleDVRWriter) {
			t.Fatalf("stale writer promoted successor: applied=%v error=%v", applied, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("finalization", func(t *testing.T) {
		_, mock := setupRepoTest(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT COALESCE\(status, ''\)::text AS status, revision`).WithArgs("recording").WillReturnRows(sqlmock.NewRows(finalizePriorColumns).AddRow("recording", 2, "stream-id", current, "", "pending"))
		mock.ExpectRollback()
		_, err := claimDVRFinalization(ctx, "recording")
		if !errors.Is(err, errStaleDVRWriter) {
			t.Fatalf("stale writer claimed successor: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// finalizePriorColumns is the row LockDVRFinalizationPrior returns.
var finalizePriorColumns = []string{"status", "revision", "stream_id", "source_runtime_name", "previous_source_runtime_name", "dispatch_state"}

const (
	handoffPreviousWriter = "live+stream_fw1p_faed1d3113d2468db7b5ef132d4e3ee9"
	handoffCurrentWriter  = "live+stream_fw1p_84ed1d3113d2468db7b5ef132d4e3ee9"
	unrelatedWriter       = "live+stream_fw1p_0aed1d3113d2468db7b5ef132d4e3ee9"
)

// A recording whose handoff to a new publisher runtime the edge never acknowledged still names
// the previous runtime as its writer. Once the control plane is stopping that recording, the
// previous runtime is the only writer the edge can have run, so its stop report settles it.
func TestStopPendingReportFromUnacknowledgedHandoffWriterClaims(t *testing.T) {
	_, mock := setupRepoTest(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(status, ''\)::text AS status, revision`).WithArgs("stuck").
		WillReturnRows(sqlmock.NewRows(finalizePriorColumns).AddRow("stopping", 0, "stream-id", handoffCurrentWriter, handoffPreviousWriter, "stop_pending"))
	mock.ExpectQuery(`UPDATE foghorn.artifacts AS rec\s+SET status = 'finalizing'`).WithArgs(sqlmock.AnyArg(), "stuck", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"status", "tenant_id", "ended_at_ms"}).AddRow("finalizing", progressTenant, int64(1)))
	mock.ExpectCommit()

	claimed, err := claimDVRFinalization(dvrWriterReportContext(t.Context(), handoffPreviousWriter), "stuck")
	if err != nil || claimed.TenantID != progressTenant {
		t.Fatalf("stop report of the writer the handoff never reached did not claim the stopping recording: claimed=%+v err=%v", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Outside a stop the previous runtime stays fenced: the replacement writer may be live and an
// old writer's report must not end the recording under it. While stopping, a runtime that is
// neither the binding nor its unacknowledged predecessor stays fenced too.
func TestPreviousWriterStaysFencedUnlessStopping(t *testing.T) {
	for _, tc := range []struct {
		name, status, state, reported string
	}{
		{"handoff pending", "recording", "source_handoff_pending", handoffPreviousWriter},
		{"stopping, unrelated writer", "stopping", "stop_pending", unrelatedWriter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, mock := setupRepoTest(t)
			mock.ExpectBegin()
			mock.ExpectQuery(`SELECT COALESCE\(status, ''\)::text AS status, revision`).WithArgs("fenced").
				WillReturnRows(sqlmock.NewRows(finalizePriorColumns).AddRow(tc.status, 2, "stream-id", handoffCurrentWriter, handoffPreviousWriter, tc.state))
			mock.ExpectRollback()
			if _, err := claimDVRFinalization(dvrWriterReportContext(t.Context(), tc.reported), "fenced"); !errors.Is(err, errStaleDVRWriter) {
				t.Fatalf("report from %s claimed a %s recording: %v", tc.reported, tc.status, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A terminal recording that kept its stop obligation has no writer left to protect: the owner's
// stop report releases the obligation whichever runtime it names, so the drain stops re-sending.
func TestTerminalRecordingStopReportReleasesRetainedObligationFromAnyWriter(t *testing.T) {
	mock := setupChapterTest(t)
	mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-terminal").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
	mock.ExpectQuery(dvrNodeAuthSelectRe).WithArgs("dvr-terminal", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("failed", "owner-node"))
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(status, ''\)::text AS status, revision`).WithArgs("dvr-terminal").
		WillReturnRows(sqlmock.NewRows(finalizePriorColumns).AddRow("failed", 3, "", handoffCurrentWriter, "", "stop_pending"))
	mock.ExpectQuery(`UPDATE foghorn.artifacts AS rec\s+SET status = 'finalizing'`).WithArgs(sqlmock.AnyArg(), "dvr-terminal", sqlmock.AnyArg()).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	mock.ExpectQuery(`SELECT status FROM foghorn.artifacts WHERE artifact_hash = \$1 AND artifact_type = 'dvr'`).WithArgs("dvr-terminal").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("failed"))
	mock.ExpectQuery(dvrOwnerTenantRe).WithArgs("dvr-terminal").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("tenant-1"))
	mock.ExpectExec(`UPDATE foghorn.artifacts\s+SET dvr_start_dispatch = CASE`).WithArgs("dvr-terminal", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT retention_until\s+FROM foghorn.artifacts WHERE artifact_hash = \$1 AND artifact_type = 'dvr'`).WithArgs("dvr-terminal").
		WillReturnRows(sqlmock.NewRows([]string{"retention_until"}).AddRow(nil))

	res, err := FinalizeDVR(dvrWriterReportContext(context.Background(), unrelatedWriter), "dvr-terminal", FinalizeOptions{ReportingNodeID: "owner-node"})
	if err != nil || !res.NoOp || res.ArtifactStatus != "failed" {
		t.Fatalf("terminal recording's stop report = %+v, %v; want NoOp failed with the obligation released", res, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
