package control

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func restoreLookupReply(t *testing.T, stream *fakeControlStream) *ipcpb.RestoreLocalSegmentIndexResponse {
	t.Helper()
	if len(stream.sent) != 1 || stream.sent[0].GetRestoreLocalSegmentIndexResponse() == nil {
		t.Fatalf("sent %d messages, want one restore reply", len(stream.sent))
	}
	return stream.sent[0].GetRestoreLocalSegmentIndexResponse()
}

// A lookup Foghorn could not run answers unavailable, not with an empty ledger:
// Helmsman reads missing names as untracked files, indexes them as orphans and
// asks to insert or drop ledger rows for them.
func TestRestoreLookupThatCannotReadTheLedgerAnswersUnavailable(t *testing.T) {
	previousDB, previousBG := db, bgDB
	db, bgDB = nil, nil
	t.Cleanup(func() { db, bgDB = previousDB, previousBG })

	stream := &fakeControlStream{}
	processRestoreLocalSegmentIndexRequest(&ipcpb.RestoreLocalSegmentIndexRequest{
		RequestId: "r-1", DvrHash: "dvr-1", SegmentNames: []string{"seg-1.ts"},
	}, "edge-1", stream, logging.NewLogger())

	if reply := restoreLookupReply(t, stream); !reply.GetUnavailable() || len(reply.GetSegments()) != 0 {
		t.Fatalf("reply = %+v, want unavailable with no segments", reply)
	}
}

func TestRestoreLookupThatGetsNoSlotAnswersUnavailable(t *testing.T) {
	previousTimeout := restoreLookupTimeout
	restoreLookupTimeout = 50 * time.Millisecond
	t.Cleanup(func() { restoreLookupTimeout = previousTimeout })
	for range restoreLookupsPerNode {
		release, ok := acquireRestoreLookupSlot(context.Background(), "edge-busy")
		if !ok {
			t.Fatal("could not take a lookup slot")
		}
		t.Cleanup(release)
	}

	stream := &fakeControlStream{}
	processRestoreLocalSegmentIndexRequest(&ipcpb.RestoreLocalSegmentIndexRequest{
		RequestId: "r-2", DvrHash: "dvr-1", SegmentNames: []string{"seg-1.ts"},
	}, "edge-busy", stream, logging.NewLogger())

	if reply := restoreLookupReply(t, stream); !reply.GetUnavailable() {
		t.Fatalf("reply = %+v, want unavailable", reply)
	}
}
