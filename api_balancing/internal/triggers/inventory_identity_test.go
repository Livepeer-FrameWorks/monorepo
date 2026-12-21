package triggers

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A node of tenant A lists a file under the name of tenant B's stream and ties
// it to tenant A's public stream. Tenant B's stream must keep its own owner and
// its viewer policy.
func TestInventoryReportCannotChangeWhoOwnsAStream(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(sm.Shutdown)
	sm.SetNodeInfo("hostile-a", "https://hostile-a.example.com", true, nil, nil, "", "", nil)
	sm.TouchNode("hostile-a", true)
	if err := sm.SetNodeArtifacts("hostile-a", []*ipcpb.StoredArtifact{
		{ClipHash: "victim-stream", StreamName: "live+attacker-stream", FilePath: "/d/x.mp4"},
	}, state.ArtifactReportOrder{Fence: 1, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if node, _ := sm.FindNodeByArtifactHash("victim-stream"); node == "" {
		t.Fatal("the hostile report is not in the inventory, so this test proves nothing")
	}

	p := newTestProcessor(t)
	client, cleanup := setupCommodoreResolveIdentifierClient(t, &commodorepb.ResolveIdentifierResponse{
		Found: true, TenantId: "tenant-b", StreamId: "stream-b", InternalName: "victim-stream", RequiresAuth: true,
	}, nil)
	t.Cleanup(cleanup)
	p.commodoreClient = client
	p.streamCache.Set(streamContextCacheKey("live+attacker-stream"), streamContext{
		TenantID: "tenant-a", StreamID: "stream-a", RequiresAuthKnown: true,
	}, time.Minute)

	info, err := p.getStreamContext(context.Background(), "live+victim-stream")
	if err != nil {
		t.Fatal(err)
	}
	if info.TenantID != "tenant-b" || !info.RequiresAuth {
		t.Fatalf("stream context = tenant %q, requires auth %v; want tenant-b with viewer auth", info.TenantID, info.RequiresAuth)
	}
}

// An artifact this cell has a row for resolves through its parent stream's
// cached context without asking Commodore, whichever nodes hold it.
func TestArtifactContextComesFromTheCellsOwnRow(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	previous := control.GetDB()
	control.SetDB(db)
	t.Cleanup(func() { control.SetDB(previous); _ = db.Close() })
	mock.ExpectQuery("FROM foghorn.artifacts").WithArgs("clip-1").WillReturnRows(
		sqlmock.NewRows([]string{"format", "artifact_type", "stream_internal_name", "authoritative_cluster", "federated_pointer"}).
			AddRow("mp4", "clip", "parent-stream", "", false))

	p := newTestProcessor(t)
	p.streamCache.Set(streamContextCacheKey("live+parent-stream"), streamContext{TenantID: "tenant-b", StreamID: "stream-b"}, time.Minute)
	info, err := p.getStreamContext(context.Background(), "vod+clip-1")
	if err != nil {
		t.Fatal(err)
	}
	if info.TenantID != "tenant-b" || info.ArtifactHash != "clip-1" {
		t.Fatalf("artifact context = %+v, want tenant-b's clip-1", info)
	}
}
