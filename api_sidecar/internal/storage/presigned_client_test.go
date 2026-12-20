package storage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func TestSanitizePresignedRequestErrorRedactsSignedURL(t *testing.T) {
	err := &url.Error{
		Op:  "Put",
		URL: "https://object.example/frameworks/dev/poster.jpg?X-Amz-Credential=secret&X-Amz-Signature=sig",
		Err: errors.New("transport failed"),
	}

	got := SanitizeRequestError(err).Error()
	if strings.Contains(got, "X-Amz-") || strings.Contains(got, "secret") || strings.Contains(got, "sig") {
		t.Fatalf("sanitizePresignedRequestError leaked signed query: %q", got)
	}
	if got != "Put failed: transport failed" {
		t.Fatalf("sanitizePresignedRequestError = %q", got)
	}
}

func TestSanitizePresignedRequestErrorRedactsURLText(t *testing.T) {
	err := errors.New(`Put "https://object.example/frameworks/dev/poster.jpg?X-Amz-Credential=secret&X-Amz-Signature=sig": retry failed`)

	got := SanitizeRequestError(err).Error()
	if strings.Contains(got, "X-Amz-") || strings.Contains(got, "secret") || strings.Contains(got, "sig") {
		t.Fatalf("sanitizePresignedRequestError leaked signed query: %q", got)
	}
	if !strings.Contains(got, "https://object.example/frameworks/dev/poster.jpg?[redacted]") {
		t.Fatalf("sanitizePresignedRequestError did not keep redacted URL context: %q", got)
	}
}

func TestUploadToPresignedURLClampsBodyToContentLength(t *testing.T) {
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 3 {
			t.Errorf("ContentLength = %d, want 3", r.ContentLength)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("ReadAll failed: %v", err)
		}
		gotBody = string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewPresignedClient(logging.NewLogger())
	err := client.UploadToPresignedURL(context.Background(), server.URL, strings.NewReader("abcdef"), 3, nil)
	if err != nil {
		t.Fatalf("UploadToPresignedURL returned error: %v", err)
	}
	if gotBody != "abc" {
		t.Fatalf("uploaded body = %q, want %q", gotBody, "abc")
	}
}

func TestUploadBytesToPresignedURLRetriesReplayableBody(t *testing.T) {
	var attempts int
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("ReadAll failed: %v", err)
		}
		bodies = append(bodies, string(body))
		if attempts == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewPresignedClient(logging.NewLogger())
	err := client.UploadBytesToPresignedURL(context.Background(), server.URL, []byte("thumbnail"), nil)
	if err != nil {
		t.Fatalf("UploadBytesToPresignedURL returned error: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	for i, body := range bodies {
		if body != "thumbnail" {
			t.Fatalf("body[%d] = %q, want thumbnail", i, body)
		}
	}
}

func TestUploadFileToPresignedURLRetriesReplayableBody(t *testing.T) {
	var attempts int
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("ReadAll failed: %v", err)
		}
		bodies = append(bodies, string(body))
		if attempts == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	localPath := filepath.Join(t.TempDir(), "sprite.jpg")
	if err := os.WriteFile(localPath, []byte("jpeg"), 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}

	client := NewPresignedClient(logging.NewLogger())
	err := client.UploadFileToPresignedURL(context.Background(), server.URL, localPath, nil)
	if err != nil {
		t.Fatalf("UploadFileToPresignedURL returned error: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	for i, body := range bodies {
		if body != "jpeg" {
			t.Fatalf("body[%d] = %q, want jpeg", i, body)
		}
	}
}

// An attempt the object store does not answer is abandoned at the policy's attempt timeout and retried, and the
// failure names the timeout; the caller's own cancellation ends the upload without further attempts.
func TestUploadBytesWithPolicyAbandonsStalledAttempt(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if attempts.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewPresignedClient(logging.NewLogger())
	policy := UploadAttemptPolicy{MaxAttempts: 2, AttemptTimeout: 200 * time.Millisecond}
	if err := client.UploadBytesWithPolicy(context.Background(), server.URL, []byte("thumbnail"), policy, nil); err != nil {
		t.Fatalf("upload after one stalled attempt: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}

	attempts.Store(0)
	policy.MaxAttempts = 1
	err := client.UploadBytesWithPolicy(context.Background(), server.URL, []byte("thumbnail"), policy, nil)
	if !errors.Is(err, errAttemptTimedOut) || !strings.Contains(err.Error(), "did not complete the PUT within 200ms") {
		t.Fatalf("stalled single attempt error = %v, want the attempt timeout named", err)
	}

	attempts.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	policy = UploadAttemptPolicy{MaxAttempts: 3, AttemptTimeout: time.Minute}
	err = client.UploadBytesWithPolicy(ctx, server.URL, []byte("thumbnail"), policy, nil)
	if err == nil || errors.Is(err, errAttemptTimedOut) {
		t.Fatalf("canceled upload error = %v, want the caller's cancellation, not an attempt timeout", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts after caller cancellation = %d, want 1", got)
	}
}

type delayedThumbnailStore struct {
	busyUntil time.Time
	calls     int
}

func (s *delayedThumbnailStore) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	s.calls++
	if time.Now().Before(s.busyUntil) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

func TestThumbnailRetriesOutlastBusyKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A store may serialize subsequent writes behind the first PUT
		// even after its caller has stopped waiting for the response.
		store := &delayedThumbnailStore{busyUntil: time.Now().Add(25 * time.Second)}
		client := NewPresignedClient(logging.NewLogger())
		client.httpClient.Transport = store
		ctx, cancel := context.WithTimeout(WithUploadKind(context.Background(), UploadKindThumbnail), 3*time.Minute)
		defer cancel()
		err := client.UploadBytesWithPolicy(ctx, "https://store.invalid/poster", []byte("poster"), UploadAttemptPolicy{MaxAttempts: 4, AttemptTimeout: 5 * time.Second}, nil)
		if err != nil || store.calls > 4 {
			t.Fatalf("busy key exhausted %d PUTs: %v", store.calls, err)
		}
	})
}

func TestThumbnailSlotWaitUsesCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &delayedThumbnailStore{}
		client := NewPresignedClient(logging.NewLogger())
		client.httpClient.Transport = store
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := client.UploadBytesWithPolicy(ctx, "https://store.invalid/poster", []byte("poster"), UploadAttemptPolicy{Slots: slots, AttemptTimeout: 100 * time.Millisecond}, nil)
		if !errors.Is(err, context.DeadlineExceeded) || store.calls != 0 || len(slots) != 1 {
			t.Fatalf("queue wait touched another upload: err=%v, calls=%d, slots=%d", err, store.calls, len(slots))
		}
	})
}
