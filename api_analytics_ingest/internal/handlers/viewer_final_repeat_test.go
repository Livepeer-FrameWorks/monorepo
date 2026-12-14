package handlers

import (
	"context"
	"testing"

	"github.com/google/uuid"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func viewerEndTrigger(tenantID, clusterID string) *ipcpb.MistTrigger {
	return &ipcpb.MistTrigger{
		TriggerType: "USER_END",
		NodeId:      "node-1",
		TenantId:    &tenantID,
		ClusterId:   &clusterID,
		TriggerPayload: &ipcpb.MistTrigger_ViewerDisconnect{ViewerDisconnect: &ipcpb.ViewerDisconnectTrigger{
			SessionId: "sess-1",
			Duration:  100,
			UpBytes:   3000,
			DownBytes: 5000,
		}},
	}
}

// The edge resends a durable USER_END until a Foghorn acknowledges it, so an
// end whose acknowledgement was lost reaches Periscope again under the same
// source_event_id, and possibly with other record bytes. When the projected
// fact already carries its rated values, the repeat writes no second row.
func TestRepeatedViewerEndWithTheProjectedValuesWritesNoRow(t *testing.T) {
	tenantID := uuid.New()
	// Prior projection: duration, uploaded (Mist down), downloaded (Mist up), cluster, version.
	h, batch := newDivergenceHandler([]any{uint32(100), uint64(5000), uint64(3000), "c1", int64(1000)})
	if err := h.projectViewerSessionFinal(context.Background(), viewerEndTrigger(tenantID.String(), "c1"), "evt-1", 1_000_000, 2000); err != nil {
		t.Fatal(err)
	}
	if len(batch.rows) != 0 {
		t.Fatalf("repeated USER_END wrote %d rows, want none", len(batch.rows))
	}
}

func TestRepeatedViewerEndThatChangesTheFactIsWrittenAfterItsDivergence(t *testing.T) {
	tenantID := uuid.New()
	h, batch := newDivergenceHandler([]any{uint32(100), uint64(5000), uint64(3000), "old-cluster", int64(1000)})
	if err := h.projectViewerSessionFinal(context.Background(), viewerEndTrigger(tenantID.String(), "c1"), "evt-1", 1_000_000, 2000); err != nil {
		t.Fatal(err)
	}
	// One projection_divergences row, then the corrected projection.
	if len(batch.rows) != 2 {
		t.Fatalf("correcting USER_END wrote %d rows, want a divergence and the projection", len(batch.rows))
	}
}

func TestFirstViewerEndIsProjected(t *testing.T) {
	tenantID := uuid.New()
	h, batch := newDivergenceHandler(nil)
	if err := h.projectViewerSessionFinal(context.Background(), viewerEndTrigger(tenantID.String(), "c1"), "evt-1", 1_000_000, 2000); err != nil {
		t.Fatal(err)
	}
	if len(batch.rows) != 1 {
		t.Fatalf("first USER_END wrote %d rows, want its projection", len(batch.rows))
	}
}
