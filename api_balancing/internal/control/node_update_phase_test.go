package control

import "testing"

func TestUpdatePhaseRestoresRoutingOnlyForCordonedUpdates(t *testing.T) {
	t.Parallel()

	restorePhases := []string{"cordoning", "draining", "drained", "updating_restore", "warming_restore"}
	for _, phase := range restorePhases {
		if !updatePhaseRestoresRouting(phase) {
			t.Fatalf("updatePhaseRestoresRouting(%q) = false, want true", phase)
		}
	}
	for _, phase := range []string{"updating", "warming", "idle", "failed"} {
		if updatePhaseRestoresRouting(phase) {
			t.Fatalf("updatePhaseRestoresRouting(%q) = true, want false", phase)
		}
	}
}

func TestUpdatePhaseAcceptsRestoreApplyResults(t *testing.T) {
	t.Parallel()

	for phase, want := range map[string]bool{
		"updating": true, "updating_restore": true, "warming": false, "warming_restore": false, "idle": false, "failed": false,
	} {
		if got := updatePhaseAcceptsApplyResult(phase); got != want {
			t.Errorf("updatePhaseAcceptsApplyResult(%q) = %t, want %t", phase, got, want)
		}
	}
}
