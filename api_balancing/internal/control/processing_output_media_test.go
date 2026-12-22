package control

import (
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// INVARIANT: Foghorn publishes a processed VOD or clip only when its track
// summary holds every media kind of its input. A published VOD output replaces
// the uploaded original, which its first freeze deletes unless the upload keeps
// it, so an output that lost its audio would destroy the upload's audio; a clip
// is the only stored copy of media a live buffer no longer holds. A completion
// that fails the check is a retryable failure, whichever Helmsman sent it.
func TestProcessProcessingJobResult_CompletedOutputMissingInputMediaIsRetried(t *testing.T) {
	written := func(kind, codec string, first, last int64) *ipcpb.StreamTrack {
		return &ipcpb.StreamTrack{TrackType: kind, Codec: codec, WrittenFirstMs: &first, WrittenLastMs: &last}
	}
	const tenant = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	cases := map[string][]*ipcpb.StreamTrack{
		"audio lost": {written("video", "H264", 0, 120000)},
		"video lost": {written("audio", "AAC", 0, 120000), written("video", "JPEG", 0, 120000)},
	}
	for name, tracks := range cases {
		t.Run(name, func(t *testing.T) {
			mock, _, _ := setupArtifactTestDeps(t)
			mock.ExpectBegin()
			mock.ExpectQuery(`SELECT status, COALESCE.*FROM foghorn.processing_jobs WHERE job_id = \$1.*FOR UPDATE`).
				WithArgs("job-vod", tenant).
				WillReturnRows(sqlmock.NewRows([]string{"status", "processing_node_id", "job_type"}).AddRow("processing", "node-1", "process"))
			mock.ExpectRollback()
			mock.ExpectQuery(`WITH requeued AS \(\s+UPDATE foghorn.processing_jobs AS job\s+SET status = 'queued'`).
				WithArgs(failureReasonPrefix{"output validation failed"}, "job-vod",
					sql.NullString{String: "node-1", Valid: true}, sql.NullInt32{Int32: ProcessingMaxRetries, Valid: true}).
				WillReturnRows(sqlmock.NewRows([]string{"requeued"}).AddRow(1))

			err := processProcessingJobResult(&ipcpb.ProcessingJobResult{
				JobId:  "job-vod",
				Status: "completed",
				Outputs: map[string]string{
					"tenant_id":   tenant,
					"video_codec": "H264",
					"audio_codec": "AAC",
				},
				OutputPath:      "/data/vod/art-vod.mkv",
				OutputSizeBytes: 4096,
				Tracks:          tracks,
				TracksPresent:   true,
			}, "node-1", logging.NewLogger())
			if err != nil {
				t.Fatalf("processProcessingJobResult: %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("an output missing its input's media was not refused and retried: %v", err)
			}
		})
	}
}
