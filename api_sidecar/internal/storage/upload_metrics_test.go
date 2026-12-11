package storage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Every PUT attempt is counted under the artifact kind its caller set and its attempt number, so a timed-out
// thumbnail attempt that a retry recovers is told apart from one that fails the upload.
func TestUploadAttemptsAreCountedByKindAttemptAndOutcome(t *testing.T) {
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

	count := func(kind UploadKind, attempt, outcome string) float64 {
		return testutil.ToFloat64(UploadAttempts.WithLabelValues(string(kind), attempt, outcome))
	}
	timeouts := count(UploadKindThumbnail, "1", UploadOutcomeTimeout)
	successes := count(UploadKindThumbnail, "2", UploadOutcomeSuccess)
	unlabeled := count(UploadKindOther, "1", UploadOutcomeTimeout)

	ctx := WithUploadKind(context.Background(), UploadKindThumbnail)
	policy := UploadAttemptPolicy{MaxAttempts: 2, AttemptTimeout: 200 * time.Millisecond}
	if err := NewPresignedClient(logging.NewLogger()).UploadBytesWithPolicy(ctx, server.URL, []byte("jpeg"), policy, nil); err != nil {
		t.Fatalf("upload after one stalled attempt: %v", err)
	}
	if got := count(UploadKindThumbnail, "1", UploadOutcomeTimeout) - timeouts; got != 1 {
		t.Fatalf("thumbnail attempt 1 timeouts = %v, want 1", got)
	}
	if got := count(UploadKindThumbnail, "2", UploadOutcomeSuccess) - successes; got != 1 {
		t.Fatalf("thumbnail attempt 2 successes = %v, want 1", got)
	}
	if got := count(UploadKindOther, "1", UploadOutcomeTimeout) - unlabeled; got != 0 {
		t.Fatalf("a labeled thumbnail attempt was counted as %q", UploadKindOther)
	}
}

func TestUploadOutcomeAndAttemptLabelsAreBounded(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, UploadOutcomeSuccess},
		{errAttemptTimedOut, UploadOutcomeTimeout},
		{context.DeadlineExceeded, UploadOutcomeTimeout},
		{context.Canceled, UploadOutcomeCanceled},
		{NewUploadStatusError(http.StatusForbidden, ""), UploadOutcomeStatus4xx},
		{NewUploadStatusError(http.StatusServiceUnavailable, ""), UploadOutcomeStatus5xx},
		{errors.New("connection reset"), UploadOutcomeTransport},
	} {
		if got := UploadOutcome(tc.err); got != tc.want {
			t.Errorf("UploadOutcome(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
	for attempt, want := range map[int]string{0: "1", 1: "1", 3: "3", 4: "4+", 40: "4+"} {
		if got := UploadAttemptLabel(attempt); got != want {
			t.Errorf("UploadAttemptLabel(%d) = %q, want %q", attempt, got, want)
		}
	}
}
