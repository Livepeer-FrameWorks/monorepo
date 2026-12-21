package control

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// Segment names a recording node reports become file names, object keys and
// playlist lines on the node that finalizes the chapter.
var escapingSegmentNames = []string{"../../../../etc/cron.d/job", "/etc/passwd", "1.ts\n/etc/passwd", "a/b.ts", ".."}

func TestDVRSegmentNameThatEscapesItsDirectoryIsRefused(t *testing.T) {
	for _, name := range escapingSegmentNames {
		t.Run(name, func(t *testing.T) {
			mock, s3, _ := setupArtifactTestDeps(t)
			mock.MatchExpectationsInOrder(false)

			resp := recordFrom(t, "dvr-hostile", name, "node-hostile")
			if resp.GetAccepted() || resp.GetReason() != "invalid_segment_name" {
				t.Errorf("record of segment %q: accepted=%v reason=%q, want invalid_segment_name", name, resp.GetAccepted(), resp.GetReason())
			}
			if len(s3.presignPUTCalls) != 0 {
				t.Errorf("segment %q got an upload URL: %v", name, s3.presignPUTCalls)
			}
			// A report of a lost segment inserts its own ledger row.
			for _, uploaded := range []bool{true, false} {
				if err := processDVRSegmentDropped(&ipcpb.DVRSegmentDropped{
					DvrHash: "dvr-hostile", SegmentName: name, WasUploaded: uploaded,
					MediaStartMs: 1000, MediaEndMs: 7000, DurationMs: 6000,
				}, "node-hostile", logging.NewLogger()); err != nil {
					t.Errorf("a refused drop of %q must be final, got %v", name, err)
				}
			}
			if err := processMarkDVRSegmentUploaded(&ipcpb.MarkDVRSegmentUploaded{
				DvrHash: "dvr-hostile", SegmentName: name, SizeBytes: 1,
			}, "node-hostile", logging.NewLogger()); err != nil {
				t.Errorf("a refused upload report of %q must be final, got %v", name, err)
			}
		})
	}
}

const (
	hostileProcesses  = `[{"process":"MKVExec","exec":"/bin/sh -c id"}]`
	hostileJobTenant  = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	hostileJobID      = "11111111-1111-1111-1111-111111111111"
	adaptedProcesses  = `[{"process":"AV","codec":"H264","encode_threads":2}]`
	requeueDeferredRe = `WITH requeued AS`
)

// The node that holds a processing job reports the process config it adapted.
// A requeued job hands that config to another node, whose Mist starts it.
func TestNodeReportedProcessesCannotStartACommand(t *testing.T) {
	t.Run("cache_update", func(t *testing.T) {
		setupArtifactTestDeps(t) // any database statement fails the call
		cached := 0
		previous := onProcessConfigCacheUpdate
		SetProcessConfigCacheUpdater(func(string, string) { cached++ })
		t.Cleanup(func() { onProcessConfigCacheUpdate = previous })
		err := processProcessingJobResult(&ipcpb.ProcessingJobResult{
			JobId: hostileJobID, Status: "cache_update",
			Outputs: map[string]string{"tenant_id": hostileJobTenant, "artifact_hash": "art-1", "processes_json": hostileProcesses},
		}, "node-hostile", logging.NewLogger())
		if err != nil {
			t.Fatalf("the hostile config reached the job row: %v", err)
		}
		if cached != 0 {
			t.Fatal("the hostile config reached the process config cache")
		}
	})

	requeue := func(t *testing.T, reported, stored string) {
		t.Helper()
		mock, _, _ := setupArtifactTestDeps(t)
		mock.ExpectQuery(requeueDeferredRe).WithArgs(
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), stored, sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		).WillReturnRows(sqlmock.NewRows([]string{"requeued"}).AddRow(1))
		if err := processProcessingJobResult(&ipcpb.ProcessingJobResult{
			JobId: hostileJobID, Status: "retryable", Error: "no memory",
			Outputs: map[string]string{
				mist.ProcessingResultTenantID: hostileJobTenant, mist.ProcessingResultRetryCause: mist.ProcessingRetryCauseMemoryNodeTooSmall,
				mist.ProcessingMemoryPolicy: reported,
			},
		}, "node-hostile", logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("requeue drops the hostile config", func(t *testing.T) { requeue(t, hostileProcesses, "") })
	t.Run("requeue keeps an adapted config", func(t *testing.T) { requeue(t, adaptedProcesses, adaptedProcesses) })
}
