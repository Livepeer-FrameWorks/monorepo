package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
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
)

type partStore struct {
	mu       sync.Mutex
	parts    map[string][]byte
	attempts map[string]int
	inFlight atomic.Int32
	peak     atomic.Int32
	respond  func(part string, attempt int) int
}

func newPartStore(t *testing.T, respond func(part string, attempt int) int) (*partStore, *httptest.Server) {
	t.Helper()
	store := &partStore{parts: map[string][]byte{}, attempts: map[string]int{}, respond: respond}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := store.inFlight.Add(1)
		defer store.inFlight.Add(-1)
		for peak := store.peak.Load(); now > peak && !store.peak.CompareAndSwap(peak, now); peak = store.peak.Load() {
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || int64(len(body)) != r.ContentLength {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Long enough for every worker to have a part in flight.
		time.Sleep(20 * time.Millisecond)
		part := strings.TrimPrefix(r.URL.Path, "/")
		store.mu.Lock()
		defer store.mu.Unlock()
		store.attempts[part]++
		if code := store.respond(part, store.attempts[part]); code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		store.parts[part] = body
	}))
	t.Cleanup(server.Close)
	return store, server
}

func writePartSource(t *testing.T, size int) (string, []byte) {
	t.Helper()
	content := make([]byte, size)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "source.mkv")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, content
}

func partURLs(base string, count int) []string {
	urls := make([]string, count)
	for i := range urls {
		urls[i] = base + "/" + string(rune('a'+i)) + "?X-Amz-Signature=secret"
	}
	return urls
}

func TestUploadFilePartsSendsEachSliceAndRetriesOnlyTheFailedPart(t *testing.T) {
	const partSize = 64 << 10
	path, content := writePartSource(t, 9*partSize+123)
	store, server := newPartStore(t, func(part string, attempt int) int {
		if part == "c" && attempt == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	})
	var progress []int64
	err := NewPresignedClient(logging.NewLogger()).UploadFileParts(context.Background(), partURLs(server.URL, 10), path, int64(len(content)), partSize,
		func(done int64) { progress = append(progress, done) })
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	for i := range 10 {
		stored = append(stored, store.parts[string(rune('a'+i))]...)
	}
	if !bytes.Equal(stored, content) {
		t.Fatal("the stored parts do not join into the source file")
	}
	for part, attempts := range store.attempts {
		want := 1
		if part == "c" {
			want = 2
		}
		if attempts != want {
			t.Errorf("part %s attempts = %d, want %d", part, attempts, want)
		}
	}
	if peak := store.peak.Load(); peak != 4 {
		t.Errorf("%d parts uploaded at once, want 4", peak)
	}
	if len(progress) != 10 || progress[9] != int64(len(content)) {
		t.Fatalf("progress = %v, want one call per part ending at %d", progress, len(content))
	}
	for i := 1; i < len(progress); i++ {
		if progress[i] <= progress[i-1] {
			t.Fatalf("progress went backwards: %v", progress)
		}
	}
}

func TestUploadFilePartsFailsWithoutLeakingTheSignedURL(t *testing.T) {
	const partSize = 64 << 10
	path, content := writePartSource(t, 3*partSize)
	_, server := newPartStore(t, func(part string, _ int) int {
		if part == "b" {
			return http.StatusForbidden
		}
		return http.StatusOK
	})
	err := NewPresignedClient(logging.NewLogger()).UploadFileParts(context.Background(), partURLs(server.URL, 3), path, int64(len(content)), partSize, nil)
	if err == nil || !strings.Contains(err.Error(), "part 2") || strings.Contains(err.Error(), "X-Amz-Signature") {
		t.Fatalf("err = %v, want part 2 named without its signed URL", err)
	}
}

func TestUploadFilePartsRejectsAChangedFileOrLayoutBeforeUploading(t *testing.T) {
	const partSize = 64 << 10
	path, content := writePartSource(t, 3*partSize)
	size := int64(len(content))
	for name, tc := range map[string]struct {
		size, partSize int64
		urls           int
	}{
		"file grew":       {size - 1, partSize, 3},
		"file shrank":     {size + 1, partSize, 4},
		"too few URLs":    {size, partSize, 2},
		"too many URLs":   {size, partSize, 4},
		"empty part size": {size, 0, 3},
	} {
		t.Run(name, func(t *testing.T) {
			store, server := newPartStore(t, func(string, int) int { return http.StatusOK })
			if err := NewPresignedClient(logging.NewLogger()).UploadFileParts(context.Background(), partURLs(server.URL, tc.urls), path, tc.size, tc.partSize, nil); err == nil {
				t.Fatal("upload was accepted")
			}
			if len(store.attempts) != 0 {
				t.Fatalf("uploaded before rejecting: %v", store.attempts)
			}
		})
	}
}

func TestUploadFilePartsReportsAMissingFileAsMissing(t *testing.T) {
	_, server := newPartStore(t, func(string, int) int { return http.StatusOK })
	err := NewPresignedClient(logging.NewLogger()).UploadFileParts(context.Background(), partURLs(server.URL, 1), filepath.Join(t.TempDir(), "gone.mkv"), 1, 1, nil)
	if !os.IsNotExist(unwrapAll(err)) {
		t.Fatalf("err = %v, want the missing file preserved for lost-local handling", err)
	}
}

func unwrapAll(err error) error {
	for {
		next, ok := err.(interface{ Unwrap() error }) //nolint:errorlint // walks to the root cause
		if !ok || next.Unwrap() == nil {
			return err
		}
		if os.IsNotExist(err) {
			return err
		}
		err = next.Unwrap()
	}
}
