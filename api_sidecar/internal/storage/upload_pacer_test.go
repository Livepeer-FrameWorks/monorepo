package storage

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Two recordings at once must share one rate, not get one each.
func TestConcurrentRecordingUploadsShareOneRate(t *testing.T) {
	const size, partSize, rate = 1 << 20, 256 << 10, 4 << 20
	pacer := NewUploadPacer(rate)
	store, server := newPartStore(t, func(string, int) int { return http.StatusOK })
	path, _ := writePartSource(t, size)
	started := time.Now()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := NewPresignedClient(logging.NewLogger()).WithPacer(pacer)
			if err := client.UploadFileParts(context.Background(), partURLs(server.URL, 4), path, size, partSize, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if elapsed := time.Since(started); elapsed < 400*time.Millisecond {
		t.Fatalf("2 MiB at 4 MiB/s took %s", elapsed)
	}
	if peak := store.peak.Load(); peak > partUploadConcurrency {
		t.Fatalf("%d parts in flight, want at most %d for all recordings together", peak, partUploadConcurrency)
	}
	if sent := pacer.Sent(); sent != 2*size {
		t.Fatalf("sent = %d, want %d", sent, 2*size)
	}
}

func TestLoweredRateSlowsARunningUpload(t *testing.T) {
	pacer := NewUploadPacer(100 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		for {
			if err := pacer.wait(ctx, pacedChunk); err != nil {
				done <- err
				return
			}
		}
	}()
	time.Sleep(100 * time.Millisecond)
	pacer.SetRate(1 << 20)
	time.Sleep(50 * time.Millisecond)
	before := pacer.Sent()
	time.Sleep(500 * time.Millisecond)
	if sent := pacer.Sent() - before; sent == 0 || sent > 1<<20 {
		t.Fatalf("sent %d bytes in 500 ms at 1 MiB/s", sent)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled upload ended with %v", err)
	}
}
