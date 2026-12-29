package relay

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"frameworks/api_sidecar/internal/admission"
)

// staleCalls records the stale-copy hook's calls.
type staleCalls struct {
	mu    sync.Mutex
	calls []string
	done  chan struct{}
}

func newStaleCalls() *staleCalls { return &staleCalls{done: make(chan struct{}, 8)} }

func (c *staleCalls) hook(kind, hash string, currentSize uint64) {
	c.mu.Lock()
	c.calls = append(c.calls, kind+"/"+hash+"/"+itoa(currentSize))
	c.mu.Unlock()
	c.done <- struct{}{}
}

func (c *staleCalls) wait(t *testing.T) []string {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the stale-copy hook was not called")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

func itoa(v uint64) string { return strconv.FormatUint(v, 10) }

// versionRelay is a relay over dir whose media resolves through resolver.
func versionRelay(t *testing.T, dir string, resolver Resolver) (*Server, *httptest.Server) {
	t.Helper()
	s := New(Options{
		BasePath:  dir,
		Admitter:  &fakeAdmitter{decision: admission.CacheMemoryOnly},
		Resolver:  resolver,
		BlockSize: 8,
	})
	return s, mount(t, s)
}

func writeLocal(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// getBody is the body the relay answers a GET of url with.
func getBody(t *testing.T, url string) string {
	t.Helper()
	resp := relayRequest(t, http.MethodGet, url, "")
	defer resp.Body.Close()
	return readAll(t, resp)
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// stored names the current version in storage and its size, the way Foghorn
// answers a synced chapter.
func stored(storeURL, key string, body []byte) *ResolveResult {
	r := storedObject(storeURL, key, len(body))
	r.CurrentSizeBytes = uint64(len(body))
	return r
}

// A node that missed the drop of a chapter's previous version (prod
// 2026-12-27: edge-us-1 kept a 12.8 s copy of a chapter repaired to 46.8 s)
// must not serve that copy from its disk: Foghorn's answer names the current
// size, and the relay serves the stored current version instead.
func TestWarmCopyOfAReplacedVersionIsNotServed(t *testing.T) {
	previous := []byte("PREVIOUS-12s")
	current := []byte("CURRENT-VERSION-OF-THE-CHAPTER-46s")
	store := &objectStore{objects: map[string][]byte{"vod/h.mkv.att-2": current}}
	up := httptest.NewServer(store)
	defer up.Close()
	dir := t.TempDir()
	writeLocal(t, filepath.Join(dir, "vod", "h.mkv"), previous)
	resolver := &extResolver{byExt: map[string][]*ResolveResult{".mkv": {stored(up.URL, "vod/h.mkv.att-2", current)}}}
	s, ts := versionRelay(t, dir, resolver)
	defer ts.Close()
	stale := newStaleCalls()
	s.SetStaleCopyHandler(stale.hook)

	got := getBody(t, ts.URL+"/internal/artifact/vod/h.mkv")
	if got != string(current) {
		t.Fatalf("served %q, want the current version %q", got, current)
	}
	if calls := stale.wait(t); len(calls) != 1 || calls[0] != "vod/h/"+itoa(uint64(len(current))) {
		t.Fatalf("stale-copy hook calls = %v, want one for vod/h at the current size", calls)
	}
}

// The node that finalizes a chapter again writes the new version and indexes
// it before Foghorn records it: until then Foghorn still names the previous
// size. The node's own new version is served (its index is built from it),
// never the previous one from storage.
func TestWarmCopyTheNodeProducedIsServedBeforeFoghornRecordsIt(t *testing.T) {
	previous := []byte("PREVIOUS-12s")
	produced := []byte("NEW-VERSION-THIS-NODE-FINALIZED-46s")
	store := &objectStore{objects: map[string][]byte{"vod/h.mkv.att-1": previous}}
	up := httptest.NewServer(store)
	defer up.Close()
	dir := t.TempDir()
	local := filepath.Join(dir, "vod", "h.mkv")
	writeLocal(t, local, produced)
	resolver := &extResolver{byExt: map[string][]*ResolveResult{".mkv": {stored(up.URL, "vod/h.mkv.att-1", previous)}}}
	s, ts := versionRelay(t, dir, resolver)
	defer ts.Close()
	s.NoteProducedVersion(local, uint64(len(produced)))

	got := getBody(t, ts.URL+"/internal/artifact/vod/h.mkv")
	if got != string(produced) {
		t.Fatalf("served %q, want the version this node produced %q", got, produced)
	}
}

// Once Foghorn records the new version, the finalizing node is its only
// origin: the answer is SOURCE_MISSING (no other node serves it) and names the
// current size, which is the node's copy.
func TestWarmCopyTheNodeProducedIsServedAfterFoghornRecordsIt(t *testing.T) {
	produced := []byte("NEW-VERSION-THIS-NODE-FINALIZED-46s")
	dir := t.TempDir()
	writeLocal(t, filepath.Join(dir, "vod", "h.mkv"), produced)
	resolver := &extResolver{byExt: map[string][]*ResolveResult{".mkv": {{
		State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING, CurrentSizeBytes: uint64(len(produced)),
	}}}}
	_, ts := versionRelay(t, dir, resolver)
	defer ts.Close()

	resp := relayRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv", "")
	if got := readAll(t, resp); resp.StatusCode != http.StatusOK || got != string(produced) {
		t.Fatalf("status=%d body=%q, want 200 %q", resp.StatusCode, got, produced)
	}
}

// A replace notification names the current size. While Foghorn cannot be
// asked, a copy of another size is still never served.
func TestWarmCopyRefusedAfterTheReplaceNotificationWhileFoghornIsUnreachable(t *testing.T) {
	previous := []byte("PREVIOUS-12s")
	dir := t.TempDir()
	writeLocal(t, filepath.Join(dir, "vod", "h.mkv"), previous)
	resolver := &fakeResolver{err: errors.New("control stream down")}
	s, ts := versionRelay(t, dir, resolver)
	defer ts.Close()
	s.NoteCurrentVersion("vod", "h", 46)

	resp := relayRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv", "")
	if got := readAll(t, resp); got == string(previous) {
		t.Fatalf("status=%d served the previous version %q after the replace notification", resp.StatusCode, got)
	}
}

// With neither an answer from Foghorn nor a notification, nothing says the
// copy is old: it is served, as before.
func TestWarmCopyServedWhenNoVersionIsKnown(t *testing.T) {
	body := []byte("ONLY-COPY")
	dir := t.TempDir()
	writeLocal(t, filepath.Join(dir, "vod", "h.mkv"), body)
	_, ts := versionRelay(t, dir, &fakeResolver{err: errors.New("control stream down")})
	defer ts.Close()

	resp := relayRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv", "")
	if got := readAll(t, resp); resp.StatusCode != http.StatusOK || got != string(body) {
		t.Fatalf("status=%d body=%q, want 200 %q", resp.StatusCode, got, body)
	}
}

// The index next to a previous version's file describes those bytes. Mist
// reads the current media through the relay, so it must get the stored index
// of the current version, not the local one.
func TestIndexNextToAReplacedCopyIsNotServed(t *testing.T) {
	previous := []byte("PREVIOUS-12s")
	current := []byte("CURRENT-VERSION-OF-THE-CHAPTER-46s")
	storedIndex := validDtshBytes()
	localIndex := append(validDtshBytes(), 0) // differs from the stored index
	store := &objectStore{objects: map[string][]byte{"vod/h.mkv.att-2": current, "vod/h.mkv.dtsh.att-2": storedIndex}}
	up := httptest.NewServer(store)
	defer up.Close()
	dir := t.TempDir()
	local := filepath.Join(dir, "vod", "h.mkv")
	writeLocal(t, local, previous)
	writeLocal(t, local+".dtsh", localIndex)
	res := stored(up.URL, "vod/h.mkv.att-2", current)
	res.DtshPresignedGet = up.URL + "/vod/h.mkv.dtsh.att-2?sig=s"
	resolver := &extResolver{byExt: map[string][]*ResolveResult{".mkv": {res}}}
	_, ts := versionRelay(t, dir, resolver)
	defer ts.Close()

	resp := relayRequest(t, http.MethodGet, ts.URL+"/internal/artifact/vod/h.mkv.dtsh", "")
	if got := readAll(t, resp); resp.StatusCode != http.StatusOK || got != string(storedIndex) {
		t.Fatalf("status=%d index=%q, want 200 with the stored index of the current version", resp.StatusCode, got)
	}
}

// A resolution cached before the replace (up to 48 minutes for a synced
// artifact) must not keep deciding which version is current: the version is
// checked against an answer at most versionFreshness old.
func TestWarmCopyIsCheckedAgainstAFreshAnswer(t *testing.T) {
	previous := []byte("PREVIOUS-12s")
	current := []byte("CURRENT-VERSION-OF-THE-CHAPTER-46s")
	store := &objectStore{objects: map[string][]byte{"vod/h.mkv.att-1": previous, "vod/h.mkv.att-2": current}}
	up := httptest.NewServer(store)
	defer up.Close()
	dir := t.TempDir()
	writeLocal(t, filepath.Join(dir, "vod", "h.mkv"), previous)
	resolver := &extResolver{byExt: map[string][]*ResolveResult{".mkv": {
		stored(up.URL, "vod/h.mkv.att-1", previous),
		stored(up.URL, "vod/h.mkv.att-2", current),
	}}}
	_, ts := versionRelay(t, dir, resolver)
	defer ts.Close()
	restore := versionFreshness
	versionFreshness = 20 * time.Millisecond
	defer func() { versionFreshness = restore }()

	if got := getBody(t, ts.URL+"/internal/artifact/vod/h.mkv"); got != string(previous) {
		t.Fatalf("before the replace served %q, want the then-current %q", got, previous)
	}
	time.Sleep(50 * time.Millisecond)
	if got := getBody(t, ts.URL+"/internal/artifact/vod/h.mkv"); got != string(current) {
		t.Fatalf("after the replace served %q, want the current version %q", got, current)
	}
}

// Mist builds an index from the current media it reads through the relay and
// stores it back; next to a previous version's file that index would be
// taken for the file's. The relay refuses to store it there.
func TestIndexStoredNextToAReplacedCopyIsRefused(t *testing.T) {
	previous := []byte("PREVIOUS-12s")
	dir := t.TempDir()
	local := filepath.Join(dir, "vod", "h.mkv")
	writeLocal(t, local, previous)
	resolver := &extResolver{byExt: map[string][]*ResolveResult{".mkv": {{
		State: ipcpb.AssetState_ASSET_STATE_SOURCE_MISSING, CurrentSizeBytes: 46,
	}}}}
	_, ts := versionRelay(t, dir, resolver)
	defer ts.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/internal/artifact/vod/h.mkv.dtsh", bytes.NewReader(validDtshBytes()))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("PUT status=%d, want 409", resp.StatusCode)
	}
	if _, err := os.Stat(local + ".dtsh"); !os.IsNotExist(err) {
		t.Fatalf("index stored next to the previous version (stat err %v)", err)
	}
}
