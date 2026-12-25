package assetprobe

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
		if step := StoredMediaEnd(t.Context(), server.URL+"/"+name, size(name), 60, ffprobe); step.Error != "" || step.ObservedSeconds == nil || *step.ObservedSeconds < 59 {
			t.Errorf("complete %s: %+v", name, step)
		}
	}
	step := StoredMediaEnd(t.Context(), server.URL+"/short.mkv", size("short.mkv"), 60, ffprobe)
	if !strings.Contains(step.Error, "ends at") || step.ObservedSeconds == nil || *step.ObservedSeconds > 31 {
		t.Fatalf("truncated file: %+v", step)
	}
	if step := StoredMediaEnd(t.Context(), server.URL+"/short.mkv", size("short.mkv"), 0, ffprobe); step.Error != "" || !strings.Contains(step.Detail, "no expected duration") {
		t.Fatalf("without an expected duration the step reports the end only: %+v", step)
	}
}
