package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// canDeleteForSyncedDVR runs a CanDelete for a finalized, synced DVR whose
// catalog s3_url is the recording prefix, with the segment ledger recording
// the objects of storedSegments as stored, awaitedHolders holding segments that
// have not reached storage, and S3 holding the given object keys.
func canDeleteForSyncedDVR(t *testing.T, storedSegments, s3Keys []string, awaitedHolders ...string) *ipcpb.CanDeleteResponse {
	t.Helper()
	const prefix = "dvr/tenant-1/live+stream/dvrhash0123456789"
	prevRepo, prevS3, prevDB := artifactRepo, s3Client, db
	artifactRepo = &mockArtifactRepo{
		getArtifactSyncInfoFn: func(_ context.Context, hash string) (*state.ArtifactSyncInfo, error) {
			return &state.ArtifactSyncInfo{
				ArtifactHash:    hash,
				ArtifactType:    "dvr",
				LifecycleStatus: "completed",
				SyncStatus:      "synced",
				S3URL:           "s3://frameworks/" + prefix,
			}, nil
		},
	}
	s3Client = &mockS3Client{
		listPrefixFn: func(_ context.Context, p string) ([]string, error) {
			var out []string
			for _, k := range s3Keys {
				if strings.HasPrefix(k, p) {
					out = append(out, k)
				}
			}
			return out, nil
		},
		existsFn: func(_ context.Context, key string) (bool, error) {
			return slices.Contains(s3Keys, key), nil
		},
	}
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	stored := sqlmock.NewRows([]string{"s3_key"})
	for _, key := range storedSegments {
		stored.AddRow(key)
	}
	mock.ExpectQuery(`name: ListStoredDVRSegmentKeys`).
		WithArgs("dvrhash0123456789").
		WillReturnRows(stored)
	holders := sqlmock.NewRows([]string{"node_id"})
	for _, h := range awaitedHolders {
		holders.AddRow(h)
	}
	mock.ExpectQuery(`SELECT DISTINCT COALESCE\(node_id, ''\)::text AS node_id\s+FROM foghorn.dvr_segments`).
		WithArgs("dvrhash0123456789").
		WillReturnRows(holders)
	db = mockDB
	t.Cleanup(func() {
		artifactRepo, s3Client, db = prevRepo, prevS3, prevDB
		_ = mockDB.Close()
	})

	stream := &fakeControlStream{}
	processCanDeleteRequest(&ipcpb.CanDeleteRequest{AssetHash: "dvrhash0123456789", NodeId: "node-1"}, "node-1", stream, logging.NewLogger())
	return stream.sent[0].GetCanDeleteResponse()
}

// A finalized DVR's durable copy is its segment objects under the recording
// prefix; no object equals the prefix itself. CanDelete must approve the local
// copy once S3 holds every uploaded ledger segment.
func TestProcessCanDelete_DVRPrefixVerifiedBySegmentObjects(t *testing.T) {
	resp := canDeleteForSyncedDVR(t, dvrSegmentKeys(1, 2), dvrSegmentKeys(1, 2))
	if resp == nil || !resp.GetSafeToDelete() || resp.GetReason() != "synced_verified" {
		t.Fatalf("response=%+v, want safe synced_verified", resp)
	}
}

// dvrSegmentKeys names the objects of the test recording's numbered segments.
func dvrSegmentKeys(numbers ...int) []string {
	keys := make([]string, len(numbers))
	for i, n := range numbers {
		keys[i] = fmt.Sprintf("dvr/tenant-1/live+stream/dvrhash0123456789/segments/seg-%04d.ts", n)
	}
	return keys
}

