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
// media: one whose tracks end away from the catalog duration, one built from
// another media object than the asset's, and bytes that are no index. It
// continues after the last one it read, and records nothing when asked not to.
func TestVerifyStoredIndexesListsIndexesOfOtherMedia(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectQuery("name: ListStoredIndexesToVerify").WillReturnRows(sqlmock.NewRows(storedIndexColumns).
		AddRow("hash-a", "tenant-1", "vod", "key-a", int64(46800), int64(2000), "mkv", int64(3), "media-a", "media-a", int32(0), nil, "key-a|media-a|46800").
		AddRow("hash-b", "tenant-1", "vod", "key-b", int64(46800), int64(2000), "mkv", int64(3), "media-b", "", int32(0), nil, "key-b|media-b|46800").
		AddRow("hash-c", "tenant-1", "vod", "key-c", int64(46800), int64(2000), "mkv", int64(3), "media-c2", "media-c1", int32(1), nil, "key-c|media-c2|46800").
		AddRow("hash-d", "tenant-1", "vod", "key-d", int64(0), int64(2000), "mkv", int64(3), "media-d", "media-d", int32(0), nil, "key-d|media-d|0"))
	previous := readStagedIndex
	readStagedIndex = func(_ context.Context, key string) ([]byte, error) {
		switch key {
		case "key-b":
			return stagedTestIndex(12778), nil
		case "key-d":
			return []byte("not an index"), nil
		}
		return stagedTestIndex(46766), nil
	}
	t.Cleanup(func() { readStagedIndex = previous })
	pass, err := VerifyStoredIndexes(t.Context(), db, "", 4, true, false)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, m := range pass.Mismatches {
		kinds[m.ArtifactHash] = m.Kind
	}
	want := map[string]string{"hash-b": StoredIndexDuration, "hash-c": StoredIndexIdentity, "hash-d": StoredIndexUnreadable}
	if pass.Verified != 4 || pass.Next != "hash-d" || len(kinds) != len(want) {
		t.Fatalf("pass=%+v, want 4 read, next hash-d, findings %v", pass, want)
	}
	for hash, kind := range want {
		if kinds[hash] != kind {
			t.Errorf("%s: kind %q, want %q", hash, kinds[hash], kind)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Each index a recording pass reads stores its finding for the index, media
// and duration it was read against, so the next pass skips it; an index
// storage did not return is left for a later pass.
func TestVerifyStoredIndexesRecordsWhatItRead(t *testing.T) {
	mock, _, _ := setupArtifactTestDeps(t)
	mock.ExpectQuery("name: ListStoredIndexesToVerify").WillReturnRows(sqlmock.NewRows(storedIndexColumns).
		AddRow("hash-a", "tenant-1", "vod", "key-a", int64(46800), int64(2000), "mkv", int64(3), "media-a", "media-a", int32(0), nil, "key-a|media-a|46800").
		AddRow("hash-b", "tenant-1", "vod", "key-b", int64(46800), int64(2000), "mkv", int64(3), "media-b", "media-b", int32(0), nil, "key-b|media-b|46800").
		AddRow("hash-c", "tenant-1", "vod", "key-c", int64(46800), int64(2000), "mkv", int64(3), "media-c", "media-c", int32(0), nil, "key-c|media-c|46800"))
	previous := readStagedIndex
	readStagedIndex = func(_ context.Context, key string) ([]byte, error) {
		switch key {
		case "key-b":
			return stagedTestIndex(12778), nil
		case "key-c":
			return nil, errors.New("storage unavailable")
		}
		return stagedTestIndex(46766), nil
	}
	t.Cleanup(func() { readStagedIndex = previous })
	mock.ExpectExec("name: RecordStoredIndexVerification").
		WithArgs("key-a|media-a|46800", "", "", "hash-a", "tenant-1", "key-a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("name: RecordStoredIndexVerification").
		WithArgs("key-b|media-b|46800", StoredIndexDuration, sqlmock.AnyArg(), "hash-b", "tenant-1", "key-b").WillReturnResult(sqlmock.NewResult(0, 1))
	pass, err := VerifyStoredIndexes(t.Context(), db, "", 10, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if pass.Verified != 2 || pass.Unread != 1 || pass.Next != "" {
		t.Fatalf("pass=%+v, want 2 read, 1 unread, the end reached", pass)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

var storedIndexColumns = []string{"artifact_hash", "tenant_id", "artifact_type", "active_dtsh_key", "duration_ms", "size_bytes", "format",
	"dtsh_version", "media_key", "index_media_key", "dtsh_repair_attempts", "dtsh_repair_after", "verified_for"}

// An incremental index whose attempt was claimed for media that has since been
// replaced describes the previous version: the completion publishes nothing and
// fails the attempt, so the replaced media's index is claimed afresh.
func TestSyncCompletionRefusesAnIndexOfReplacedMedia(t *testing.T) {
	mock, s3Mock, _ := setupArtifactTestDeps(t)
	s3Mock.headObjectInfoFn = stagingHead(1024, true, 512)
	checks := 0
	checkStagedIndex = func(context.Context, string, string, string) (string, error) { checks++; return "", nil }
	expectMetadata(mock, "hash-d", "req-d", "node-1", "vod", "vod-int", "mkv", "tenant-1", "", "tenant-1/vods/hash-d/hash-d.mkv.att-2", "synced",
		"tenant-1/vods/hash-d/hash-d.mkv", "", "", "req-d", "tenant-1/vods/hash-d/hash-d.mkv.att-1")
	mock.ExpectBegin()
	mock.ExpectQuery("UPDATE foghorn.artifacts.*dtsh_status = 'failed'.*RETURNING").
		WithArgs("index built from replaced media", "hash-d", "req-d", "node-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"sync_object_key"}).AddRow(""))
	mock.ExpectCommit()
	processSyncComplete(&ipcpb.SyncComplete{
		AssetHash: "hash-d", Status: "success", RequestId: "req-d", DtshIncluded: true, IndexVersion: new(int64(9)),
	}, "node-1", logging.NewLogger())
	if len(s3Mock.promoteCalls) != 0 || checks != 0 {
		t.Fatalf("promoted %v after %d index checks: an index of replaced media was published", s3Mock.promoteCalls, checks)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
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
