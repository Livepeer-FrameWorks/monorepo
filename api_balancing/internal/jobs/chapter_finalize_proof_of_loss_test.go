package jobs

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/DATA-DOG/go-sqlmock"
)

var proofOfLossSegmentCols = []string{
	"artifact_hash", "segment_name", "sequence",
	"media_start_ms", "media_end_ms", "duration_ms",
	"size_bytes", "s3_key", "status", "drop_reason",
	"created_at", "uploaded_at", "deleted_local_at", "dropped_at", "node_id",
}

// newProofOfLossDispatch returns a queue whose parent DVR is a stopped
// recording on recordingNode with the given retention horizon (nil = keep
// forever), the control-DB mock, and the chapter, which ended endedAgo ago.
// recordingNode is not alive in the state manager and the cell has no other
// processing node, so a chapter that is not failed or awaited goes on to look
// for an alternate node, finds none, and waits for the next tick.
func newProofOfLossDispatch(t *testing.T, recordingNode string, retentionUntil any, endedAgo time.Duration) (*ChapterFinalizationQueue, sqlmock.Sqlmock, control.DVRChapterRow) {
	t.Helper()
	controlMock := withControlDB(t)
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	prevPresign := presignArtifactGET
	t.Cleanup(func() { presignArtifactGET = prevPresign })
	presignArtifactGET = func(_ context.Context, key string) (string, error) { return "https://s3.example/" + key, nil }

	mockDB, qmock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := qmock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		mockDB.Close()
	})
	parentCols := []string{
		"tenant_id", "user_id", "stream_id", "stream_internal_name",
		"origin_cluster_id", "storage_cluster_id", "retention_until", "recording_node",
		"recording_active", "started_at_ms",
	}
	qmock.ExpectQuery(`FROM foghorn\.artifacts`).WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows(parentCols).
			AddRow("tenant-1", "user-1", "stream-1", "stream-int", "cluster-1", "cluster-1", retentionUntil, recordingNode, false, int64(0)))

	end := time.Now().Add(-endedAgo).UnixMilli()
	c := control.DVRChapterRow{ChapterID: "chap-1", ArtifactHash: "dvrhash", StartMs: end - 4000, EndMs: end, CreatedAt: time.Now().Add(-endedAgo)}
	return &ChapterFinalizationQueue{db: mockDB, logger: logging.NewLogger()}, controlMock, c
}

func withNodeMembership(t *testing.T, membership control.NodeMembership) *int {
	t.Helper()
	calls := 0
	prev := recordingNodeMembership
	t.Cleanup(func() { recordingNodeMembership = prev })
	recordingNodeMembership = func(context.Context, string) control.NodeMembership {
		calls++
		return membership
	}
	return &calls
}