// The durable copy is the object of each stored ledger segment, matched key by
// key: another object under the recording's prefix, such as a stale upload of
// a segment the ledger no longer stores, does not stand in for a missing one.
// A stored segment whose object lies outside the listed prefix is looked up on
// its own.
func TestProcessCanDelete_DVRMatchesEveryStoredSegmentObject(t *testing.T) {
	t.Run("a stale object in place of a missing one", func(t *testing.T) {
		resp := canDeleteForSyncedDVR(t, dvrSegmentKeys(1, 2), append(dvrSegmentKeys(1),
			"dvr/tenant-1/live+stream/dvrhash0123456789/segments/stale.ts"))
		if resp == nil || resp.GetSafeToDelete() || resp.GetReason() != "s3_object_missing" {
			t.Fatalf("response=%+v, want unsafe s3_object_missing", resp)
		}
	})
	t.Run("a stored object outside the prefix", func(t *testing.T) {
		moved := "dvr/tenant-1/live+renamed/dvrhash0123456789/segments/seg-0002.ts"
		resp := canDeleteForSyncedDVR(t, append(dvrSegmentKeys(1), moved), append(dvrSegmentKeys(1), moved))
		if resp == nil || !resp.GetSafeToDelete() || resp.GetReason() != "synced_verified" {
			t.Fatalf("response=%+v, want safe synced_verified", resp)
		}
	})
}

func TestProcessCanDelete_DVRRejectedWhenUploadedSegmentMissingFromS3(t *testing.T) {
	resp := canDeleteForSyncedDVR(t, dvrSegmentKeys(1, 2, 3), []string{
		"dvr/tenant-1/live+stream/dvrhash0123456789/segments/seg-0001.ts",
		"dvr/tenant-1/live+stream/dvrhash0123456789/segments/seg-0002.ts",
		// A sibling recording whose hash shares the prefix must not count.
		"dvr/tenant-1/live+stream/dvrhash0123456789x/segments/seg-0003.ts",
	})
	if resp == nil || resp.GetSafeToDelete() || resp.GetReason() != "s3_object_missing" {
		t.Fatalf("response=%+v, want unsafe s3_object_missing", resp)
	}
}

// A reclaimed segment's object left S3 when the finalized chapter that owns it
// took its media, so the durable copy needs objects only for the segments
// still uploaded.
func TestProcessCanDelete_DVRReclaimedSegmentsNeedNoObjects(t *testing.T) {
	resp := canDeleteForSyncedDVR(t, dvrSegmentKeys(6), dvrSegmentKeys(6))
	if resp == nil || !resp.GetSafeToDelete() || resp.GetReason() != "synced_verified" {
		t.Fatalf("response=%+v, want safe synced_verified", resp)
	}
}

// A recording settles as synced once any of its segments is stored, while the
// node can still hold segments whose upload never finished: pending, or
// presumed lost (upload_unfinished) by the finalize upload window and still
// awaited. Those files are the only copy of that media, so CanDelete must not
// approve removing the node's recording directory while it holds one, however
// many of the stored segments S3 verifies.
func TestProcessCanDelete_DVRRefusedWhileNodeHoldsAwaitedSegments(t *testing.T) {
	keys := []string{
		"dvr/tenant-1/live+stream/dvrhash0123456789/segments/seg-0001.ts",
		"dvr/tenant-1/live+stream/dvrhash0123456789/segments/seg-0002.ts",
	}
	for name, holder := range map[string]string{"this node": "node-1", "a row without its node": ""} {
		t.Run(name, func(t *testing.T) {
			resp := canDeleteForSyncedDVR(t, keys, keys, holder)
			if resp == nil || resp.GetSafeToDelete() || resp.GetReason() != "dvr_segments_awaiting_upload" {
				t.Fatalf("response=%+v, want unsafe dvr_segments_awaiting_upload", resp)
			}
		})
	}
	t.Run("another node", func(t *testing.T) {
		resp := canDeleteForSyncedDVR(t, keys, keys, "node-2")
		if resp == nil || !resp.GetSafeToDelete() {
			t.Fatalf("response=%+v, want safe: another node's awaited segments are not in this node's directory", resp)
		}
	})
}
