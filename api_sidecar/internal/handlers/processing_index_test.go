package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/relay"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const indexTestHash = "0123456789abcdef0123"

// runIndexJob runs an index job against a fake MistServer, whose API lists no active stream, and
// returns its result and request paths.
func runIndexJob(t *testing.T, storage, assetType string, required int, mistReply func(request int) string) (*ipcpb.ProcessingJobResult, []string) {
	t.Helper()
	return runIndexJobWithStatus(t, storage, assetType, required, func(context.Context, string) (string, error) { return "", nil }, mistReply)
}

// runIndexJobWithStatus is runIndexJob with the stream status Mist's API reports.
func runIndexJobWithStatus(t *testing.T, storage, assetType string, required int, status func(context.Context, string) (string, error), mistReply func(request int) string) (*ipcpb.ProcessingJobResult, []string) {
	t.Helper()
	return runIndexJobWithParams(t, storage, assetType, required, nil, status, mistReply)
}

// runIndexJobWithParams is runIndexJobWithStatus with further job params.
func runIndexJobWithParams(t *testing.T, storage, assetType string, required int, extra map[string]string, status func(context.Context, string) (string, error), mistReply func(request int) string) (*ipcpb.ProcessingJobResult, []string) {
	t.Helper()
	prevStatus := indexStreamStatus
	indexStreamStatus = status
	t.Cleanup(func() { indexStreamStatus = prevStatus })
	if reflect.ValueOf(stopMistStream).Pointer() == reflect.ValueOf(nukeMistStream).Pointer() {
		stopMistStream = func(string) error { return nil }
		t.Cleanup(func() { stopMistStream = nukeMistStream })
	}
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
	params := map[string]string{
		mist.IndexJobAssetTypeParam: assetType, mist.IndexJobFormatParam: "mkv", mist.IndexJobVersionParam: fmt.Sprint(required),
	}
	for k, v := range extra {
		params[k] = v
	}
	go h.Handle(&ipcpb.ProcessingJobRequest{
		JobId: "job-" + t.Name(), JobType: mist.ProcessingJobTypeIndex, ArtifactHash: indexTestHash, TenantId: "tenant-1",
		OutputRuntimeName: "vod+playbackname",
		Params:            params,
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

// An operator forces a rebuild of an index that is current in version but does not describe the
// media. The node's copy of that index is dropped, so Mist reads the media and writes a new one, and
// the job reports only the index written after it started.
func TestForcedIndexJobRebuildsACurrentIndex(t *testing.T) {
	storage := t.TempDir()
	media := testIndexPath(t, storage, "vod", indexTestHash+".mkv")
	writeTestIndex(t, media+".dtsh", `{"version":9,"stale":1}`)
	var rebuilt atomic.Bool
	result, paths := runIndexJobWithParams(t, storage, "vod", 9, map[string]string{mist.IndexJobForceParam: "true"},
		func(context.Context, string) (string, error) { return "", nil },
		func(int) string {
			if _, err := os.Stat(media + ".dtsh"); os.IsNotExist(err) && rebuilt.CompareAndSwap(false, true) {
				writeTestIndex(t, media+".dtsh", `{"version":9}`)
			}
			return `{"error":"Stream is booting","perc":50}`
		})
	if result.GetStatus() != "completed" || result.GetOutputs()[mist.IndexJobPathResult] != media {
		t.Fatalf("result = %v", result)
	}
	if !rebuilt.Load() || len(paths) == 0 {
		t.Fatalf("the forced job reported the index it was asked to replace (MistServer requests: %v)", paths)
	}
}

// The index job of repaired media names the media's size. A node that still
// holds a copy of another size, a previous version, drops it with its index
// before MistServer indexes the asset, so the index it reports is built from
// the media of that size, and the job says so.
func TestIndexJobDropsAPreviousVersionBeforeIndexing(t *testing.T) {
	storage := t.TempDir()
	setupDeleteHandlers(t)
	prevDrop := dropPreviousVersion
	dropPreviousVersion = func(hash string, size uint64) error {
		_, _, err := (&Handlers{storagePath: storage}).DropReplacedVOD(hash, size)
		return err
	}
	t.Cleanup(func() { dropPreviousVersion = prevDrop })
	media := testIndexPath(t, storage, "vod", indexTestHash+".mkv")
	writeSized(t, media, 1000)
	writeTestIndex(t, media+".dtsh", `{"version":9,"previous":1}`)
	var oldCopyAtBoot atomic.Bool
	result, _ := runIndexJobWithParams(t, storage, "vod", 9, map[string]string{mist.IndexJobForceParam: "true", mist.IndexJobMediaSizeParam: "2000"},
		func(context.Context, string) (string, error) { return "", nil },
		func(int) string {
			if _, err := os.Stat(media); err == nil {
				oldCopyAtBoot.Store(true)
			}
			if _, err := os.Stat(media + ".dtsh"); os.IsNotExist(err) {
				writeTestIndex(t, media+".dtsh", `{"version":9}`)
			}
			return `{"error":"Stream is booting","perc":50}`
		})
	if result.GetStatus() != "completed" {
		t.Fatalf("result = %v", result)
	}
	if oldCopyAtBoot.Load() {
		t.Fatal("MistServer was started while the node still held the previous version")
	}
	if got := result.GetOutputs()[mist.IndexJobMediaSizeParam]; got != "2000" {
		t.Fatalf("the job reports an index of media of %q bytes, want 2000", got)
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

// A viewer's playback left the asset's stream online with an index it loaded, which is no longer on
// the node. Mist keeps a ready stream online while its status is requested, and writes an index only
// when its input starts, so the job leaves the stream alone until it closes and then starts it again.
func TestIndexJobLetsAnOnlineStreamCloseBeforeStartingIt(t *testing.T) {
	storage := t.TempDir()
	media := testIndexPath(t, storage, "vod", indexTestHash+".mkv")
	const holdOpen = 60 * time.Millisecond
	var mu sync.Mutex
	online, lastRead := true, time.Now()
	isOnline := func() bool {
		if online && time.Since(lastRead) > holdOpen {
			online = false
		}
		return online
	}
	status := func(_ context.Context, stream string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if stream != "vod+playbackname" || !isOnline() {
			return "", nil
		}
		return mistStreamOnline, nil
	}
	result, _ := runIndexJobWithStatus(t, storage, "vod", 9, status, func(int) string {
		mu.Lock()
		defer mu.Unlock()
		if isOnline() {
			lastRead = time.Now()
			return `{"meta":{}}`
		}
		writeTestIndex(t, media+".dtsh", `{"version":9}`)
		return `{"error":"Stream is booting","perc":40}`
	})
	if result.GetStatus() != "completed" || result.GetOutputs()[mist.IndexJobPathResult] != media {
		t.Fatalf("result = %v, want the index the restarted stream wrote", result)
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

// A forced rebuild replaces the index a running input loaded; an input that
// serves keeps that index and writes none, so the job stops the stream first.
func TestForcedIndexJobStopsTheRunningStream(t *testing.T) {
	storage := t.TempDir()
	setupDeleteHandlers(t)
	var stopped []string
	prevStop := stopMistStream
	stopMistStream = func(name string) error { stopped = append(stopped, name); return nil }
	t.Cleanup(func() { stopMistStream = prevStop })
	media := testIndexPath(t, storage, "vod", indexTestHash+".mkv")
	writeSized(t, media, 2000)
	writeTestIndex(t, media+".dtsh", `{"version":9,"previous":1}`)
	result, _ := runIndexJobWithParams(t, storage, "vod", 9, map[string]string{mist.IndexJobForceParam: "true"},
		func(context.Context, string) (string, error) {
			if len(stopped) == 0 {
				return mistStreamOnline, nil
			}
			return "", nil
		},
		func(int) string {
			if _, err := os.Stat(media + ".dtsh"); os.IsNotExist(err) {
				writeTestIndex(t, media+".dtsh", `{"version":9}`)
			}
			return `{"error":"Stream is booting","perc":50}`
		})
	if result.GetStatus() != "completed" {
		t.Fatalf("result = %v", result)
	}
	if !slices.Contains(stopped, "vod+playbackname") {
		t.Fatalf("stopped streams = %v, want the job's running stream stopped", stopped)
	}
}

// The job reports where the tracks of the index it built end, so Foghorn can
// refuse an index that does not describe the stored media's duration.
func TestIndexJobReportsWhereTheIndexTracksEnd(t *testing.T) {
	storage := t.TempDir()
	media := testIndexPath(t, storage, "vod", indexTestHash+".mkv")
	writeSized(t, media, 2000)
	result, _ := runIndexJobWithParams(t, storage, "vod", 9, map[string]string{mist.IndexJobForceParam: "true"},
		func(context.Context, string) (string, error) { return "", nil },
		func(int) string {
			if _, err := os.Stat(media + ".dtsh"); os.IsNotExist(err) {
				writeTestIndexEndingAt(t, media+".dtsh", `{"version":9}`, 12778)
			}
			return `{"error":"Stream is booting","perc":50}`
		})
	if result.GetStatus() != "completed" {
		t.Fatalf("result = %v", result)
	}
	if got := result.GetOutputs()[mist.IndexJobIndexDurationResult]; got != "12778" {
		t.Fatalf("index duration = %q, want 12778", got)
	}
}

// An index job names the stored media object it indexes. An index this node
// built from a relay cache of another object describes other bytes, so the job
// fails; an index of the named object completes and echoes that object.
func TestIndexJobRefusesAnIndexOfAnotherStoredObject(t *testing.T) {
	const key = "vod/tenant-1/" + indexTestHash + "/" + indexTestHash + ".mkv.att-2"
	for _, tc := range []struct {
		name, object string
		completes    bool
	}{
		{"cache of the named object", "https://s3.example/bucket/" + key, true},
		{"cache of the previous object", "https://s3.example/bucket/vod/tenant-1/" + indexTestHash + "/" + indexTestHash + ".mkv.att-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := t.TempDir()
			media := testIndexPath(t, storage, "vod", indexTestHash+".mkv")
			if err := relay.NewBlockStore(media, 0).SaveMeta(&relay.BlockMeta{TotalSize: 100, Object: tc.object}); err != nil {
				t.Fatal(err)
			}
			writeTestIndex(t, media+".dtsh", `{"version":9}`)
			result, _ := runIndexJobWithParams(t, storage, "vod", 9, map[string]string{mist.IndexJobMediaKeyParam: key},
				func(context.Context, string) (string, error) { return "", nil }, func(int) string { return "{}" })
			if completed := result.GetStatus() == "completed"; completed != tc.completes {
				t.Fatalf("result %v, want completed: %t", result, tc.completes)
			}
			if tc.completes && result.GetOutputs()[mist.IndexJobMediaKeyParam] != key {
				t.Fatalf("the job did not name the media it indexed: %v", result.GetOutputs())
			}
		})
	}
}
