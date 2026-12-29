package cmd

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Validates the Content-MD5 checksum sent to S3.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

func TestAssetRestoreUploadSkipsVerifiedParts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "media")
	if err := os.WriteFile(path, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var uploaded atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploaded.Add(1)
		body, readErr := io.ReadAll(r.Body)
		digest := md5.Sum(body) //nolint:gosec // Validates the S3 transport checksum.
		if readErr != nil || r.URL.Path != "/second" || string(body) != "56789" || r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(digest[:]) {
			t.Errorf("unexpected part PUT: %s (%v)", r.URL.Path, readErr)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(storage.Close)
	plan := &foghornpb.BeginAssetRestoreResponse{PartSizeBytes: 5, PartUrls: []string{storage.URL + "/first", storage.URL + "/second"}, UploadedParts: []int32{1}}
	if err = uploadAssetRestoreParts(t.Context(), assetRestoreFile{file: file, size: 10}, plan); err != nil || uploaded.Load() != 1 {
		t.Fatalf("resumed multipart restore did not upload one part: %d (%v)", uploaded.Load(), err)
	}
	// A rerun after every part was stored, such as one whose publish was
	// refused, sends no part again and goes straight to the publish.
	plan.UploadedParts = []int32{1, 2}
	if err = uploadAssetRestoreParts(t.Context(), assetRestoreFile{file: file, size: 10}, plan); err != nil || uploaded.Load() != 1 {
		t.Fatalf("a rerun with every part stored uploaded again: %d (%v)", uploaded.Load(), err)
	}
	var body strings.Builder
	result := &foghornpb.CompleteAssetRestoreResponse{ArtifactHash: "asset", Status: "published", SizeBytes: 5 << 30}
	if err = writeAssetRestore(&body, result, false); err != nil || !strings.Contains(body.String(), "5368709120") {
		t.Fatalf("restore report: %q, %v", body.String(), err)
	}
}

// A backup served over HTTP reaches storage through byte-range reads: the
// operator machine never holds a copy of the media.
func TestAssetRestoreURLSourceStreamsWithoutLocalCopy(t *testing.T) {
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	media := []byte("0123456789abcdefghij")
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "backup.mkv", time.Time{}, bytes.NewReader(media))
	}))
	t.Cleanup(backup.Close)
	var parts strings.Builder
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if entries, _ := os.ReadDir(scratch); len(entries) != 0 {
			t.Errorf("restore kept %d local files while uploading", len(entries))
		}
		body, _ := io.ReadAll(r.Body)
		digest := md5.Sum(body) //nolint:gosec // Validates the S3 transport checksum.
		if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(digest[:]) {
			t.Errorf("part %s sent a wrong Content-MD5", r.URL.Path)
		}
		parts.Write(body)
	}))
	t.Cleanup(storage.Close)

	source, cleanup, err := openAssetRestoreSource(t.Context(), backup.URL+"/backup.mkv")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if source.Size() != int64(len(media)) {
		t.Fatalf("source size %d, want %d", source.Size(), len(media))
	}
	digest, err := assetRestoreDigest(t.Context(), source)
	want := sha256.Sum256(media)
	if err != nil || digest != hex.EncodeToString(want[:]) {
		t.Fatalf("source digest %q (%v)", digest, err)
	}
	plan := &foghornpb.BeginAssetRestoreResponse{PartSizeBytes: 8, PartUrls: []string{storage.URL + "/1", storage.URL + "/2", storage.URL + "/3"}}
	if err = uploadAssetRestoreParts(t.Context(), source, plan); err != nil || parts.String() != string(media) {
		t.Fatalf("uploaded %q (%v)", parts.String(), err)
	}
}

// A server that ignores Range would hand the whole file to every read; the
// restore refuses it instead of copying the media to the operator machine.
func TestAssetRestoreURLSourceRequiresByteRanges(t *testing.T) {
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	t.Cleanup(backup.Close)
	if _, _, err := openAssetRestoreSource(t.Context(), backup.URL+"/backup.mkv"); err == nil || !strings.Contains(err.Error(), "byte ranges") {
		t.Fatalf("source without range support: %v", err)
	}
}

type recordingAssetRestoreClient struct {
	begin    *foghornpb.BeginAssetRestoreRequest
	complete *foghornpb.CompleteAssetRestoreRequest
}

