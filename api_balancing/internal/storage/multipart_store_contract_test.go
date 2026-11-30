package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/google/uuid"
)

// The object store must leave a completed multipart object alone when a holder of
// its part URLs uses them again. Set S3_CONTRACT_* to run this against a real store.
func TestMultipartStoreContract(t *testing.T) {
	cfg := S3Config{
		Endpoint: os.Getenv("S3_CONTRACT_ENDPOINT"), Bucket: os.Getenv("S3_CONTRACT_BUCKET"), Region: os.Getenv("S3_CONTRACT_REGION"),
		AccessKey: os.Getenv("S3_CONTRACT_ACCESS_KEY"), SecretKey: os.Getenv("S3_CONTRACT_SECRET_KEY"), Prefix: "multipart-contract",
	}
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		t.Skip("S3_CONTRACT_* is not set")
	}
	client, err := NewS3Client(cfg, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	put := func(t *testing.T, rawURL string, body []byte) int {
		t.Helper()
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, bytes.NewReader(body))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("PUT: %v", unsignedContractError(doErr))
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	digest := func(t *testing.T, key string) string {
		t.Helper()
		rawURL, signErr := client.GeneratePresignedGET(key, time.Minute)
		if signErr != nil {
			t.Fatal(signErr)
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("GET: %v", unsignedContractError(doErr))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET status = %d", resp.StatusCode)
		}
		sum := sha256.New()
		if _, copyErr := io.Copy(sum, resp.Body); copyErr != nil {
			t.Fatal(copyErr)
		}
		return fmt.Sprintf("%x", sum.Sum(nil))
	}
	newUpload := func(t *testing.T) (key, uploadID string, urls []UploadPart) {
		t.Helper()
		key = "contract/" + uuid.NewString()
		uploadID, createErr := client.CreateMultipartUpload(ctx, key, "video/x-matroska")
		if createErr != nil {
			t.Fatal(createErr)
		}
		t.Cleanup(func() {
			cleanupCtx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			_ = client.AbortMultipartUpload(cleanupCtx, key, uploadID)
			if deleteErr := client.Delete(cleanupCtx, key); deleteErr != nil {
				t.Errorf("delete contract object: %v", deleteErr)
			}
		})
		urls, signErr := client.GeneratePresignedUploadParts(key, uploadID, 2, 10*time.Minute)
		if signErr != nil {
			t.Fatal(signErr)
		}
		return key, uploadID, urls
	}

	first, last := bytes.Repeat([]byte("a"), MinPartSize), bytes.Repeat([]byte("b"), 1<<20)
	want := fmt.Sprintf("%x", sha256.Sum256(append(append([]byte{}, first...), last...)))

	t.Run("part URLs cannot change a completed object", func(t *testing.T) {
		key, uploadID, urls := newUpload(t)
		for i, body := range [][]byte{first, last} {
			if status := put(t, urls[i].PresignedURL, body); status != http.StatusOK {
				t.Fatalf("part %d status = %d", i+1, status)
			}
		}
		if exists, existsErr := client.Exists(ctx, key); existsErr != nil || exists {
			t.Fatalf("object exists before completion = %v, err %v", exists, existsErr)
		}
		parts, listErr := client.ListUploadedParts(ctx, key, uploadID)
		if listErr != nil || len(parts) != 2 || parts[0].SizeBytes != int64(len(first)) || parts[1].SizeBytes != int64(len(last)) {
			t.Fatalf("listed parts = %+v, err %v", parts, listErr)
		}
		completed := []CompletedPart{{PartNumber: 1, ETag: parts[0].ETag}, {PartNumber: 2, ETag: parts[1].ETag}}
		if completeErr := client.CompleteMultipartUpload(ctx, key, uploadID, completed); completeErr != nil {
			t.Fatal(completeErr)
		}
		if got := digest(t, key); got != want {
			t.Fatalf("completed object digest = %s, want %s", got, want)
		}

		evil := bytes.Repeat([]byte("x"), MinPartSize)
		for i, part := range urls {
			status := put(t, part.PresignedURL, evil)
			t.Logf("replayed part %d after completion: HTTP %d", i+1, status)
			if status < 400 {
				t.Errorf("replayed part %d was accepted with HTTP %d", i+1, status)
			}
		}
		plain, parseErr := url.Parse(urls[0].PresignedURL)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		query := plain.Query()
		query.Del("partNumber")
		query.Del("uploadId")
		plain.RawQuery = query.Encode()
		status := put(t, plain.String(), evil)
		t.Logf("part URL reduced to a whole-object PUT: HTTP %d", status)
		if status < 400 {
			t.Errorf("a part URL was accepted as a whole-object PUT with HTTP %d", status)
		}
		abortErr := client.AbortMultipartUpload(ctx, key, uploadID)
		t.Logf("abort after completion: %v", abortErr)
		if got := digest(t, key); got != want {
			t.Fatalf("completed object changed: digest = %s, want %s", got, want)
		}
	})

	t.Run("an aborted upload accepts nothing more", func(t *testing.T) {
		key, uploadID, urls := newUpload(t)
		if status := put(t, urls[0].PresignedURL, first); status != http.StatusOK {
			t.Fatalf("part status = %d", status)
		}
		if abortErr := client.AbortMultipartUpload(ctx, key, uploadID); abortErr != nil {
			t.Fatal(abortErr)
		}
		if status := put(t, urls[1].PresignedURL, last); status < 400 {
			t.Errorf("a part was accepted after the abort with HTTP %d", status)
		}
		repeatErr := client.AbortMultipartUpload(ctx, key, uploadID)
		t.Logf("repeated abort: %v", repeatErr)
		if exists, existsErr := client.Exists(ctx, key); existsErr != nil || exists {
			t.Fatalf("object exists after the abort = %v, err %v", exists, existsErr)
		}
	})
}

// unsignedContractError drops the signed URL a transport error carries.
func unsignedContractError(err error) error {
	if urlErr, ok := err.(*url.Error); ok { //nolint:errorlint // http.Client returns *url.Error unwrapped
		return urlErr.Err
	}
	return err
}
