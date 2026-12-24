package storage

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
)

// partUploadConcurrency leaves one of the client's five connections per host for other uploads.
const partUploadConcurrency = 4

// UploadFileParts uploads localPath as the parts of one multipart upload: partURLs[i] receives the i-th
// partSize bytes. Each part is retried on its own, and the first part that fails stops the rest. The file
// must hold exactly size bytes before and after the upload. onProgress receives the total bytes of the
// finished parts, one call at a time.
func (c *PresignedClient) UploadFileParts(ctx context.Context, partURLs []string, localPath string, size, partSize int64, onProgress ProgressCallback) error {
	if size <= 0 || partSize <= 0 || int64(len(partURLs)) != (size-1)/partSize+1 {
		return fmt.Errorf("%d part URLs of %d bytes do not cover a file of %d bytes", len(partURLs), partSize, size)
	}
	file, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer func() { _ = file.Close() }()
	if err := requireFileSize(file, size); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		uploaded int64
	)
	var policy UploadAttemptPolicy
	if c.pacer != nil {
		// A part waits for its turn before its request starts, so waiting behind other recordings does not
		// use up the request's own timeout.
		policy.Slots = c.pacer.slots
	}
	next := make(chan int)
	for range min(partUploadConcurrency, len(partURLs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range next {
				offset := int64(index) * partSize
				length := min(partSize, size-offset)
				partErr := c.uploadReplayable(ctx, partURLs[index], length, func() (io.ReadCloser, error) {
					section := io.Reader(io.NewSectionReader(file, offset, length))
					if c.pacer != nil {
						section = c.pacer.reader(ctx, section)
					}
					return io.NopCloser(section), nil
				}, policy, nil)
				mu.Lock()
				switch {
				case partErr == nil:
					uploaded += length
					if onProgress != nil && firstErr == nil {
						onProgress(uploaded)
					}
				case firstErr == nil:
					firstErr = fmt.Errorf("upload part %d of %d: %w", index+1, len(partURLs), partErr)
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
dispatch:
	for index := range partURLs {
		select {
		case next <- index:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(next)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return requireFileSize(file, size)
}

func requireFileSize(file *os.File, want int64) error {
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}
	if info.Size() != want {
		return fmt.Errorf("file holds %d bytes, want %d", info.Size(), want)
	}
	return nil
}
