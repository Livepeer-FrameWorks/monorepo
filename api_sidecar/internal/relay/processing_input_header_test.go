package relay

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"frameworks/api_sidecar/internal/admission"
)

// sourceIndex is an index of a video and an audio track spanning firstMs to
// lastMs, and a metadata track that runs past both.
func sourceIndex(firstMs, lastMs uint64) []byte {
	track := func(kind string, first, last uint64) []byte {
		return packedObject(
			packedMember("type", packedString(kind)),
			packedMember("firstms", packedInt(first)),
			packedMember("lastms", packedInt(last)),
		)
	}
	return dtscHeaderPacket(packedObject(
		packedMember("version", packedInt(1)),
		packedMember("tracks", packedObject(
			packedMember("1", track("video", firstMs, lastMs)),
			packedMember("2", track("audio", firstMs+20, lastMs-20)),
			packedMember("3", track("meta", 0, lastMs+90000)),
		)),
	))
}

func requireHeaderSpan(t *testing.T, hash string, want int64) {
	t.Helper()
	got, ok := ProcessingInputHeaderSpanMs(hash)
	if want == 0 {
		if ok {
			t.Fatalf("span %dms recorded for %s, want none", got, hash)
		}
		return
	}
	if !ok || got != want {
		t.Fatalf("span = %d (recorded %v), want %d", got, ok, want)
	}
}

// Whichever way MistServer gets a processing input's index through the relay
// (the node's own copy, the stored one, or the one it generated and wrote
// back), the relay records the media span the source's header states.
func TestProcessingInputIndexSpanIsRecorded(t *testing.T) {
	t.Run("stored index", func(t *testing.T) {
		const hash = "headerstored"
		t.Cleanup(func() { ForgetProcessingInputHeader(hash) })
		ts := sidecarRelay(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(sourceIndex(1000, 61000)) })
		if status, _, _, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/upload/"+hash+".mp4.dtsh"); err != nil || status != http.StatusOK {
			t.Fatalf("GET = %d, %v", status, err)
		}
		requireHeaderSpan(t, hash, 60000)
	})
	t.Run("local index", func(t *testing.T) {
		const hash = "headerlocal"
		t.Cleanup(func() { ForgetProcessingInputHeader(hash) })
		base := t.TempDir()
		if err := os.MkdirAll(filepath.Join(base, "upload"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "upload", hash+".mp4.dtsh"), sourceIndex(0, 45000), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := mount(t, newTestServer(t, base, admission.CacheToDisk, &fakeResolver{}, nil))
		t.Cleanup(ts.Close)
		if status, _, _, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/upload/"+hash+".mp4.dtsh"); err != nil || status != http.StatusOK {
			t.Fatalf("GET = %d, %v", status, err)
		}
		requireHeaderSpan(t, hash, 45000)
	})
	t.Run("playback index", func(t *testing.T) {
		const hash = "headerplayback"
		t.Cleanup(func() { ForgetProcessingInputHeader(hash) })
		ts := sidecarRelay(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(sourceIndex(0, 30000)) })
		if status, _, _, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/"+hash+".mkv.dtsh"); err != nil || status != http.StatusOK {
			t.Fatalf("GET = %d, %v", status, err)
		}
		requireHeaderSpan(t, hash, 0)
	})
}

// An index without an audio or video span leaves the recorded span as it was.
func TestProcessingInputIndexWithoutMediaKeepsSpan(t *testing.T) {
	const hash = "headernomedia"
	t.Cleanup(func() { ForgetProcessingInputHeader(hash) })
	noteProcessingInputHeaderBytes("upload", hash, sourceIndex(0, 20000))
	noteProcessingInputHeaderBytes("upload", hash, validDtshBytes())
	requireHeaderSpan(t, hash, 20000)
}
