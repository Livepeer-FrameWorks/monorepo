package control

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// stagedTestIndex is a DTSC index with one video track ending at lastMs.
func stagedTestIndex(lastMs uint64) []byte {
	key := func(b []byte, name string) []byte {
		return append(binary.BigEndian.AppendUint16(b, uint16(len(name))), name...)
	}
	payload := append(key(append(key([]byte{0xe0}, "tracks"), 0xe0), "1"), 0xe0)
	payload = append(key(payload, "type"), 0x02)
	payload = append(binary.BigEndian.AppendUint32(payload, 5), "video"...)
	payload = append(key(payload, "lastms"), 0x01)
	payload = binary.BigEndian.AppendUint64(payload, lastMs)
	payload = append(payload, 0, 0, 0xee, 0, 0, 0xee, 0, 0, 0xee)
	return append(binary.BigEndian.AppendUint32([]byte("DTSC"), uint32(len(payload))), payload...)
}

// Every index upload, from a job or from a node's own copy, is read before it
// is published: one whose tracks end far from the catalog duration describes
// other media and is refused.
func TestStagedIndexOfOtherMediaIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		catalog int64
		lastMs  uint64
		refused bool
	}{
		{name: "tracks end at the catalog duration", catalog: 46800, lastMs: 46766},
		{name: "catalog duration unknown", lastMs: 12778},
		{name: "tracks end at a previous version's duration", catalog: 46800, lastMs: 12778, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, _, _ := setupArtifactTestDeps(t)
			mock.ExpectQuery("name: GetArtifactCatalogDurationMs").WillReturnRows(sqlmock.NewRows([]string{"duration_ms"}).AddRow(tc.catalog))
			previous := readStagedIndex
			readStagedIndex = func(context.Context, string) ([]byte, error) { return stagedTestIndex(tc.lastMs), nil }
			t.Cleanup(func() { readStagedIndex = previous })
			reason, err := stagedIndexRefusal(t.Context(), "hash-1", "tenant-1", "staging-key")
			if err != nil {
				t.Fatal(err)
			}
			if got := reason != ""; got != tc.refused {
				t.Fatalf("refusal = %q, want refused=%v", reason, tc.refused)
			}
			if tc.refused && !strings.Contains(reason, "12778") {
				t.Fatalf("refusal %q does not name where the index ends", reason)
			}
		})
	}
}

// A completion whose uploaded index describes other media publishes no index.
func TestSyncCompletionDoesNotPublishAnIndexOfOtherMedia(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	mock.MatchExpectationsInOrder(false)
	s3Mock.headObjectInfoFn = stagingHead(1024, true, 512)
	checkStagedIndex = func(context.Context, string, string, string) (string, error) {
		return "uploaded index tracks end at 12778 ms, the stored media lasts 46800 ms", nil
	}
	expectMetadata(mock, "hash-d", "req-d", "node-1", "vod", "vod-int", "mkv", "tenant-1", "", "tenant-1/vods/hash-d/hash-d.mkv.att-orig", "synced", "tenant-1/vods/hash-d/hash-d.mkv")
	expectLedgerRecord(mock, FreezeStagingKey("tenant-1/vods/hash-d/hash-d.mkv.dtsh", "req-d"))
	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-d", Status: "success", RequestId: "req-d", DtshIncluded: true, IndexVersion: new(int64(9)),
	}, "node-1", logging.NewLogger())
	if len(s3Mock.promoteCalls) != 0 {
		t.Fatalf("promoted %v: an index of other media was published", s3Mock.promoteCalls)
	}
}

// The verification pass lists the stored indexes that do not describe their
// media and continues after the last one it read.
func TestVerifyStoredIndexesListsIndexesOfOtherMedia(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectQuery("name: ListStoredIndexesToVerify").WillReturnRows(
		sqlmock.NewRows([]string{"artifact_hash", "tenant_id", "artifact_type", "active_dtsh_key", "duration_ms"}).
			AddRow("hash-a", "tenant-1", "vod", "key-a", int64(46800)).
			AddRow("hash-b", "tenant-1", "vod", "key-b", int64(46800)))
	previous := readStagedIndex
	readStagedIndex = func(_ context.Context, key string) ([]byte, error) {
		if key == "key-a" {
			return stagedTestIndex(46766), nil
		}
		return stagedTestIndex(12778), nil
	}
	t.Cleanup(func() { readStagedIndex = previous })
	found, next, verified, err := VerifyStoredIndexes(t.Context(), db, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if verified != 2 || next != "hash-b" || len(found) != 1 || found[0].ArtifactHash != "hash-b" || found[0].IndexEndMs != 12778 {
		t.Fatalf("found=%+v next=%q verified=%d, want hash-b ending at 12778 listed", found, next, verified)
	}
}

// Storage that accepts the index request and never answers ends the read, so
// the sync completion that waits for it goes on.
func TestStagedIndexReadEndsWhenStorageIsSilent(t *testing.T) {
	previousClient, previousTimeout := s3Client, stagedIndexReadTimeout
	t.Cleanup(func() { s3Client, stagedIndexReadTimeout = previousClient, previousTimeout })
	stagedIndexReadTimeout = 100 * time.Millisecond
	stop := make(chan struct{})
	storage := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	t.Cleanup(storage.Close)
	t.Cleanup(func() { close(stop) })
	s3Client = &mockS3Client{generatePresignedGETFn: func(string, time.Duration) (string, error) { return storage.URL, nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := readStagedIndex(ctx, "index"); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("index from silent storage = %v (caller context %v), want the read's own timeout", err, ctx.Err())
	}
}
