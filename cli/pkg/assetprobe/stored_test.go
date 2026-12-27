package assetprobe

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The stored file is read straight from storage: its header and its last
// bytes must hold media up to the duration the recording covers, whatever
// viewer routing answers.
func TestStoredMediaEndDetectsATruncatedFile(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required for generating fixture media")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is required for reading fixture timestamps")
	}
	dir := t.TempDir()
	runFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=frequency=440",
		"-t", "60", "-g", "50", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", filepath.Join(dir, "full.mkv"))
	runFixtureFFmpeg(t, ffmpeg, "-i", filepath.Join(dir, "full.mkv"), "-t", "30", "-c", "copy", filepath.Join(dir, "short.mkv"))
	runFixtureFFmpeg(t, ffmpeg, "-i", filepath.Join(dir, "full.mkv"), "-c", "copy", "-f", "mpegts", filepath.Join(dir, "full.ts"))
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer server.Close()
	size := func(name string) int64 {
		info, statErr := os.Stat(filepath.Join(dir, name))
		if statErr != nil {
			t.Fatal(statErr)
		}
		return info.Size()
	}
	for _, name := range []string{"full.mkv", "full.ts"} {
		if step := StoredMediaEnd(t.Context(), server.URL+"/"+name, size(name), 60, nil, ffprobe); step.Error != "" || step.ObservedSeconds == nil || *step.ObservedSeconds < 59 {
			t.Errorf("complete %s: %+v", name, step)
		}
	}
	step := StoredMediaEnd(t.Context(), server.URL+"/short.mkv", size("short.mkv"), 60, nil, ffprobe)
	if !strings.Contains(step.Error, "ends at") || step.ObservedSeconds == nil || *step.ObservedSeconds > 31 {
		t.Fatalf("truncated file: %+v", step)
	}
	if step := StoredMediaEnd(t.Context(), server.URL+"/short.mkv", size("short.mkv"), 0, nil, ffprobe); step.Error != "" || !strings.Contains(step.Detail, "no expected duration") {
		t.Fatalf("without an expected duration the step reports the end only: %+v", step)
	}
}

// A repair may publish less media than the recording covered. While that
// restore is in effect the stored file is held to the duration the restore
// published, and reports the restore, so the deliberate cut is no truncation;
// a restored file that ends before that duration still is one, even within
// the grace a recording's partial last segment gets.
func TestStoredMediaEndHoldsRestoredMediaToTheRestoredDuration(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required for generating fixture media")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is required for reading fixture timestamps")
	}
	dir := t.TempDir()
	runFixtureFFmpeg(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=frequency=440",
		"-t", "30", "-g", "50", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", filepath.Join(dir, "restored.mkv"))
	runFixtureFFmpeg(t, ffmpeg, "-i", filepath.Join(dir, "restored.mkv"), "-t", "25", "-c", "copy", filepath.Join(dir, "truncated.mkv"))
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer server.Close()
	size := func(name string) int64 {
		info, statErr := os.Stat(filepath.Join(dir, name))
		if statErr != nil {
			t.Fatal(statErr)
		}
		return info.Size()
	}
	restore := &Restore{CommittedAt: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), OperatorID: "op-1", RestoredSeconds: 30, OriginalSeconds: 60}

	step := StoredMediaEnd(t.Context(), server.URL+"/restored.mkv", size("restored.mkv"), 60, restore, ffprobe)
	if step.Error != "" || step.OperatorRestore != restore || step.RequestedSeconds == nil || *step.RequestedSeconds != 30 {
		t.Fatalf("the deliberately shorter restore: %+v", step)
	}
	for _, want := range []string{"op-1", "restored 30.00s of the original 60.00s", "2026-12-28T10:00:00Z"} {
		if !strings.Contains(step.Detail, want) {
			t.Fatalf("detail %q does not report %q", step.Detail, want)
		}
	}

	step = StoredMediaEnd(t.Context(), server.URL+"/truncated.mkv", size("truncated.mkv"), 60, restore, ffprobe)
	if !strings.Contains(step.Error, "of the restored 30.00s") || step.OperatorRestore != restore || step.ObservedSeconds == nil || *step.ObservedSeconds > 26 {
		t.Fatalf("restored media that ends early: %+v", step)
	}

	if step = StoredMediaEnd(t.Context(), server.URL+"/restored.mkv", size("restored.mkv"), 60, &Restore{OperatorID: "op-1"}, ffprobe); !strings.Contains(step.Error, "of the expected 60.00s") {
		t.Fatalf("a restore that stated no duration is held to the recording: %+v", step)
	}
}
