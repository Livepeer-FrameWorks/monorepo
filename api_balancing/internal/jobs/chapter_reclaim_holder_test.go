package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// heldSegmentRows lists segments of one frozen chapter ch-1 whose artifact
// holds [0, 12000), each on the node given ("" for a row recorded before
// segments carried their node).
func heldSegmentRows(status string, segments ...[2]string) *sqlmock.Rows {
	rows := sqlmock.NewRows(reclaimCandidateColumns)
	for i, seg := range segments {
		start := int64(i) * 3000
		rows.AddRow(seg[0], "dvr/"+seg[0], int64(i), start, start+3000, time.Unix(0, 0),
			status, "", true, "ch-1", "frozen", int64(0), int64(12000), int64(3), "{}", nil, false, seg[1])
	}
	return rows
}

func touchAliveNodes(t *testing.T, alive ...string) {
	t.Helper()
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	for _, nodeID := range alive {
		sm.TouchNode(nodeID, true)
	}
}

// A recording that moved from node-old to node-new keeps its earlier segments
// on node-old. Each segment's local delete goes to the node that holds it;
// ordering every delete on the latest node would have that node report files
// it never had as deleted, and their only local copy would stay on node-old.
func TestChapterReclaimOrdersEachLocalDeleteOnItsHoldingNode(t *testing.T) {
	mock := withControlDB(t)
	touchAliveNodes(t, "node-old", "node-new")
	orders := map[string][]string{}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{DB: control.GetDB(), Logger: logging.NewLogger(), S3Delete: &recordingDeleter{}})
	s.sendReclaim = func(nodeID string, req *ipcpb.ReclaimDVRSegment) error {
		orders[nodeID] = append(orders[nodeID], req.GetSegmentNames()...)
		return nil
	}
	c := control.DVRChapterRow{ChapterID: "ch-1", ArtifactHash: "dvr-1", StartMs: 0, EndMs: 12000, State: "frozen",
		SourceMaxSequence: sql.NullInt64{Int64: 1 << 40, Valid: true}, FrozenAt: sql.NullTime{Time: time.Now(), Valid: true}}
	segments := [][2]string{{"old-0.ts", "node-old"}, {"old-1.ts", "node-old"}, {"new-2.ts", "node-new"}}

	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(12000), int64(0), statusSetArg{want: chapterReclaimUnsettledStatuses}).
		WillReturnRows(heldSegmentRows("uploaded", segments...))
	mock.ExpectExec(`UPDATE foghorn.dvr_chapters SET reclaim_started_at = NOW\(\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM foghorn.artifact_nodes`).WithArgs("dvr-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-new").AddRow("node-old"))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(12000), int64(0), statusSetArg{want: []string{"uploaded", "pending", "failed_upload"}}).
		WillReturnRows(heldSegmentRows("uploaded", segments...))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).
		WithArgs("dvr-1", int64(12000), int64(0), statusSetArg{want: []string{"deleted_local", "orphan_unreachable", "lost_local"}}).
		WillReturnRows(heldSegmentRows("deleted_local"))
	mock.ExpectQuery(`LEFT JOIN LATERAL`).WillReturnRows(heldSegmentRows("uploaded", segments...))

	if err := s.reclaimChapter(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(orders["node-old"], []string{"old-0.ts", "old-1.ts"}) || !slices.Equal(orders["node-new"], []string{"new-2.ts"}) {
		t.Fatalf("delete orders %v; want old-0.ts, old-1.ts on node-old and new-2.ts on node-new", orders)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPlanLocalDeletesFollowsEachHolder(t *testing.T) {
	seg := func(name, nodeID string) evictableSegment { return evictableSegment{name: name, nodeID: nodeID} }
	tests := []struct {
		name           string
		alive          []string
		memberships    map[string]control.NodeMembership
		recordingNodes []string
		pending        []evictableSegment
		wantOrders     map[string][]string
		wantOrphaned   []string
		wantAwaiting   []string
	}{
		{
			name:           "an earlier node offline but still a member waits; the live node's segments go on",
			alive:          []string{"node-new"},
			memberships:    map[string]control.NodeMembership{"node-old": control.NodeMembershipMember},
			recordingNodes: []string{"node-new", "node-old"},
			pending:        []evictableSegment{seg("old-0.ts", "node-old"), seg("new-1.ts", "node-new")},
			wantOrders:     map[string][]string{"node-new": {"new-1.ts"}},
			wantAwaiting:   []string{"node-old"},
		},
		{
			name:           "an earlier node removed from its cluster orphans only its own segments",
			alive:          []string{"node-new"},
			memberships:    map[string]control.NodeMembership{"node-old": control.NodeMembershipRemoved},
			recordingNodes: []string{"node-new", "node-old"},
			pending:        []evictableSegment{seg("old-0.ts", "node-old"), seg("new-1.ts", "node-new")},
			wantOrders:     map[string][]string{"node-new": {"new-1.ts"}},
			wantOrphaned:   []string{"old-0.ts"},
		},
		{
			name:           "a failed membership lookup proves nothing",
			memberships:    map[string]control.NodeMembership{},
			recordingNodes: []string{"node-old"},
			pending:        []evictableSegment{seg("old-0.ts", "node-old")},
			wantOrders:     map[string][]string{},
			wantAwaiting:   []string{"node-old"},
		},
		{
			name:           "a row without a node is ordered deleted on every live node of the recording",
			alive:          []string{"node-a", "node-b"},
			recordingNodes: []string{"node-a", "node-b"},
			pending:        []evictableSegment{seg("legacy-0.ts", "")},
			wantOrders:     map[string][]string{"node-a": {"legacy-0.ts"}, "node-b": {"legacy-0.ts"}},
		},
		{
			name:           "a row without a node waits while one recording node is offline but a member",
			alive:          []string{"node-a"},
			memberships:    map[string]control.NodeMembership{"node-b": control.NodeMembershipMember},
			recordingNodes: []string{"node-a", "node-b"},
			pending:        []evictableSegment{seg("legacy-0.ts", "")},
			wantOrders:     map[string][]string{},
			wantAwaiting:   []string{"node-b"},
		},
		{
			name:           "a row without a node is orphaned once every recording node is removed",
			memberships:    map[string]control.NodeMembership{"node-a": control.NodeMembershipRemoved, "node-b": control.NodeMembershipRemoved},
			recordingNodes: []string{"node-a", "node-b"},
			pending:        []evictableSegment{seg("legacy-0.ts", "")},
			wantOrders:     map[string][]string{},
			wantOrphaned:   []string{"legacy-0.ts"},
		},
		{
			name:         "a row without a node and no known recording node is orphaned",
			pending:      []evictableSegment{seg("legacy-0.ts", "")},
			wantOrders:   map[string][]string{},
			wantOrphaned: []string{"legacy-0.ts"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			touchAliveNodes(t, tt.alive...)
			withNodeMemberships(t, tt.memberships)
			s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{Logger: logging.NewLogger()})
			plan := s.planLocalDeletes(context.Background(), tt.recordingNodes, tt.pending)
			if fmt.Sprint(plan.orders) != fmt.Sprint(tt.wantOrders) {
				t.Errorf("orders = %v, want %v", plan.orders, tt.wantOrders)
			}
			if !slices.Equal(plan.orphaned, tt.wantOrphaned) {
				t.Errorf("orphaned = %v, want %v", plan.orphaned, tt.wantOrphaned)
			}
			if !slices.Equal(plan.awaiting, tt.wantAwaiting) {
				t.Errorf("awaiting = %v, want %v", plan.awaiting, tt.wantAwaiting)
			}
		})
	}
}

// Segments waiting on an offline node do not take up the pass's order cap:
// the oldest segments of live holders are ordered up to the cap.
func TestPlanLocalDeletesCapsOnlyOrderableSegments(t *testing.T) {
	touchAliveNodes(t, "node-new")
	withNodeMemberships(t, map[string]control.NodeMembership{"node-old": control.NodeMembershipMember})
	var pending []evictableSegment
	for i := range chapterReclaimOrderMax {
		pending = append(pending, evictableSegment{name: fmt.Sprintf("old-%04d.ts", i), nodeID: "node-old"})
	}
	for i := range chapterReclaimOrderMax + 10 {
		pending = append(pending, evictableSegment{name: fmt.Sprintf("new-%04d.ts", i), nodeID: "node-new"})
	}
	s := NewChapterReclaimSweep(ChapterReclaimSweepConfig{Logger: logging.NewLogger()})
	plan := s.planLocalDeletes(context.Background(), []string{"node-new", "node-old"}, pending)
	got := plan.orders["node-new"]
	if len(got) != chapterReclaimOrderMax || got[0] != "new-0000.ts" || got[len(got)-1] != fmt.Sprintf("new-%04d.ts", chapterReclaimOrderMax-1) {
		t.Fatalf("ordered %d segments on node-new (%v..), want the first %d", len(got), got[:min(1, len(got))], chapterReclaimOrderMax)
	}
	if len(plan.orders["node-old"]) != 0 {
		t.Fatalf("ordered deletes on an offline node: %d", len(plan.orders["node-old"]))
	}
}
