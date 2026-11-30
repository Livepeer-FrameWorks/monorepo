package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const indexTestHash = "0123456789abcdef0123"

// runIndexJob runs an index job against a fake MistServer and returns its result and request paths.
func runIndexJob(t *testing.T, storage, assetType string, required int, mistReply func(request int) string) (*ipcpb.ProcessingJobResult, []string) {
	t.Helper()
	useTestIndexRules(t, map[string]mist.IndexRule{"mkv": {Field: "version", Version: 9}})
	poll, boot, stall := indexJobPollInterval, indexJobBootInterval, indexJobStallWindow
	indexJobPollInterval, indexJobBootInterval, indexJobStallWindow = 5*time.Millisecond, 20*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { indexJobPollInterval, indexJobBootInterval, indexJobStallWindow = poll, boot, stall })

	var mu sync.Mutex
	var paths []string
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		fmt.Fprint(w, mistReply(int(requests.Add(1))))
	}))
	t.Cleanup(server.Close)

	results := make(chan *ipcpb.ProcessingJobResult, 4)
	h := &ProcessingJobHandler{logger: logging.NewLogger(), mistServerURL: server.URL, storagePath: storage}
	go h.Handle(&ipcpb.ProcessingJobRequest{
		JobId: "job-" + t.Name(), JobType: mist.ProcessingJobTypeIndex, ArtifactHash: indexTestHash, TenantId: "tenant-1",
		OutputRuntimeName: "vod+playbackname",
		Params: map[string]string{
			mist.IndexJobAssetTypeParam: assetType, mist.IndexJobFormatParam: "mkv", mist.IndexJobVersionParam: fmt.Sprint(required),
		},
	}, func(msg *ipcpb.ControlMessage) {
		if result := msg.GetProcessingJobResult(); result != nil {
			results <- result
		}
	})
	select {
	case result := <-results:
		mu.Lock()
		defer mu.Unlock()
		if result.GetOutputs()[mist.ProcessingResultTenantID] != "tenant-1" {
			t.Errorf("result names tenant %q", result.GetOutputs()[mist.ProcessingResultTenantID])
		}
		return result, paths
	case <-time.After(20 * time.Second):
		t.Fatal("the index job did not end")
		return nil, nil
	}
}

func testIndexPath(t *testing.T, parts ...string) string {
	t.Helper()
	path := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIndexJobReportsCurrentIndexWithoutStartingMist(t *testing.T) {
	storage := t.TempDir()
	media := testIndexPath(t, storage, "vod", indexTestHash+".mkv")
	writeTestIndex(t, media+".dtsh", `{"version":9}`)
	result, paths := runIndexJob(t, storage, "vod", 9, func(int) string { return "{}" })
	if result.GetStatus() != "completed" || result.GetOutputs()[mist.IndexJobVersionParam] != "9" || result.GetOutputs()[mist.IndexJobPathResult] != media {
		t.Fatalf("result = %v", result)
	}
	if len(paths) != 0 {
		t.Fatalf("a current index started MistServer: %v", paths)
	}
}

// The rebuild takes several times the stall window, but keeps moving. Its media is not on the node.
func TestIndexJobWaitsWhileRebuildProgresses(t *testing.T) {
	storage := t.TempDir()
	media := testIndexPath(t, storage, "clips", "source-stream", indexTestHash+".mkv")
	writeTestIndex(t, media+".dtsh", `{"version":2}`)
	started := time.Now()
	var once sync.Once
	result, paths := runIndexJob(t, storage, "clip", 9, func(request int) string {
		if time.Since(started) > 1200*time.Millisecond {
			once.Do(func() { writeTestIndex(t, media+".dtsh", `{"version":9}`) })
		}
		return fmt.Sprintf(`{"error":"Stream is booting","perc":%d}`, request)
	})
	if result.GetStatus() != "completed" || result.GetOutputs()[mist.IndexJobPathResult] != media {
		t.Fatalf("result after %s = %v", time.Since(started), result)
	}
	if took := time.Since(started); took < 3*indexJobStallWindow {
		t.Fatalf("the rebuild took only %s, which does not outlast the stall window", took)
	}
	for _, path := range paths {
		if path != "/json_vod+playbackname.js" {
			t.Fatalf("started stream %s, want the runtime name Foghorn sent", path)
		}
	}
}

func TestIndexJobFailsWhenRebuildStalls(t *testing.T) {
	for name, reply := range map[string]string{
		"same progress":    `{"error":"Stream is booting","perc":12}`,
		"serves as it is":  `{"meta":{}}`,
		"no usable answer": `not json`,
	} {
		t.Run(name, func(t *testing.T) {
			storage := t.TempDir()
			media := testIndexPath(t, storage, "vod", indexTestHash+".mkv")
			writeTestIndex(t, media+".dtsh", `{"version":2}`)
			result, _ := runIndexJob(t, storage, "vod", 9, func(int) string { return reply })
			if result.GetStatus() != "failed" || !strings.Contains(result.GetError(), "no progress") {
				t.Fatalf("result = %v", result)
			}
			if got := localIndexVersion(media + ".dtsh"); got == nil || *got != 2 {
				t.Fatalf("a stalled rebuild changed the local index: version %v", got)
			}
		})
	}
}

func TestIndexJobRefusesWhatThisNodeCannotBuild(t *testing.T) {
	result, paths := runIndexJob(t, t.TempDir(), "vod", 10, func(int) string { return "{}" })
	if result.GetStatus() != "failed" || len(paths) != 0 {
		t.Fatalf("result = %v after %v, want a refusal of a newer index version", result, paths)
	}
	result, paths = runIndexJob(t, t.TempDir(), "dvr", 9, func(int) string { return "{}" })
	if result.GetStatus() != "failed" || len(paths) != 0 {
		t.Fatalf("result = %v after %v, want a refusal of an unsupported asset type", result, paths)
	}
}
