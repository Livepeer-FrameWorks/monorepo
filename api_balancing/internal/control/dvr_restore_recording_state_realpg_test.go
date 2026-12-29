//go:build schema_verify

package control

import (
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A restarted Helmsman adopts a recording whose writer is gone only when
// Foghorn says the recording is still open on that node, so the restart
// reconciliation answer carries the recording's status and dispatch node to
// its owner and to no other node.
func TestRestoreLookupReportsRecordingState_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev, prevBG := db, bgDB
	SetDB(conn)
	bgDB = nil
	t.Cleanup(func() { SetDB(prev); bgDB = prevBG })

	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	for hash, status := range map[string]string{
		"dvrrestorestate00000000000000001": "recording",
		"dvrrestorestate00000000000000002": "stopping",
		"dvrrestorestate00000000000000003": "completed",
	} {
		insertReplayRecording(t, conn, replayRecording{hash: hash, status: status, segment: "uploaded", start: start, end: start.Add(time.Minute)})
	}
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET ended_at = NULL WHERE status <> 'completed'`); err != nil {
		t.Fatal(err)
	}
	lookup := func(hash, node string) *ipcpb.RestoreLocalSegmentIndexResponse {
		t.Helper()
		stream := &fakeControlStream{}
		processRestoreLocalSegmentIndexRequest(&ipcpb.RestoreLocalSegmentIndexRequest{
			RequestId: "r", DvrHash: hash, SegmentNames: []string{"segment.ts"}, NodeId: node,
		}, node, stream, logging.NewLogger())
		return restoreLookupReply(t, stream)
	}
	for hash, want := range map[string]string{
		"dvrrestorestate00000000000000001": "recording",
		"dvrrestorestate00000000000000002": "stopping",
		"dvrrestorestate00000000000000003": "completed",
	} {
		reply := lookup(hash, "owner")
		if reply.GetRecordingStatus() != want || reply.GetRecordingNodeId() != "owner" || len(reply.GetSegments()) != 1 {
			t.Fatalf("%s answered status %q node %q with %d segments, want %q on owner with its segment",
				hash, reply.GetRecordingStatus(), reply.GetRecordingNodeId(), len(reply.GetSegments()), want)
		}
	}
	if reply := lookup("dvrrestorestate00000000000000001", "other"); reply.GetRecordingStatus() != "" || reply.GetRecordingNodeId() != "" || len(reply.GetSegments()) != 0 {
		t.Fatalf("another node learned the recording: %+v", reply)
	}
}
