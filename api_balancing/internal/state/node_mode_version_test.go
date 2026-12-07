package state

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

// versionedModes is node_maintenance as its queries change it: every write
// raises the version, and the update flow's write changes only the version it
// read, over its own mode or the normal one. afterWrite runs after a write.
type versionedModes struct {
	NodeRepository
	mu         *sync.Mutex
	rows       map[string]*modeRow
	afterWrite func(mode NodeOperationalMode)
}

type modeRow struct {
	mode    NodeOperationalMode
	setBy   string
	version int64
}

func newVersionedModes() versionedModes {
	return versionedModes{mu: &sync.Mutex{}, rows: map[string]*modeRow{}}
}

func (v versionedModes) UpsertNodeMaintenance(_ context.Context, nodeID string, mode NodeOperationalMode, setBy string) (int64, error) {
	v.mu.Lock()
	row := v.rows[nodeID]
	if row == nil {
		row = &modeRow{}
		v.rows[nodeID] = row
	}
	row.mode, row.setBy = mode, setBy
	row.version++
	version := row.version
	v.mu.Unlock()
	if v.afterWrite != nil {
		v.afterWrite(mode)
	}
	return version, nil
}

func (v versionedModes) SetNodeMaintenanceIfOwned(_ context.Context, nodeID string, mode NodeOperationalMode, setBy string, readVersion int64) (int64, bool, error) {
	v.mu.Lock()
	row := v.rows[nodeID]
	var version int64
	switch {
	case row == nil && readVersion == 0:
		v.rows[nodeID] = &modeRow{mode: mode, setBy: setBy, version: 1}
		version = 1
	case row != nil && row.version == readVersion && (row.setBy == setBy || row.mode == NodeModeNormal):
		row.mode, row.setBy = mode, setBy
		row.version++
		version = row.version
	default:
		v.mu.Unlock()
		return 0, false, nil
	}
	v.mu.Unlock()
	if v.afterWrite != nil {
		v.afterWrite(mode)
	}
	return version, true, nil
}

func (v versionedModes) row(nodeID string) modeRow {
	v.mu.Lock()
	defer v.mu.Unlock()
	return *v.rows[nodeID]
}

