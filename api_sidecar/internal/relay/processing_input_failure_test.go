package relay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/admission"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func serveProcessingInput(t *testing.T, hash string, upstream http.HandlerFunc, method string, readerTimeout time.Duration) int {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	resolver := &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: {
		State:             ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		MediaPresignedURL: up.URL + "/" + hash,
		ExpectedSizeBytes: 4096,
		URLTTLSeconds:     60,
	}}}
	ts := mount(t, newTestServer(t, t.TempDir(), admission.CacheToDisk, resolver, nil))
	t.Cleanup(ts.Close)
	TakeProcessingInputFailure(hash)
	t.Cleanup(func() { TakeProcessingInputFailure(hash) })

	req, err := http.NewRequestWithContext(context.Background(), method, ts.URL+"/internal/artifact/upload/"+hash+".mp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "MistServer/test")
	resp, err := (&http.Client{Timeout: readerTimeout}).Do(req)
	if err != nil {
		// The reader gave up; the relay notes the failure once its upstream
		// request observes the hang-up.
		time.Sleep(100 * time.Millisecond)
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// The relay keeps, per processing input, the upstream failure that kept Mist
// from reading it: a storage server error is answered as retry-later and
// noted, a missing object stays a 404 and is not a storage stall.
func TestProcessingInputUpstreamFailuresAreNotedAndAnswered(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		status := serveProcessingInput(t, "busyinput", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}, method, 5*time.Second)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("%s: storage 503 answered as %d, want 503", method, status)
		}
		if _, ok := TakeProcessingInputFailure("busyinput"); !ok {
			t.Fatalf("%s: a storage 503 must be noted for the processing job", method)
		}

		status = serveProcessingInput(t, "goneinput", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}, method, 5*time.Second)
		if status != http.StatusNotFound {
			t.Fatalf("%s: missing object answered as %d, want 404", method, status)
		}
		if reason, ok := TakeProcessingInputFailure("goneinput"); ok {
			t.Fatalf("%s: a missing object is not a storage stall, noted %q", method, reason)
		}

		if status := serveProcessingInput(t, "stalledinput", func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, method, processingInputReaderPatience+500*time.Millisecond); status != 0 {
			t.Fatalf("%s: a stalled upstream answered %d", method, status)
		}
		if reason, ok := TakeProcessingInputFailure("stalledinput"); !ok || reason != errUpstreamNoAnswer.Error() {
			t.Fatalf("%s: stalled upstream noted %q (%v), want %q", method, reason, ok, errUpstreamNoAnswer)
		}
	}
}

// A source whose upstream declares fewer bytes than its catalog size (an
// upload stored as 2 bytes against a declared size of 4096) cannot get longer
// on a retry. The relay answers it as a bad source and does not note it as a
// storage stall, so the processing job fails instead of retrying for its whole
// stall window.
func TestProcessingInputShortSourceIsNotAStall(t *testing.T) {
	const hash = "shortinput"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-1/2")
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("ab"))
	}))
	t.Cleanup(up.Close)
	resolver := &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: {
		State:             ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		MediaPresignedURL: up.URL + "/" + hash,
		ExpectedSizeBytes: 4096,
		URLTTLSeconds:     60,
	}}}
	ts := mount(t, newTestServer(t, t.TempDir(), admission.CacheToDisk, resolver, nil))
	t.Cleanup(ts.Close)
	TakeProcessingInputFailure(hash)
	TakeProcessingInputDefect(hash)
	t.Cleanup(func() {
		TakeProcessingInputFailure(hash)
		TakeProcessingInputDefect(hash)
	})

	// Mist reads the input in ranges; this one lies past the two stored bytes.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/internal/artifact/upload/"+hash+".mp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", "MistServer/test")
	req.Header.Set("Range", "bytes=100-200")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if reason, ok := TakeProcessingInputFailure(hash); ok {
		t.Fatalf("a source shorter than its catalog size is not a storage stall, noted %q", reason)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("short source answered %d, want 502", resp.StatusCode)
	}
	if reason, ok := TakeProcessingInputDefect(hash); !ok || !strings.Contains(reason, "shorter than its catalog size") {
		t.Fatalf("short source defect noted %q (%v), want the catalog size mismatch", reason, ok)
	}
}

