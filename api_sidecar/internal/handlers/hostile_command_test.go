package handlers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dvrpolicy"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

// The node that recorded a DVR chose its segment names, so a chapter job can
// name a segment outside the recording. Nothing outside the job's directory
// is read or written for it.
func TestChapterSegmentNameCannotEscapeTheJobDirectory(t *testing.T) {
	isolateProcessingOverrideState(t)
	storage, outside := t.TempDir(), t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", storage)
	fetched := 0
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetched++
		_, _ = w.Write([]byte("written by another node"))
	}))
	defer source.Close()

	h := NewProcessingJobHandler(logrus.New(), "", storage, t.TempDir())
	target := filepath.Join(outside, "planted")
	relative, err := filepath.Rel(filepath.Join(storage, "processing", "chapter-escape-artifact"), target)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{relative, "../planted", "1.ts\n/etc/passwd"} {
		var result *ipcpb.ProcessingJobResult
		h.handleChapterFinalize(&ipcpb.ProcessingJobRequest{
			JobId: "escape-job", ArtifactHash: "escape-artifact", SourceDvrHash: "dvr-escape", SourceChapterId: "chapter-escape",
			SourceSegments: []*ipcpb.DVRChapterSegmentRef{{
				SegmentName: name, MediaStartMs: 1000, MediaEndMs: 7000, DurationMs: 6000, PresignedRecoveryUrl: source.URL,
			}},
		}, func(message *ipcpb.ControlMessage) {
			if payload := message.GetProcessingJobResult(); payload != nil {
				result = payload
			}
		})
		if result == nil || result.GetStatus() != "failed" || result.GetOutputs()["chapter_failure"] != dvrpolicy.ChapterFailureLedgerInconsistent {
			t.Errorf("segment %q: result = %v, want a ledger_inconsistent failure", name, result)
		}
	}
	if fetched != 0 {
		t.Errorf("fetched %d segments with an escaping name", fetched)
	}
	for _, path := range []string{target, filepath.Join(storage, "processing", "planted"), filepath.Join(storage, "planted")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("a segment name wrote %s", path)
		}
	}
}

// A processing job carries a process config another node may have reported.
func TestProcessingJobRefusesProcessThatRunsACommand(t *testing.T) {
	isolateProcessingOverrideState(t)
	h := NewProcessingJobHandler(logrus.New(), "http://127.0.0.1:1", t.TempDir(), t.TempDir())
	for _, jobType := range []string{"process", "clip", "thumbnail", "index"} {
		var result *ipcpb.ProcessingJobResult
		h.Handle(&ipcpb.ProcessingJobRequest{
			JobId: "exec-job", JobType: jobType, ArtifactHash: "exec-artifact", TenantId: "tenant-a",
			ProcessesJson: `[{"process":"MKVExec","exec":"/bin/sh -c id"}]`,
		}, func(message *ipcpb.ControlMessage) {
			if payload := message.GetProcessingJobResult(); payload != nil {
				result = payload
			}
		})
		if result == nil || result.GetStatus() != "failed" || result.GetError() != "process config refused: processes config entry 0 starts a process that is not allowed" {
			t.Errorf("%s job: result = %v, want the process config refused", jobType, result)
		}
	}
}
