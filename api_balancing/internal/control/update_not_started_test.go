package control

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func TestNotStartedComponentKeepsTheWarmupOfAppliedMist(t *testing.T) {
	for phase, want := range map[string]string{
		"updating": "warming", "updating_restore": "warming_restore",
	} {
		t.Run(phase, func(t *testing.T) {
			mock, rec := installUpdateWarmupDoubles(t)
			watched := make(chan map[string]string, 1)
			previous := watchUpdateWarmup
			watchUpdateWarmup = func(_, _ string, expected map[string]string, _ time.Time, _ uint64, _ logging.Logger) {
				watched <- maps.Clone(expected)
			}
			t.Cleanup(func() { watchUpdateWarmup = previous })
			mock.ExpectQuery("GetNodeUpdateProgress").WillReturnRows(updateProgressRow("rc:v2", phase))
			mock.ExpectExec("UpdateNodeUpdateProgressIfUnchanged").
				WithArgs("rc:v2", want, "rc:v2: caddy: not started", sqlmock.AnyArg(), `{"mist":"v2"}`, "edge-1", "rc:v2", phase, sqlmock.AnyArg(), sqlmock.AnyArg(), nil).
				WillReturnResult(sqlmock.NewResult(0, 1))

			if err := ProcessUpdateApplyResult(&ipcpb.UpdateApplyResult{
				NodeId: "edge-1", TargetRelease: "rc:v2",
				Components: []*ipcpb.ComponentApplyResult{
					{Component: "mist", Version: "v2", Success: true},
					{Component: "caddy", Version: "v3", NotStarted: true},
				},
			}, "edge-1", nil); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			select {
			case expected := <-watched:
				if !maps.Equal(expected, map[string]string{"mist": "v2"}) {
					t.Fatalf("warmup expects %v, want only mist", expected)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no warmup started")
			}
			if got := rec.all(); len(got) != 0 {
				t.Fatalf("modes changed before the warmup completed: %v", got)
			}
		})
	}
}

// failingMaintenanceRepo cannot save a node's mode.
type failingMaintenanceRepo struct{ state.NodeRepository }

func (failingMaintenanceRepo) UpsertNodeMaintenance(context.Context, string, state.NodeOperationalMode, string) error {
	return errors.New("database unavailable")
}

// The rollout skips a draining node that is idle, so the node may only become
// idle once its drain has ended.
func TestNotStartedResultIsDeliveredAgainWhileTheDrainCannotEnd(t *testing.T) {
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	mock, _ := installUpdateWarmupDoubles(t)
	if err := sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, UpdateOrchestratorModeSetter); err != nil {
		t.Fatal(err)
	}
	sm.ConfigurePolicies(state.PoliciesConfig{NodeRepo: failingMaintenanceRepo{}})
	mock.ExpectQuery("GetNodeUpdateProgress").WillReturnRows(updateProgressRow("rc:v2", "updating_restore"))

	if err := ProcessUpdateApplyResult(&ipcpb.UpdateApplyResult{
		NodeId: "edge-1", TargetRelease: "rc:v2",
		Components: []*ipcpb.ComponentApplyResult{{Component: "mist", Version: "v2", NotStarted: true}},
	}, "edge-1", nil); err == nil {
		t.Fatal("the result was accepted while the node still drains")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