// An import source that answers 404 after 12 s, read once by Mist, which gives
// up at 5 s: the size probe that outlived the read notes the 404 for the
// processing job as it arrives, with no reader left to answer it to.
func TestProcessingInputSlowMissingSourceNotedAfterReaderLeft(t *testing.T) {
	up, hits := slowMissingSource(t, 12*time.Second)
	const hash = "importslownote"
	ts := slowMissingImport(t, up, hash)
	TakeProcessingInputUnavailable(hash)
	t.Cleanup(func() { TakeProcessingInputUnavailable(hash) })

	started := time.Now()
	if status := mistRead(t, ts.URL+"/internal/artifact/upload/"+hash+".mp4"); status != 0 {
		t.Fatalf("the 5 s read answered %d before the source did", status)
	}
	var status string
	for ok := false; !ok && time.Since(started) < 20*time.Second; {
		time.Sleep(100 * time.Millisecond)
		status, ok = TakeProcessingInputUnavailable(hash)
	}
	elapsed := time.Since(started)
	if status != "404 Not Found" || elapsed > 14*time.Second {
		t.Fatalf("noted %q after %s; want the source's 404 within ~12 s", status, elapsed.Round(time.Second))
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("source got %d requests; want the one probe", n)
	}
}

// processingInputRelay serves hash, size bytes long, as a processing input
// from up in blocks of blockSize.
func processingInputRelay(t *testing.T, up *stallUpstream, hash string, size, blockSize int64) *httptest.Server {
	t.Helper()
	resolver := &fakeResolver{out: map[string]*ResolveResult{"upload/" + hash: {
		State:             ipcpb.AssetState_ASSET_STATE_PLAYABLE,
		MediaPresignedURL: up.srv.URL + "/" + hash,
		ExpectedSizeBytes: uint64(size),
		URLTTLSeconds:     60,
	}}}
	s := newTestServer(t, t.TempDir(), admission.CacheToDisk, resolver, nil)
	s.blockSize = blockSize
	ts := mount(t, s)
	t.Cleanup(ts.Close)
	TakeProcessingInputFailure(hash)
	t.Cleanup(func() { TakeProcessingInputFailure(hash) })
	return ts
}

// Storage that goes silent in the middle of a processing input is noted like
// storage that never answered, although Mist already got bytes of the response:
// once when the relay gives the upstream up, once when Mist hangs up first.
func TestProcessingInputMidBodyStallIsNoted(t *testing.T) {
	const size, sent = 64 * 1024, 16 * 1024
	body := patternBody(size)
	silentAfterFirst := func(n int, _ *http.Request) int {
		if n == 1 {
			return sent
		}
		return 0
	}
	t.Run("relay gives up", func(t *testing.T) {
		bounds := testUpstreamBounds
		bounds.responseHeader = 300 * time.Millisecond
		withUpstreamBounds(t, bounds)
		ts := processingInputRelay(t, newStallUpstream(t, body, silentAfterFirst), "midgiveup", size, size)
		got, _, _, err := getWithin(t, ts.URL+"/internal/artifact/upload/midgiveup.mp4", "bytes=0-", 30*time.Second)
		if err == nil || len(got) != sent {
			t.Fatalf("read %d bytes, err %v; want the %d bytes sent before the stall and an error", len(got), err, sent)
		}
		if _, ok := TakeProcessingInputFailure("midgiveup"); !ok {
			t.Fatal("a source that failed mid-body was not noted for the processing job")
		}
	})
	t.Run("Mist hangs up", func(t *testing.T) {
		ts := processingInputRelay(t, newStallUpstream(t, body, silentAfterFirst), "midhangup", size, size)
		got, _, _, err := getWithin(t, ts.URL+"/internal/artifact/upload/midhangup.mp4", "bytes=0-", processingInputReaderPatience+500*time.Millisecond)
		if err == nil || len(got) != sent {
			t.Fatalf("read %d bytes, err %v; want the %d bytes sent before the stall and a timeout", len(got), err, sent)
		}
		time.Sleep(100 * time.Millisecond)
		if reason, ok := TakeProcessingInputFailure("midhangup"); !ok || reason != errUpstreamNoAnswer.Error() {
			t.Fatalf("noted %q (%v), want %q", reason, ok, errUpstreamNoAnswer)
		}
	})
}

