package relay

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/admission"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func secondVersionDtshBytes() []byte {
	return dtscHeaderPacket(packedObject(
		packedMember("version", packedInt(2)),
		packedMember("tracks", packedObject(
			packedMember("2", packedObject(
				packedMember("type", packedString("audio")),
			)),
		)),
	))
}

func bindingRelay(t *testing.T, resolver Resolver) (*httptest.Server, string) {
	t.Helper()
	base := t.TempDir()
	ts := mount(t, New(Options{
		BasePath:  base,
		Admitter:  &fakeAdmitter{decision: admission.CacheToDisk},
		Resolver:  resolver,
		BlockSize: 8,
	}))
	t.Cleanup(ts.Close)
	return ts, base
}

// A node cached a chapter's index and blocks from the stored object of its
// previous version. After the chapter is finalized again, the artifact
// resolves to another object; the cached index describes the previous bytes
// and must not be handed to Mist with the new ones.
func TestColdSidecarOfASupersededObjectIsNotServed(t *testing.T) {
	previousMedia := []byte("PREVIOUS-VERSION-MEDIA")
	currentMedia := []byte("CURRENT-VERSION-MEDIA-LONGER")
	store := &objectStore{objects: map[string][]byte{
		"vod/h.mkv.att-2":      currentMedia,
		"vod/h.mkv.dtsh.att-2": secondVersionDtshBytes(),
	}}
	up := httptest.NewServer(store)
	defer up.Close()
	current := storedObject(up.URL, "vod/h.mkv.att-2", len(currentMedia))
	current.DtshPresignedGet = up.URL + "/vod/h.mkv.dtsh.att-2?sig=s"
	ts, base := bindingRelay(t, &extResolver{byExt: map[string][]*ResolveResult{".mkv": {current}}})

	mediaPath := filepath.Join(base, "vod", "h.mkv")
	if err := os.MkdirAll(filepath.Dir(mediaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath+".dtsh", validDtshBytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	previous := storedObject(up.URL, "vod/h.mkv.att-1", len(previousMedia))
	if err := os.MkdirAll(mediaPath+".blocks", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := NewBlockStore(mediaPath, 8).SaveMeta(&BlockMeta{
		AssetHash: "h", TotalSize: int64(len(previousMedia)), BlockSize: 8, Ext: ".mkv", Object: previous.objectIdentity(),
	}); err != nil {
		t.Fatal(err)
	}

	status, _, body, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv.dtsh")
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || !bytes.Equal(body, secondVersionDtshBytes()) {
		t.Fatalf("sidecar status %d, previous version's index served: %t; want 200 with the current object's index",
			status, bytes.Equal(body, validDtshBytes()))
	}
	if cached, _ := os.ReadFile(mediaPath + ".dtsh"); !bytes.Equal(cached, secondVersionDtshBytes()) {
		t.Fatal("the node still caches the previous version's index")
	}
}

// The cached index of the object the node's blocks came from stays in use:
// only a resolution that names another object retires it.
func TestColdSidecarOfTheCurrentObjectIsServed(t *testing.T) {
	media := []byte("CURRENT-VERSION-MEDIA-LONGER")
	store := &objectStore{objects: map[string][]byte{"vod/h.mkv.att-2": media}}
	up := httptest.NewServer(store)
	defer up.Close()
	current := storedObject(up.URL, "vod/h.mkv.att-2", len(media))
	current.DtshPresignedGet = up.URL + "/vod/h.mkv.dtsh.att-2?sig=s"
	ts, base := bindingRelay(t, &extResolver{byExt: map[string][]*ResolveResult{".mkv": {current}}})

	mediaPath := filepath.Join(base, "vod", "h.mkv")
	if err := os.MkdirAll(mediaPath+".blocks", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath+".dtsh", validDtshBytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := NewBlockStore(mediaPath, 8).SaveMeta(&BlockMeta{
		AssetHash: "h", TotalSize: int64(len(media)), BlockSize: 8, Ext: ".mkv", Object: current.objectIdentity(),
	}); err != nil {
		t.Fatal(err)
	}
	status, _, body, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv.dtsh")
	if err != nil || status != http.StatusOK || !bytes.Equal(body, validDtshBytes()) {
		t.Fatalf("sidecar status %d err %v, want the cached index", status, err)
	}
}

// A node's own media file was replaced (a chapter finalized again) after its
// index was written. The index is older than the bytes it would describe, so
// it is retired and Mist is not handed it with the new file.
func TestWarmSidecarOlderThanItsMediaIsNotServed(t *testing.T) {
	ts, base := bindingRelay(t, &extResolver{byExt: map[string][]*ResolveResult{
		".mkv": {{State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING}},
	}})
	mediaPath := filepath.Join(base, "vod", "h.mkv")
	if err := os.MkdirAll(filepath.Dir(mediaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath+".dtsh", validDtshBytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath, []byte("NEW-VERSION"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(mediaPath+".dtsh", old, old); err != nil {
		t.Fatal(err)
	}

	status, _, body, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv.dtsh")
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("sidecar status %d body %d bytes, want 404 so Mist indexes the current file", status, len(body))
	}
	if _, err := os.Stat(mediaPath + ".dtsh"); !os.IsNotExist(err) {
		t.Fatalf("stale index still on disk: %v", err)
	}
}

// An index written after its media file is the file's index and is served.
func TestWarmSidecarNewerThanItsMediaIsServed(t *testing.T) {
	ts, base := bindingRelay(t, &extResolver{})
	mediaPath := filepath.Join(base, "vod", "h.mkv")
	if err := os.MkdirAll(filepath.Dir(mediaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath, []byte("MEDIA"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(mediaPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath+".dtsh", validDtshBytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	status, _, body, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv.dtsh")
	if err != nil || status != http.StatusOK || !bytes.Equal(body, validDtshBytes()) {
		t.Fatalf("sidecar status %d err %v, want the local index", status, err)
	}
}

// A chapter finalized again writes its new media file on the finalizing node
// and boots the asset to index it, before Foghorn has recorded the new version.
// The resolution still names the previous version's stored object and index.
// That index describes other bytes: Mist must index the node's own file.
func TestColdSidecarOfAnotherSizeIsNotServedForTheNodesOwnMediaFile(t *testing.T) {
	previousMedia := []byte("PREVIOUS-VERSION-MEDIA")
	store := &objectStore{objects: map[string][]byte{
		"vod/h.mkv.att-1":      previousMedia,
		"vod/h.mkv.dtsh.att-1": secondVersionDtshBytes(),
	}}
	up := httptest.NewServer(store)
	defer up.Close()
	previous := storedObject(up.URL, "vod/h.mkv.att-1", len(previousMedia))
	previous.DtshPresignedGet = up.URL + "/vod/h.mkv.dtsh.att-1?sig=s"
	base := t.TempDir()
	s := New(Options{BasePath: base, Admitter: &fakeAdmitter{decision: admission.CacheToDisk},
		Resolver: &extResolver{byExt: map[string][]*ResolveResult{".mkv": {previous}}}, BlockSize: 8})
	ts := mount(t, s)
	t.Cleanup(ts.Close)

	mediaPath := filepath.Join(base, "vod", "h.mkv")
	if err := os.MkdirAll(filepath.Dir(mediaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	newMedia := []byte("NEW-VERSION-MEDIA-OF-ANOTHER-LENGTH")
	// The finalize publishes the file as this node's new version.
	s.NoteProducedVersion(mediaPath, uint64(len(newMedia)))
	if err := os.WriteFile(mediaPath, newMedia, 0o644); err != nil {
		t.Fatal(err)
	}

	status, _, body, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv.dtsh")
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("sidecar status %d, previous version's index served: %t; want 404 so Mist indexes the node's own file",
			status, bytes.Equal(body, secondVersionDtshBytes()))
	}
	if _, err := os.Stat(mediaPath + ".dtsh"); !os.IsNotExist(err) {
		t.Fatalf("the previous version's index was cached next to the new media file: %v", err)
	}
}

// A node holding a whole copy of the stored object uses the stored index.
func TestColdSidecarOfTheSameSizeIsServedForTheNodesOwnMediaFile(t *testing.T) {
	media := []byte("STORED-MEDIA-BYTES")
	store := &objectStore{objects: map[string][]byte{
		"vod/h.mkv.att-1":      media,
		"vod/h.mkv.dtsh.att-1": secondVersionDtshBytes(),
	}}
	up := httptest.NewServer(store)
	defer up.Close()
	stored := storedObject(up.URL, "vod/h.mkv.att-1", len(media))
	stored.DtshPresignedGet = up.URL + "/vod/h.mkv.dtsh.att-1?sig=s"
	ts, base := bindingRelay(t, &extResolver{byExt: map[string][]*ResolveResult{".mkv": {stored}}})

	mediaPath := filepath.Join(base, "vod", "h.mkv")
	if err := os.MkdirAll(filepath.Dir(mediaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath, media, 0o644); err != nil {
		t.Fatal(err)
	}
	status, _, body, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv.dtsh")
	if err != nil || status != http.StatusOK || !bytes.Equal(body, secondVersionDtshBytes()) {
		t.Fatalf("sidecar status %d err %v, want the stored index", status, err)
	}
}

// A forced index rebuild drops the relay's resolution of the asset, which may
// still name the index being replaced; the next request resolves it again.
func TestForgetResolutionsMakesTheNextRequestResolveAgain(t *testing.T) {
	resolver := &fakeResolver{out: map[string]*ResolveResult{"vod/h": {State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING, URLTTLSeconds: 3600, cachedAt: time.Now()}}}
	s := newTestServer(t, t.TempDir(), admission.CacheToDisk, resolver, nil)
	ts := mount(t, s)
	defer ts.Close()
	request := func() {
		t.Helper()
		if _, _, _, err := mistSidecarRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv.dtsh"); err != nil {
			t.Fatal(err)
		}
	}
	request()
	request()
	if resolver.calls != 1 {
		t.Fatalf("resolver calls = %d, want 1: the resolution is cached", resolver.calls)
	}
	s.ForgetResolutions("vod", "h")
	request()
	if resolver.calls != 2 {
		t.Fatalf("resolver calls = %d, want 2: the forgotten resolution was used again", resolver.calls)
	}
}
