package state

import (
	"context"
	"testing"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

type roleRepo struct {
	ArtifactRepository
	roles chan string
}

func (r *roleRepo) WriteNodeInventory(_ context.Context, _ string, records []ArtifactRecord) (NodeInventoryWrite, error) {
	for _, record := range records {
		r.roles <- record.Role
	}
	return NodeInventoryWrite{Present: len(records)}, nil
}

func (r *roleRepo) ArtifactsNeedingDtshSync(context.Context, map[string]*int64) ([]DtshSyncNeed, error) {
	return nil, nil
}

// Other nodes read an artifact from its origin, so a node does not become one
// by saying so in its inventory.
func TestInventoryReportCannotClaimTheOriginRole(t *testing.T) {
	repo := &roleRepo{roles: make(chan string, 1)}
	sm := NewStreamStateManager()
	t.Cleanup(sm.Shutdown)
	sm.ConfigurePolicies(PoliciesConfig{ArtifactRepo: repo})
	if err := sm.SetNodeArtifacts("node", []*ipcpb.StoredArtifact{{
		ClipHash: "artifact", FilePath: "/clips/artifact.mp4", Role: ipcpb.StoredArtifact_ROLE_ORIGIN, IsComplete: true,
	}}, ArtifactReportOrder{Fence: 1, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case role := <-repo.roles:
		if role != "cache" {
			t.Fatalf("reported copy was recorded as %q", role)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the report was not persisted")
	}
}