// Storage that goes silent while Mist still waits for the next byte is noted
// once Mist's read timeout has passed, while the read is still open and the
// relay's own upstream attempt keeps waiting: Mist may give the silent source
// up and end its stream as finished before that attempt runs out.
func TestProcessingInputSilenceIsNotedWhileTheReadIsOpen(t *testing.T) {
	const size, sent = 64 * 1024, 16 * 1024
	bounds := testUpstreamBounds
	bounds.responseHeader = 20 * time.Second
	withUpstreamBounds(t, bounds)
	ts := processingInputRelay(t, newStallUpstream(t, patternBody(size), func(n int, _ *http.Request) int {
		if n == 1 {
			return sent
		}
		return 0
	}), "silentopen", size, size)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _, _, _ = getWithin(t, ts.URL+"/internal/artifact/upload/silentopen.mp4", "bytes=0-", 3*mistSourceReadTimeout)
	}()
	deadline := time.Now().Add(mistSourceReadTimeout + 2*time.Second)
	for !ProcessingInputFailing("silentopen") {
		select {
		case <-readDone:
			t.Fatal("the read ended before the relay noted its silent source")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no failure noted %s into an open read of a silent source", mistSourceReadTimeout+2*time.Second)
		}
		time.Sleep(50 * time.Millisecond)
	}
	<-readDone
}

// A reader that stops reading a response storage delivers in full, as Mist
// does with the rest of an open-ended range it does not need yet, keeps the
// relay's write waiting on itself: that is no silence of the source.
func TestProcessingInputSlowReaderIsNotASilentSource(t *testing.T) {
	const size = 64 << 20
	ts := processingInputRelay(t, newStallUpstream(t, patternBody(size), func(int, *http.Request) int { return -1 }), "slowreader", size, size)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/internal/artifact/upload/slowreader.mp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(mistSourceReadTimeout + 2*time.Second)
	for time.Now().Before(deadline) {
		if ProcessingInputFailing("slowreader") {
			t.Fatal("a reader that paused reading a source storage delivered was noted as a silent source")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A reader that closes a response it is being served, as Mist does to read
// elsewhere in the file, says nothing about storage.
func TestProcessingInputReaderLeavingEarlyIsNotAStall(t *testing.T) {
	const size, sent = 64 * 1024, 16 * 1024
	ts := processingInputRelay(t, newStallUpstream(t, patternBody(size), func(int, *http.Request) int { return sent }), "seekaway", size, size)
	if _, _, _, err := getWithin(t, ts.URL+"/internal/artifact/upload/seekaway.mp4", "bytes=0-", 300*time.Millisecond); err == nil {
		t.Fatal("the read of a silent source succeeded")
	}
	time.Sleep(100 * time.Millisecond)
	if reason, ok := TakeProcessingInputFailure("seekaway"); ok {
		t.Fatalf("a reader that left after 300 ms was noted as %q", reason)
	}
}

// A noted failure ends when the bytes it was waiting for reach Mist, and only
// then: bytes from elsewhere in the source leave it standing.
func TestProcessingInputFailureEndsWhenItsBytesAreServed(t *testing.T) {
	const block = 16 * 1024
	const size = 4 * block
	down := atomic.Bool{}
	down.Store(true)
	up := newStallUpstream(t, patternBody(size), func(_ int, r *http.Request) int {
		if start, _ := parseTestRange(r, size); down.Load() && start >= 2*block {
			return 0
		}
		return -1
	})
	bounds := testUpstreamBounds
	bounds.responseHeader = 300 * time.Millisecond
	withUpstreamBounds(t, bounds)
	ts := processingInputRelay(t, up, "recovers", size, block)
	url := ts.URL + "/internal/artifact/upload/recovers.mp4"
	read := func(rng string) {
		t.Helper()
		_, _, _, _ = getWithin(t, url, rng, 30*time.Second)
	}
	noted := func() bool {
		_, ok := processingInputFailures.Load("recovers")
		return ok
	}

	read(fmt.Sprintf("bytes=%d-", block))
	if !noted() {
		t.Fatal("the silent third block was not noted")
	}
	read(fmt.Sprintf("bytes=0-%d", block-1))
	if !noted() {
		t.Fatal("serving the first block ended the failure of the third")
	}
	down.Store(false)
	read(fmt.Sprintf("bytes=%d-", 2*block))
	if noted() {
		t.Fatal("the failure outlived the delivery of the bytes it was waiting for")
	}
}