func (c *recordingAssetRestoreClient) BeginAssetRestore(_ context.Context, req *foghornpb.BeginAssetRestoreRequest) (*foghornpb.BeginAssetRestoreResponse, error) {
	c.begin = req
	return &foghornpb.BeginAssetRestoreResponse{AttemptId: "attempt", Status: "uploaded"}, nil
}

func (c *recordingAssetRestoreClient) CompleteAssetRestore(_ context.Context, req *foghornpb.CompleteAssetRestoreRequest) (*foghornpb.CompleteAssetRestoreResponse, error) {
	c.complete = req
	return &foghornpb.CompleteAssetRestoreResponse{ArtifactHash: req.GetArtifactHash(), Status: "published"}, nil
}

// --repair asks Foghorn for a repair and hands it the probed duration of the
// repaired file; a plain restore sends neither.
func TestAssetRestoreRepairSendsRepairAndDuration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repaired.mkv")
	if err := os.WriteFile(path, []byte("repaired media"), 0600); err != nil {
		t.Fatal(err)
	}
	previous := probeAssetRestoreMedia
	probeAssetRestoreMedia = func(context.Context, string) (string, int64, error) { return "mkv", 12_360_000, nil }
	t.Cleanup(func() { probeAssetRestoreMedia = previous })
	stubCompleteRestoreTracks(t)
	identity := &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", ArtifactHash: "asset"}
	for _, repair := range []bool{true, false} {
		client := &recordingAssetRestoreClient{}
		if err := runAssetRestore(t.Context(), io.Discard, client, identity, path, assetRestoreOptions{Repair: repair}); err != nil {
			t.Fatalf("repair=%t: %v", repair, err)
		}
		wantDuration := int64(0)
		if repair {
			wantDuration = 12_360_000
		}
		if client.begin.GetRepair() != repair || client.begin.GetSizeBytes() != int64(len("repaired media")) ||
			client.complete.GetDurationMs() != wantDuration {
			t.Fatalf("repair=%t sent begin %v complete %v", repair, client.begin, client.complete)
		}
	}
}

// A restore that publishes a chapter rebuilt by asset restore-segments is
// marked as a segment repair and hands its attempt back before the wait; a
// plain repair is not marked.
func TestAssetRestoreMarksSegmentRepairs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spliced.mkv")
	if err := os.WriteFile(path, []byte("spliced media"), 0600); err != nil {
		t.Fatal(err)
	}
	previous := probeAssetRestoreMedia
	probeAssetRestoreMedia = func(context.Context, string) (string, int64, error) { return "mkv", 48_000, nil }
	t.Cleanup(func() { probeAssetRestoreMedia = previous })
	stubCompleteRestoreTracks(t)
	identity := &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", ArtifactHash: "chapter"}
	for _, segmentRepair := range []bool{true, false} {
		client := &recordingAssetRestoreClient{}
		var published string
		err := runAssetRestore(t.Context(), io.Discard, client, identity, path, assetRestoreOptions{
			Repair: true, SegmentRepair: segmentRepair, Published: func(id string) { published = id },
		})
		if err != nil {
			t.Fatal(err)
		}
		if client.complete.GetSegmentRepair() != segmentRepair || published != "attempt" {
			t.Fatalf("segment_repair=%t: complete %v, published %q", segmentRepair, client.complete, published)
		}
	}
}

func TestAssetRestoreProbeReadsContainerAndDuration(t *testing.T) {
	format, durationMs := parseAssetRestoreProbe("format_name=matroska,webm\nduration=12360.0425\n")
	if format != "matroska,webm" || durationMs != 12_360_043 {
		t.Fatalf("probe = %q %d", format, durationMs)
	}
	if _, durationMs = parseAssetRestoreProbe("format_name=mpegts\nduration=N/A\n"); durationMs != 0 {
		t.Fatalf("unknown duration = %d", durationMs)
	}
}

// stubCompleteRestoreTracks makes every restore source one video and one audio
// track covering the media.
func stubCompleteRestoreTracks(t *testing.T) {
	t.Helper()
	previous := probeAssetRestoreTracks
	probeAssetRestoreTracks = func(context.Context, string, bool) ([]assetRestoreTrack, error) {
		return []assetRestoreTrack{{Index: 0, Type: "video", Codec: "h264", EndMs: 10_000}, {Index: 1, Type: "audio", Codec: "aac", EndMs: 10_000}}, nil
	}
	t.Cleanup(func() { probeAssetRestoreTracks = previous })
}