// One replica ends a drain and pauses after its database write. Another replica
// then starts the drain of the next attempt. The first one's late Redis write
// carries an older version, so the shared mode stays the next drain.
func TestLateEndOfADrainDoesNotReplaceTheNextDrain(t *testing.T) {
	mr := miniredis.RunT(t)
	store := func() *RedisStateStore {
		return NewRedisStateStore(goredis.NewClient(&goredis.Options{Addr: mr.Addr()}), "test-cluster")
	}
	rows := newVersionedModes()
	written, resume := make(chan struct{}), make(chan struct{})
	replica := func(id string, afterWrite func(NodeOperationalMode)) *StreamStateManager {
		sm := NewStreamStateManager()
		t.Cleanup(sm.Shutdown)
		repo := rows
		repo.afterWrite = afterWrite
		sm.nodeRepo = repo
		if err := sm.EnableRedisSync(context.Background(), store(), id, logging.NewLogger()); err != nil {
			t.Fatal(err)
		}
		return sm
	}
	first := replica("first", func(mode NodeOperationalMode) {
		if mode == NodeModeNormal {
			close(written)
			<-resume
		}
	})
	second := replica("second", nil)

	done := make(chan error, 1)
	go func() {
		done <- first.SetNodeOperationalMode(context.Background(), "edge-1", NodeModeNormal, "update-orchestrator")
	}()
	<-written
	if err := second.SetNodeOperationalMode(context.Background(), "edge-1", NodeModeDraining, "update-orchestrator"); err != nil {
		t.Fatal(err)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	modes, err := store().GetAllNodeModes()
	if err != nil || modes["edge-1"] == nil {
		t.Fatalf("read shared modes: %v, %v", modes, err)
	}
	if row := rows.row("edge-1"); row.mode != NodeModeDraining || modes["edge-1"].Mode != row.mode || modes["edge-1"].Version != row.version {
		t.Fatalf("shared mode = %+v, database %+v; want both the next drain", modes["edge-1"], row)
	}
	if got := first.GetNodeOperationalMode("edge-1"); got != NodeModeDraining && got != NodeModeNormal {
		t.Fatalf("first replica mode = %q", got)
	}
}

// The update flow writes a mode only over the version it read and only over
// its own mode or the normal one, so an operator's maintenance stays.
func TestUpdateFlowDoesNotOverwriteOperatorMode(t *testing.T) {
	sm := NewStreamStateManager()
	t.Cleanup(sm.Shutdown)
	rows := newVersionedModes()
	sm.nodeRepo = rows
	ctx := context.Background()

	if applied, err := sm.SetNodeOperationalModeForUpdateFlow(ctx, "edge-1", NodeModeDraining, "update-orchestrator"); err != nil || !applied {
		t.Fatalf("cordon of a node in normal mode: applied %t, %v", applied, err)
	}
	if err := sm.SetNodeOperationalMode(ctx, "edge-1", NodeModeMaintenance, "operator:alice"); err != nil {
		t.Fatal(err)
	}
	if applied, err := sm.SetNodeOperationalModeForUpdateFlow(ctx, "edge-1", NodeModeNormal, "update-orchestrator"); err != nil || applied {
		t.Fatalf("update flow over the operator's mode: applied %t, %v; want refused", applied, err)
	}
	if got := sm.GetNodeOperationalMode("edge-1"); got != NodeModeMaintenance {
		t.Fatalf("mode = %q, want the operator's maintenance", got)
	}
	if row := rows.row("edge-1"); row.mode != NodeModeMaintenance || row.setBy != "operator:alice" {
		t.Fatalf("saved mode = %+v, want the operator's", row)
	}

	// A version this replica has not seen yet refuses the write too.
	if err := sm.SetNodeOperationalMode(ctx, "edge-2", NodeModeNormal, "update-orchestrator"); err != nil {
		t.Fatal(err)
	}
	rows.mu.Lock()
	rows.rows["edge-2"].version++
	rows.mu.Unlock()
	if applied, _ := sm.SetNodeOperationalModeForUpdateFlow(ctx, "edge-2", NodeModeDraining, "update-orchestrator"); applied {
		t.Fatal("the update flow wrote over a version it had not read")
	}
}

// A mode from a peer replaces this replica's only with a higher version. A
// record without one comes from an older replica and is applied as before.
func TestPeerModeAppliesOnlyAHigherVersion(t *testing.T) {
	sm := NewStreamStateManager()
	t.Cleanup(sm.Shutdown)
	apply := func(mode NodeOperationalMode, version int64) {
		payload, err := json.Marshal(nodeModeRecord{NodeID: "edge-1", Mode: mode, SetBy: "peer", Version: version})
		if err != nil {
			t.Fatal(err)
		}
		sm.applyRedisChange(StateChange{InstanceID: "peer", Entity: StateEntityNodeMode, Operation: StateOpUpsert, NodeID: "edge-1", Payload: payload})
	}
	apply(NodeModeDraining, 3)
	apply(NodeModeNormal, 2)
	if got := sm.GetNodeOperationalMode("edge-1"); got != NodeModeDraining {
		t.Fatalf("mode = %q after an older version, want the newer draining", got)
	}
	apply(NodeModeMaintenance, 4)
	if got := sm.GetNodeOperationalMode("edge-1"); got != NodeModeMaintenance {
		t.Fatalf("mode = %q, want the newer maintenance", got)
	}
	apply(NodeModeNormal, 0)
	if got := sm.GetNodeOperationalMode("edge-1"); got != NodeModeNormal {
		t.Fatalf("mode = %q, want the older replica's normal applied as before", got)
	}
}
