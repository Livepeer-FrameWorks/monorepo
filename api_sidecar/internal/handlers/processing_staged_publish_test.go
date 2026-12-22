package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func assertServedVersion(t *testing.T, served string) {
	t.Helper()
	for path, want := range map[string]string{served: previousVersionBytes, served + ".dtsh": previousVersionHeader} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Errorf("%s changed before a new version validated: data=%q err=%v", filepath.Base(path), data, err)
		}
	}
}

// A VOD or clip job dispatched again to the node that already completed it
// (its result was lost) records next to the served version, never over it. A
// freeze that uploads the served file while the attempt records reads the
// complete version Foghorn may already serve, and an attempt that fails leaves
// that version and its .dtsh as they were.
func TestProcessedOutputFailedAttemptKeepsServedVersion(t *testing.T) {
	for _, kind := range []string{"vod", "clip"} {
		t.Run(kind, func(t *testing.T) {
			setRecordingEndGraceForTest(t, 10*time.Second)
			hx := startRecordingGraceJob(t, kind, "keepserved"+kind, recordingGeometry{width: 640, height: 360, sourceEnd: 10000, previousVersion: true})
			if hx.outputPath == hx.publishedPath {
				t.Errorf("the %s push records over the served path %s", kind, hx.publishedPath)
			}
			assertServedVersion(t, hx.publishedPath)

			hx.pushEnd("null")
			time.Sleep(200 * time.Millisecond)
			SignalProcessingRecordingEnd(hx.cleanRecordingEnd())
			if result := hx.awaitResult(t, 30*time.Second); result.GetStatus() == "completed" {
				t.Fatalf("a failed push completed: %v", result)
			}
			assertServedVersion(t, hx.publishedPath)
			if _, err := os.Stat(hx.outputPath); !os.IsNotExist(err) {
				t.Fatalf("the failed attempt left its staged output: %v", err)
			}
		})
	}
}

// A validated attempt replaces the served version in one rename, and the
// .dtsh of the previous bytes does not survive next to the new ones.
func TestProcessedOutputPublishesValidatedAttempt(t *testing.T) {
	for _, kind := range []string{"vod", "clip"} {
		t.Run(kind, func(t *testing.T) {
			setRecordingEndGraceForTest(t, 10*time.Second)
			hx := startRecordingGraceJob(t, kind, "publishnew"+kind, recordingGeometry{width: 640, height: 360, sourceEnd: 10000, previousVersion: true})
			if err := os.WriteFile(hx.outputPath, []byte("new version"), 0o644); err != nil {
				t.Fatal(err)
			}
			SignalProcessingRecordingEnd(hx.cleanRecordingEnd())
			hx.pushEnd(`{"active_seconds":10}`)
			result := hx.awaitResult(t, 30*time.Second)
			if result.GetStatus() != "completed" || result.GetOutputPath() != hx.publishedPath {
				t.Fatalf("status = %q (%s), output %q; want completed at %q", result.GetStatus(), result.GetError(), result.GetOutputPath(), hx.publishedPath)
			}
			if data, err := os.ReadFile(hx.publishedPath); err != nil || string(data) != "new version" {
				t.Fatalf("served file after publish: data=%q err=%v", data, err)
			}
			if data, err := os.ReadFile(hx.publishedPath + ".dtsh"); err == nil && string(data) == previousVersionHeader {
				t.Fatal("the previous version's .dtsh describes the new bytes")
			}
			if hx.outputPath != hx.publishedPath {
				if _, err := os.Stat(hx.outputPath); !os.IsNotExist(err) {
					t.Fatalf("the staged output survived its publication: %v", err)
				}
			}
		})
	}
}

// An attempt refused before it records (here by memory admission) leaves a
// version this node already serves in place.
func TestProcessedOutputRefusedAttemptKeepsServedVersion(t *testing.T) {
	isolateProcessingOverrideState(t)
	const hash = "refusedkeepserved"
	const stream = "processing+" + hash
	var booted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/json_") {
			booted.Store(true)
			_, _ = w.Write([]byte("{}"))
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body)+r.URL.RawQuery, "nuke_stream") {
			booted.Store(false)
		}
		streams := map[string]any{}
		if booted.Load() {
			streams[stream] = map[string]any{"lastms": 60000.0, "health": map[string]any{"video_0": map[string]any{"codec": "H264", "id": 0.0, "idx": 0.0, "width": 3840.0, "height": 2160.0}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"authorize": map[string]any{"status": "OK"}, "active_streams": streams})
	}))
	defer server.Close()
	storage := t.TempDir()
	served := filepath.Join(storage, "vod", hash+".mkv")
	if err := os.MkdirAll(filepath.Dir(served), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(served, []byte(previousVersionBytes), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(served+".dtsh", []byte(previousVersionHeader), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &ProcessingJobHandler{logger: discardLog().Logger, mistServerURL: server.URL, storagePath: storage, memorySnapshot: func() (uint64, uint64, error) { return 512 * memoryMiB, 512 * memoryMiB, nil }}
	var refused bool
	h.Handle(&ipcpb.ProcessingJobRequest{JobId: "refused-again", ArtifactHash: hash, SourceUrl: server.URL + "/source.mp4", JobType: "process", ProcessesJson: `[{"process":"AV","codec":"H264","resolution":"0x2160"}]`, DeadlineUnixMs: time.Now().Add(time.Minute).UnixMilli()}, func(message *ipcpb.ControlMessage) {
		if result := message.GetProcessingJobResult(); result != nil && result.GetOutputs()[mist.ProcessingRequiredMemoryBytes] != "" && result.GetStatus() != "cache_update" {
			refused = true
		}
	})
	if !refused {
		t.Fatal("the attempt was not refused by memory admission")
	}
	assertServedVersion(t, served)
}
