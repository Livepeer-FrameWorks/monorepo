package handlers

import (
	"context"
	"errors"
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

func TestChapterDeleteFencesLatePublication(t *testing.T) {
	h := setupDeleteHandlers(t)
	const hash = "abc00000000000000000000000000002"
	ctx, release := nodeArtifactDeletions.trackWork(context.Background(), hash)
	defer release()
	served := filepath.Join(h.storagePath, "vod", hash+".mkv")
	staged := processingStagingOutputPath(filepath.Join(h.storagePath, "processing"), hash, processingStagingKindFinalize, "job")
	for _, path := range []string{served, staged} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("media"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.DeleteVOD(hash); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(context.Cause(ctx), errArtifactDeletedOnNode) {
		t.Fatal("in-flight work survived deletion")
	}
	if err := publishProcessedOutput(ctx, staged, served, nil); !errors.Is(err, errArtifactDeletedOnNode) {
		t.Errorf("late publication after delete returned %v, want deletion", err)
	}
	if err := copyProcessedOutputBeside(ctx, staged, served); !errors.Is(err, errArtifactDeletedOnNode) {
		t.Errorf("cross-device publication after delete returned %v, want deletion", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(served), "."+filepath.Base(served)+".publishing")); !os.IsNotExist(err) {
		t.Errorf("canceled copy left its scratch file: %v", err)
	}
	if _, err := os.Stat(served); !os.IsNotExist(err) {
		t.Errorf("chapter reappeared after DeleteVOD: %v", err)
	}
	late, releaseLate := nodeArtifactDeletions.trackWork(context.Background(), hash)
	defer releaseLate()
	if !errors.Is(context.Cause(late), errArtifactDeletedOnNode) {
		t.Error("work arriving after deletion was admitted")
	}

	job := NewProcessingJobHandler(logrus.New(), "", h.storagePath, t.TempDir())
	req := &ipcpb.ProcessingJobRequest{
		JobId: "late-job", ArtifactHash: hash, SourceChapterId: "deleted-chapter",
		DeadlineUnixMs: time.Now().Add(time.Minute).UnixMilli(),
		SourceSegments: []*ipcpb.DVRChapterSegmentRef{{SegmentName: "first.ts"}},
	}
	var result *ipcpb.ProcessingJobResult
	job.handleChapterFinalize(req, func(msg *ipcpb.ControlMessage) {
		result = msg.GetProcessingJobResult()
	})
	if result.GetStatus() != "failed" || result.GetError() != errArtifactDeletedOnNode.Error() {
		t.Errorf("late finalize dispatch result = %v", result)
	}
}

func TestChapterDeleteRejectsLateThumbnail(t *testing.T) {
	setupTriggerTest(t, "tenant-mode")
	h := setupDeleteHandlers(t)
	const hash = "abc00000000000000000000000000001"
	if _, err := h.DeleteVOD(hash); err != nil {
		t.Fatal(err)
	}
	for _, stream := range []string{"processing+" + hash, "processing+" + hash + "2", "live+" + hash} {
		before := lastThumbnailUpdate(stream)
		ctx, rec := newWebhookContext(stream + "\n/thumbs/1.jpg")
		HandleThumbnailUpdated(ctx)
		if rec.Code != http.StatusOK || rec.Body.String() != "OK" {
			t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
		}
		if updated := lastThumbnailUpdate(stream).After(before); updated != (stream != "processing+"+hash) {
			t.Errorf("stream %s thumbnail updated=%t", stream, updated)
		}
	}
}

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
	for _, kind := range []string{processingStagingKindFinalize, processingStagingKindOutput} {
		staged := processingStagingOutputPath(filepath.Join(storage, "processing"), "artifact", kind, "job/../1")
		if filepath.Dir(staged) != filepath.Join(storage, "processing") {
			t.Fatalf("staged output %s escapes the processing dir", staged)
		}
		if filepath.Ext(staged) != ".mkv" {
			t.Fatalf("staged output %s must keep the .mkv extension Mist muxes by", staged)
		}
		if staged == processingStagingOutputPath(filepath.Join(storage, "processing"), "artifact", kind, "job-2") {
			t.Fatal("two attempts share one staged output")
		}
		// A clip's staged source is <hash>.<format> in the same dir.
		if staged == filepath.Join(storage, "processing", "artifact.mkv") {
			t.Fatal("a staged output takes the name of a staged source")
		}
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
	if err := publishProcessedOutput(context.Background(), staged, served, nil); err != nil {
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
	stale := processingStagingOutputPath(procDir, "artifact", processingStagingKindOutput, "crashed-job")
	other := processingStagingOutputPath(procDir, "artifact-2", processingStagingKindOutput, "running-job")
	otherKind := processingStagingOutputPath(procDir, "artifact", processingStagingKindFinalize, "running-job")
	manifest := filepath.Join(procDir, "artifact.m3u8")
	source := filepath.Join(procDir, "artifact.mkv")
	for _, path := range []string{stale, other, otherKind, manifest, source} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeStaleProcessingStagingOutputs(logrus.NewEntry(logrus.New()), procDir, "artifact", processingStagingKindOutput)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale staged output survived: %v", err)
	}
	for _, kept := range []string{other, otherKind, manifest, source} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s was removed: %v", kept, err)
		}
	}
}

// A vod+ input that opened the previous version may still be writing its index
// when the new version is swapped in, and its index would then sit next to the
// new bytes. Publishing stops that input after the swap and only then drops
// the index, so whatever it wrote before it stopped is removed too.
func TestPublishChapterOutputStopsIndexersOfThePreviousVersion(t *testing.T) {
	storage := t.TempDir()
	served := filepath.Join(storage, "a.mkv")
	staged := filepath.Join(storage, "a.job.mkv")
	for path, data := range map[string]string{served: "old", staged: "new"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stopped := false
	stop := func() {
		if data, _ := os.ReadFile(served); string(data) != "new" {
			t.Errorf("indexers stopped before the new version was served (served=%q)", data)
		}
		// The previous version's input finished its index just before it stopped.
		if err := os.WriteFile(served+".dtsh", []byte("previous version header"), 0o600); err != nil {
			t.Fatal(err)
		}
		stopped = true
	}
	if err := publishProcessedOutput(context.Background(), staged, served, stop); err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("publishing did not stop the inputs reading the previous version")
	}
	if _, err := os.Stat(served + ".dtsh"); !os.IsNotExist(err) {
		t.Fatalf("the previous version's index survived the publish: %v", err)
	}
}
