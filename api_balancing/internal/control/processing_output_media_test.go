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

// completionTrackSummary is the track summary every Helmsman completion of a
// VOD, clip or chapter carries: the written video and audio tracks of its
// validated RECORDING_END, each spanning spanMs.
func completionTrackSummary(spanMs int64) []*ipcpb.StreamTrack {
	first := int64(0)
	return []*ipcpb.StreamTrack{
		{TrackName: "video_H264_1280x720_30fps_0", TrackType: "video", Codec: "H264", WrittenFirstMs: &first, WrittenLastMs: &spanMs},
		{TrackName: "audio_AAC_2ch_48000hz_1", TrackType: "audio", Codec: "AAC", WrittenFirstMs: &first, WrittenLastMs: &spanMs},
	}
}

// completionTracksJSON is the stored form of completionTrackSummary(spanMs).
func completionTracksJSON(t *testing.T, spanMs int64) string {
	t.Helper()
	body, err := marshalRecordingTracks(completionTrackSummary(spanMs))
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// INVARIANT: a completion of a VOD or clip without a track summary is not
// published: nothing shows the output holds its input's media. It is retried,
// so a Helmsman that sends one cannot make an artifact ready.
func TestProcessProcessingJobResult_CompletedWithoutTrackSummaryIsRetried(t *testing.T) {
	const tenant = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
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
		JobId:           "job-vod",
		Status:          "completed",
		Outputs:         map[string]string{"tenant_id": tenant, "video_codec": "H264", "audio_codec": "AAC"},
		OutputPath:      "/data/vod/art-vod.mkv",
		OutputSizeBytes: 4096,
	}, "node-1", logging.NewLogger())
	if err != nil {
		t.Fatalf("processProcessingJobResult: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a completion without a track summary was not refused and retried: %v", err)
	}
}

// INVARIANT: every written media track of a clip covers the clip's cut within
// dvrpolicy.ChapterOutputShortfallMs. A clip is cut from one live buffer and is
// the only stored copy of that media; an output whose audio stopped early keeps
// its video's full duration and holds every media kind.
func TestProcessProcessingJobResult_ClipTrackShortOfTheCutIsRetried(t *testing.T) {
	const tenant = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"
	tracks := completionTrackSummary(120000)
	short := int64(30000)
	tracks[1].WrittenLastMs = &short
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT status, COALESCE.*FROM foghorn.processing_jobs WHERE job_id = \$1.*FOR UPDATE`).
		WithArgs("job-clip", tenant).
		WillReturnRows(sqlmock.NewRows([]string{"status", "processing_node_id", "job_type"}).AddRow("processing", "node-1", "process"))
	mock.ExpectQuery(`FROM foghorn.processing_jobs pj\s+JOIN foghorn.artifacts a`).
		WithArgs("job-clip", tenant).
		WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "artifact_type", "tenant_id", "stream_id", "stream_internal_name", "s3_url", "format", "req_start", "req_stop"}).
			AddRow("art-clip", "clip", tenant, "", "live+demo", "", "", int64(1797700000), int64(1797700120)))
	mock.ExpectRollback()
	mock.ExpectQuery(`WITH requeued AS \(\s+UPDATE foghorn.processing_jobs AS job\s+SET status = 'queued'`).
		WithArgs(failureReasonPrefix{"output validation failed"}, "job-clip",
			sql.NullString{String: "node-1", Valid: true}, sql.NullInt32{Int32: ProcessingMaxRetries, Valid: true}).
		WillReturnRows(sqlmock.NewRows([]string{"requeued"}).AddRow(1))
	mediaDuration := int64(120000)

	err := processProcessingJobResult(&ipcpb.ProcessingJobResult{
		JobId:           "job-clip",
		Status:          "completed",
		Outputs:         map[string]string{"tenant_id": tenant, "video_codec": "H264", "audio_codec": "AAC", "duration_ms": "120000"},
		OutputPath:      "/data/clips/demo/art-clip.mkv",
		OutputSizeBytes: 4096,
		MediaDurationMs: &mediaDuration,
		Tracks:          tracks,
		TracksPresent:   true,
	}, "node-1", logging.NewLogger())
	if err != nil {
		t.Fatalf("processProcessingJobResult: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a clip whose audio covers a quarter of the cut was not refused and retried: %v", err)
	}
}