// A segment only its recording node holds stays awaited however long that
// node is offline, as long as it is still a member of its cluster: its disk
// still holds the bytes. The chapter is neither failed nor stripped of it.
func TestDispatchChapter_OfflineMemberNodeKeepsSegmentAwaitedPastFourHours(t *testing.T) {
	q, controlMock, c := newProofOfLossDispatch(t, "node-1", nil, 5*time.Hour)
	now := time.Now()
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", c.StartMs, c.EndMs).
		WillReturnRows(sqlmock.NewRows(proofOfLossSegmentCols).
			AddRow("dvrhash", "s0", int64(0), c.StartMs, c.StartMs+2000, int64(2000), nil, "k0", "uploaded", nil, now, now, nil, nil, nil).
			AddRow("dvrhash", "s1", int64(1), c.StartMs+2000, c.EndMs, int64(2000), nil, "k1", "pending", nil, now, nil, nil, nil, "node-1"))
	controlMock.ExpectQuery(`SELECT DISTINCT COALESCE\(node_id, ''\)`).WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter: %v", err)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A recording node removed from its cluster never returns: the segments only
// it held are recorded lost (a permanent gap) before the chapter is built.
func TestDispatchChapter_RemovedNodeSettlesAwaitedSegmentsAsLost(t *testing.T) {
	calls := withNodeMembership(t, control.NodeMembershipRemoved)
	q, controlMock, c := newProofOfLossDispatch(t, "node-1", nil, time.Minute)
	now := time.Now()
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", c.StartMs, c.EndMs).
		WillReturnRows(sqlmock.NewRows(proofOfLossSegmentCols).
			AddRow("dvrhash", "s0", int64(0), c.StartMs, c.StartMs+2000, int64(2000), nil, "k0", "uploaded", nil, now, now, nil, nil, nil).
			AddRow("dvrhash", "s1", int64(1), c.StartMs+2000, c.EndMs, int64(2000), nil, "k1", "lost_local", control.DVRSegmentDropUploadUnfinished, now, nil, nil, now, "node-1"))
	controlMock.ExpectQuery(`SELECT DISTINCT COALESCE\(node_id, ''\)`).WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))
	controlMock.ExpectExec(`UPDATE foghorn\.dvr_segments\s+SET status = 'lost_local', drop_reason = \$1::text`).
		WithArgs(control.DVRSegmentDropNodeRemoved, "dvrhash", "node-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", c.StartMs, c.EndMs).
		WillReturnRows(sqlmock.NewRows(proofOfLossSegmentCols).
			AddRow("dvrhash", "s0", int64(0), c.StartMs, c.StartMs+2000, int64(2000), nil, "k0", "uploaded", nil, now, now, nil, nil, nil).
			AddRow("dvrhash", "s1", int64(1), c.StartMs+2000, c.EndMs, int64(2000), nil, "k1", "lost_local", control.DVRSegmentDropNodeRemoved, now, nil, nil, now, nil))

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("membership lookups = %d, want 1", *calls)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An offline node that is still a member proves nothing: its segments are not
// recorded lost.
func TestDispatchChapter_MemberNodeSettlesNothing(t *testing.T) {
	calls := withNodeMembership(t, control.NodeMembershipMember)
	q, controlMock, c := newProofOfLossDispatch(t, "node-1", nil, 30*24*time.Hour)
	now := time.Now()
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", c.StartMs, c.EndMs).
		WillReturnRows(sqlmock.NewRows(proofOfLossSegmentCols).
			AddRow("dvrhash", "s0", int64(0), c.StartMs, c.StartMs+2000, int64(2000), nil, "k0", "uploaded", nil, now, now, nil, nil, nil).
			AddRow("dvrhash", "s1", int64(1), c.StartMs+2000, c.EndMs, int64(2000), nil, "k1", "lost_local", control.DVRSegmentDropUploadUnfinished, now, nil, nil, now, "node-1"))
	controlMock.ExpectQuery(`SELECT DISTINCT COALESCE\(node_id, ''\)`).WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("membership lookups = %d, want 1", *calls)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The recording's retention end is proof too: its awaited segments become a
// permanent gap even while their node is still a member.
func TestDispatchChapter_RetentionEndSettlesAwaitedSegmentsAsLost(t *testing.T) {
	calls := withNodeMembership(t, control.NodeMembershipMember)
	q, controlMock, c := newProofOfLossDispatch(t, "node-1", time.Now().Add(-time.Hour), time.Minute)
	now := time.Now()
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", c.StartMs, c.EndMs).
		WillReturnRows(sqlmock.NewRows(proofOfLossSegmentCols).
			AddRow("dvrhash", "s0", int64(0), c.StartMs, c.StartMs+2000, int64(2000), nil, "k0", "uploaded", nil, now, now, nil, nil, nil).
			AddRow("dvrhash", "s1", int64(1), c.StartMs+2000, c.EndMs, int64(2000), nil, "k1", "pending", nil, now, nil, nil, nil, "node-1"))
	controlMock.ExpectExec(`UPDATE foghorn\.dvr_segments\s+SET status = 'lost_local', drop_reason = \$1::text`).
		WithArgs(control.DVRSegmentDropRetentionExpired, "dvrhash").
		WillReturnResult(sqlmock.NewResult(0, 1))
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", c.StartMs, c.EndMs).
		WillReturnRows(sqlmock.NewRows(proofOfLossSegmentCols).
			AddRow("dvrhash", "s0", int64(0), c.StartMs, c.StartMs+2000, int64(2000), nil, "k0", "uploaded", nil, now, now, nil, nil, nil).
			AddRow("dvrhash", "s1", int64(1), c.StartMs+2000, c.EndMs, int64(2000), nil, "k1", "lost_local", control.DVRSegmentDropRetentionExpired, now, nil, nil, now, nil))

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter: %v", err)
	}
	if *calls != 0 {
		t.Fatalf("membership lookups = %d, want 0: the retention end already proves the loss", *calls)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A segment the node reported missing is already a proven loss: nothing is
// awaited, no membership is asked, and the chapter is built without it.
func TestDispatchChapter_NodeReportedLossIsNotAwaited(t *testing.T) {
	calls := withNodeMembership(t, control.NodeMembershipMember)
	q, controlMock, c := newProofOfLossDispatch(t, "node-1", nil, time.Minute)
	now := time.Now()
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", c.StartMs, c.EndMs).
		WillReturnRows(sqlmock.NewRows(proofOfLossSegmentCols).
			AddRow("dvrhash", "s0", int64(0), c.StartMs, c.StartMs+2000, int64(2000), nil, "k0", "uploaded", nil, now, now, nil, nil, nil).
			AddRow("dvrhash", "s1", int64(1), c.StartMs+2000, c.EndMs, int64(2000), nil, "k1", "lost_local", "missing_pre_upload", now, nil, nil, now, nil))

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter: %v", err)
	}
	if *calls != 0 {
		t.Fatalf("membership lookups = %d, want 0", *calls)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// With nothing of the chapter in storage and its segments still able to
// arrive, the chapter waits for them instead of failing.
func TestDispatchChapter_NothingStoredYetWaits(t *testing.T) {
	withNodeMembership(t, control.NodeMembershipMember)
	q, controlMock, c := newProofOfLossDispatch(t, "node-1", nil, 5*time.Hour)
	now := time.Now()
	controlMock.ExpectQuery(`FROM foghorn\.dvr_segments`).WithArgs("dvrhash", c.StartMs, c.EndMs).
		WillReturnRows(sqlmock.NewRows(proofOfLossSegmentCols).
			AddRow("dvrhash", "s0", int64(0), c.StartMs, c.EndMs, int64(4000), nil, "k0", "pending", nil, now, nil, nil, nil, "node-1"))
	controlMock.ExpectQuery(`SELECT DISTINCT COALESCE\(node_id, ''\)`).WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))

	if err := q.dispatchChapter(context.Background(), c); err != nil {
		t.Fatalf("dispatchChapter: %v", err)
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestIsAwaitedDVRSegment(t *testing.T) {
	cases := []struct {
		status, reason string
		want           bool
	}{
		{"pending", "", true},
		{"failed_upload", "", true},
		{"lost_local", control.DVRSegmentDropUploadUnfinished, true},
		{"lost_local", "missing_pre_upload", false},
		{"lost_local", "disk_pressure", false},
		{"lost_local", control.DVRSegmentDropNodeRemoved, false},
		{"lost_local", control.DVRSegmentDropRetentionExpired, false},
		{"uploaded", "", false},
		{"deleted_local", "", false},
		{"reclaimed", "", false},
	}
	for _, tc := range cases {
		if got := control.IsAwaitedDVRSegment(tc.status, tc.reason); got != tc.want {
			t.Errorf("IsAwaitedDVRSegment(%q, %q) = %v, want %v", tc.status, tc.reason, got, tc.want)
		}
	}
}

func withNodeMemberships(t *testing.T, memberships map[string]control.NodeMembership) {
	t.Helper()
	prev := recordingNodeMembership
	t.Cleanup(func() { recordingNodeMembership = prev })
	recordingNodeMembership = func(_ context.Context, nodeID string) control.NodeMembership {
		return memberships[nodeID]
	}
}

// A recording that moved nodes keeps awaited segments on the node that
// recorded them. Each is judged by its own holder: the removed earlier node's
// segments become a permanent gap while the current member's stay awaited.
func TestSettleAwaitedSegments_JudgesEachSegmentByItsHolder(t *testing.T) {
	controlMock := withControlDB(t)
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	withNodeMemberships(t, map[string]control.NodeMembership{
		"earlier": control.NodeMembershipRemoved,
		"current": control.NodeMembershipMember,
	})
	controlMock.ExpectQuery(`SELECT DISTINCT COALESCE\(node_id, ''\)`).WithArgs("dvrhash").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("earlier").AddRow("current"))
	controlMock.ExpectExec(`UPDATE foghorn\.dvr_segments\s+SET status = 'lost_local'`).
		WithArgs(control.DVRSegmentDropNodeRemoved, "dvrhash", "earlier").
		WillReturnResult(sqlmock.NewResult(0, 2))

	settled, err := settleAwaitedSegments(context.Background(), logging.NewLogger(), "dvrhash", sql.NullTime{})
	if err != nil {
		t.Fatal(err)
	}
	if !settled {
		t.Fatal("the removed earlier node's segments must be recorded lost")
	}
	if err := controlMock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A row recorded before segments carried their node may sit on any node that
// held the recording, so it is settled only once all of them are removed.
func TestSettleAwaitedSegments_LegacyRowNeedsEveryRecordingNodeRemoved(t *testing.T) {
	for _, tc := range []struct {
		name        string
		memberships map[string]control.NodeMembership
		settles     bool
	}{
		{"one node still a member", map[string]control.NodeMembership{"a": control.NodeMembershipRemoved, "b": control.NodeMembershipMember}, false},
		{"every node removed", map[string]control.NodeMembership{"a": control.NodeMembershipRemoved, "b": control.NodeMembershipRemoved}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controlMock := withControlDB(t)
			t.Cleanup(func() { state.ResetDefaultManagerForTests() })
			withNodeMemberships(t, tc.memberships)
			controlMock.ExpectQuery(`SELECT DISTINCT COALESCE\(node_id, ''\)`).WithArgs("dvrhash").
				WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow(""))
			controlMock.ExpectQuery(`SELECT DISTINCT node_id FROM foghorn\.artifact_nodes`).WithArgs("dvrhash").
				WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("a").AddRow("b"))
			if tc.settles {
				controlMock.ExpectExec(`UPDATE foghorn\.dvr_segments\s+SET status = 'lost_local'`).
					WithArgs(control.DVRSegmentDropNodeRemoved, "dvrhash", "").
					WillReturnResult(sqlmock.NewResult(0, 1))
			}
			settled, err := settleAwaitedSegments(context.Background(), logging.NewLogger(), "dvrhash", sql.NullTime{})
			if err != nil {
				t.Fatal(err)
			}
			if settled != tc.settles {
				t.Fatalf("settled = %v, want %v", settled, tc.settles)
			}
			if err := controlMock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
