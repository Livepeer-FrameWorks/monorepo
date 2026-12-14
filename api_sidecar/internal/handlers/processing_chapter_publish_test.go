package handlers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/sirupsen/logrus"
)

// A chapter finalized again must not touch the version it serves until the
// new one is complete: an attempt that fails before its output validates
// leaves the served .mkv and its .dtsh as they were.
func TestChapterFinalizeFailureKeepsServedVersion(t *testing.T) {
	isolateProcessingOverrideState(t)
	storage := t.TempDir()
	appconfigtest.Setenv(t, "HELMSMAN_STORAGE_LOCAL_PATH", storage)
	segmentDir := filepath.Join(storage, "dvr", "stream", "dvr-served", "segments")
	if err := os.MkdirAll(segmentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segmentDir, "first.ts"), []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	const artifact = "served-chapter-artifact"
	vodDir := filepath.Join(storage, "vod")
	if err := os.MkdirAll(vodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	served := filepath.Join(vodDir, artifact+".mkv")
	if err := os.WriteFile(served, []byte("served version"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(served+".dtsh", []byte("served header"), 0o600); err != nil {
		t.Fatal(err)
	}

	mist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer mist.Close()

	h := NewProcessingJobHandler(logrus.New(), mist.URL, storage, t.TempDir())
	req := &ipcpb.ProcessingJobRequest{
		JobId: "refinalize-job", ArtifactHash: artifact,
		SourceDvrHash: "dvr-served", SourceChapterId: "chapter-served",
		DeadlineUnixMs: time.Now().Add(1500 * time.Millisecond).UnixMilli(),
		SourceSegments: []*ipcpb.DVRChapterSegmentRef{
			{SegmentName: "first.ts", MediaStartMs: 1000, MediaEndMs: 7000, DurationMs: 6000},
		},
	}
	var result *ipcpb.ProcessingJobResult
	h.handleChapterFinalize(req, func(message *ipcpb.ControlMessage) {
		if payload := message.GetProcessingJobResult(); payload != nil {
			result = payload
		}
	})
	if result == nil || result.GetStatus() == "completed" {
		t.Fatalf("attempt against an unavailable Mist must fail, got %v", result)
	}
	for path, want := range map[string]string{served: "served version", served + ".dtsh": "served header"} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("failed attempt changed %s: data=%q err=%v", path, data, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(storage, "processing"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("failed attempt left %s in the processing dir", e.Name())
	}
}

// The finalize push writes into the processing dir, never at the served path,
// so a crash mid-write leaves no truncated file where viewers read.
func TestChapterStagingOutputIsOutsideServedPath(t *testing.T) {
	storage := t.TempDir()
	staged := chapterStagingOutputPath(filepath.Join(storage, "processing"), "artifact", "job/../1")
	if filepath.Dir(staged) != filepath.Join(storage, "processing") {
		t.Fatalf("staged output %s escapes the processing dir", staged)
	}
	if filepath.Ext(staged) != ".mkv" {
		t.Fatalf("staged output %s must keep the .mkv extension Mist muxes by", staged)
	}
	if staged == chapterStagingOutputPath(filepath.Join(storage, "processing"), "artifact", "job-2") {
		t.Fatal("two attempts share one staged output")
	}
}

// Publishing swaps the new version in by rename and drops the headers that
// describe the previous bytes.
func TestPublishChapterOutputReplacesServedVersion(t *testing.T) {
	storage := t.TempDir()
	vodDir := filepath.Join(storage, "vod")
	procDir := filepath.Join(storage, "processing")
	for _, dir := range []string{vodDir, procDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	served := filepath.Join(vodDir, "a.mkv")
	staged := filepath.Join(procDir, "a.job.mkv")
	for path, data := range map[string]string{served: "old", served + ".dtsh": "old header", served + ".gop": "old gop", staged: "new"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := publishChapterOutput(staged, served); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(served); err != nil || string(data) != "new" {
		t.Fatalf("served file after publish: data=%q err=%v", data, err)
	}
	for _, gone := range []string{staged, served + ".dtsh", served + ".gop"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s survived publish: %v", gone, err)
		}
	}
}

// A staged output left by an attempt that stopped mid-write is removed by the
// next attempt for the same artifact; other artifacts' files stay.
func TestRemoveStaleChapterStagingOutputs(t *testing.T) {
	procDir := t.TempDir()
	stale := chapterStagingOutputPath(procDir, "artifact", "crashed-job")
	other := chapterStagingOutputPath(procDir, "artifact-2", "running-job")
	manifest := filepath.Join(procDir, "artifact.m3u8")
	for _, path := range []string{stale, other, manifest} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeStaleChapterStagingOutputs(logrus.NewEntry(logrus.New()), procDir, "artifact")
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale staged output survived: %v", err)
	}
	for _, kept := range []string{other, manifest} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s was removed: %v", kept, err)
		}
	}
}
