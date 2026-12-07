package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// installMockDB swaps control's package-level *sql.DB for a sqlmock and
// restores the original on cleanup.
func installMockDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	prev := control.GetDB()
	control.SetDB(mockDB)
	t.Cleanup(func() {
		control.SetDB(prev)
		mockDB.Close()
	})
	return mock
}

func sampleComponents() []*ipcpb.DesiredComponent {
	return []*ipcpb.DesiredComponent{
		{
			Component:   "mist",
			Version:     "v1.2.3",
			ArtifactUrl: "https://example.test/mist.tgz",
			Checksum:    "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		},
	}
}

func sampleHelmsmanComponents() []*ipcpb.DesiredComponent {
	return []*ipcpb.DesiredComponent{
		{
			Component:   "helmsman",
			Version:     "v0.4.5",
			ArtifactUrl: "https://example.test/helmsman.tgz",
			Checksum:    "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		},
	}
}

func loadProgressColumns() []string {
	return []string{"target_release", "phase", "deadline", "updated_at", "expected_components", "attempt_id", "attempt_includes_mist", "cluster_id", "row_version"}
}

func TestDesiredComponentsRequireDrain(t *testing.T) {
	t.Parallel()

	if desiredComponentsRequireDrain(sampleComponents()) {
		t.Fatal("rolling Mist component unexpectedly requires a drain")
	}
	disruptive := sampleComponents()
	disruptive[0].DrainRequired = true
	if !desiredComponentsRequireDrain(disruptive) {
		t.Fatal("explicitly disruptive component did not require a drain")
	}
}

func TestDrainCanReturnToRollingApplyBeforeDispatch(t *testing.T) {
	t.Parallel()
	rolling := sampleComponents()
	disruptive := sampleComponents()
	disruptive[0].DrainRequired = true

	for _, phase := range []string{"cordoning", "draining", "drained"} {
		if !drainCanReturnToRollingApply(phase, rolling) {
			t.Fatalf("phase %s did not return to rolling apply", phase)
		}
		if drainCanReturnToRollingApply(phase, disruptive) {
			t.Fatalf("phase %s bypassed an explicit drain requirement", phase)
		}
	}
	for _, phase := range []string{"updating_restore", "warming_restore", "updating", "warming"} {
		if drainCanReturnToRollingApply(phase, rolling) {
			t.Fatalf("phase %s changed apply strategy after dispatch", phase)
		}
	}
}

func TestApplyReleaseUpdateKeepsRollingMistUpdateRoutable(t *testing.T) {
	r := newRolloutOrch(t, "{}", "node-1")

	err := applyReleaseUpdate(context.Background(), "node-1", "cluster-a", "stable:v1.2.3", sampleComponents(), rolloutPlan{})
	if err != nil || len(r.sent) != 1 || r.sent[0] != "node-1: mist" {
		t.Fatalf("applyReleaseUpdate error = %v, delivered updates = %q, want MistServer delivered", err, r.sent)
	}
	if got := r.sm.GetNodeOperationalMode("node-1"); got != state.NodeModeNormal {
		t.Fatalf("node mode = %q, want normal for atomic Mist replacement", got)
	}
}

func TestApplyReleaseUpdateRoutesExplicitDrainThroughStateMachine(t *testing.T) {
	prevDB, prevHold := control.GetDB(), mistUpdateHold
	control.SetDB(nil)
	control.Init(logging.NewLogger(), nil, nil)
	mistUpdateHold = func(string) error { return nil }
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() {
		control.SetDB(prevDB)
		mistUpdateHold = prevHold
		control.Init(logging.NewLogger(), nil, nil)
		state.ResetDefaultManagerForTests()
	})
	components := sampleComponents()
	components[0].DrainRequired = true

	err := applyReleaseUpdate(context.Background(), "node-1", "cluster-a", "stable:v1.2.3", components, rolloutPlan{})
	if !errors.Is(err, control.ErrNotConnected) {
		t.Fatalf("applyReleaseUpdate error = %v, want ErrNotConnected from control stream push", err)
	}
	if got := sm.GetNodeOperationalMode("node-1"); got != state.NodeModeDraining {
		t.Fatalf("node mode = %q, want draining", got)
	}
}

func TestApplyReleaseUpdateKeepsNonMistUpdatesDirect(t *testing.T) {
	prevDB := control.GetDB()
	control.SetDB(nil)
	control.Init(logging.NewLogger(), nil, nil)
	sm := state.ResetDefaultManagerForTests()
	// This replica held the node's connection when it decided; the connection
	// is gone by the send.
	prevHere := nodeConnectedHere
	nodeConnectedHere = func(string) bool { return true }
	t.Cleanup(func() {
		nodeConnectedHere = prevHere
		control.SetDB(prevDB)
		control.Init(logging.NewLogger(), nil, nil)
		state.ResetDefaultManagerForTests()
	})

	err := applyReleaseUpdate(context.Background(), "node-1", "cluster-a", "stable:v0.4.5", sampleHelmsmanComponents(), rolloutPlan{})
	if !errors.Is(err, control.ErrNotConnected) {
		t.Fatalf("applyReleaseUpdate error = %v, want ErrNotConnected from control stream push", err)
	}
	if got := sm.GetNodeOperationalMode("node-1"); got != state.NodeModeNormal {
		t.Fatalf("node mode = %q, want normal for direct non-Mist update", got)
	}
}

// Regression: ApplyMistUpdate must preserve the `updating_restore` phase when
// called for a node that's already in flight. The reconciler routes
// `updating_restore` here (not to ApplyDirectUpdate) because ApplyDirectUpdate
// only handles `updating`/`warming` and would otherwise persist plain
// `updating`, silently downgrading the restore phase.
func TestApplyMistUpdatePreservesUpdatingRestoreOnReDrive(t *testing.T) {
	mock := installMockDB(t)
	deadline := time.Now().Add(10 * time.Minute)

	mock.ExpectQuery(`FROM foghorn\.node_update_state`).
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows(loadProgressColumns()).
			AddRow("stable:v1.2.3", "updating_restore", deadline, time.Now(), "{}", "", nil, "", 0))

	err := ApplyMistUpdate(context.Background(), MistUpdateRequest{
		NodeID:        "node-1",
		ClusterID:     "cluster-a",
		TargetRelease: "stable:v1.2.3",
		Components:    sampleComponents(),
	})
	if err != nil {
		t.Fatalf("ApplyMistUpdate: %v", err)
	}
	// No persistPhase write expected for the future-deadline branch.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// ApplyMistUpdate transitions `updating_restore` to `failed` when the deadline
// has expired — proving the re-drive correctly frees stuck rollout budget.
func TestApplyMistUpdateExpiresUpdatingRestoreOnDeadline(t *testing.T) {
	mock := installMockDB(t)
	expired := time.Now().Add(-1 * time.Minute)

	mock.ExpectQuery(`FROM foghorn\.node_update_state`).
		WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows(loadProgressColumns()).
			AddRow("stable:v1.2.3", "updating_restore", expired, time.Now(), "{}", "", nil, "", 0))
	mock.ExpectExec(`UPDATE foghorn\.node_update_state`).
		WithArgs("stable:v1.2.3", "failed", "update apply result deadline reached", sqlmock.AnyArg(), nil,
			"node-1", "stable:v1.2.3", "updating_restore", "{}", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := ApplyMistUpdate(context.Background(), MistUpdateRequest{
		NodeID:        "node-1",
		ClusterID:     "cluster-a",
		TargetRelease: "stable:v1.2.3",
		Components:    sampleComponents(),
	})
	if err != nil {
		t.Fatalf("ApplyMistUpdate: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// When a node is wedged in a non-terminal phase for an OLD target (operator
// changed cluster target while the prior rollout was still in flight) and its
// deadline has expired, ApplyMistUpdate is no longer the right path — the
// reconciler must directly mark it failed against its original target so it
// stops consuming rollout budget. This sanity-checks the deadlineExpired
// helper that backs that path.
func TestDeadlineExpiredHandlesAbandonedOldTarget(t *testing.T) {
	t.Parallel()
	if !deadlineExpired(time.Now().Add(-1 * time.Minute)) {
		t.Fatal("deadlineExpired returned false for a past deadline")
	}
	if deadlineExpired(time.Time{}) {
		t.Fatal("deadlineExpired returned true for zero deadline (should be treated as not expired)")
	}
	if deadlineExpired(time.Now().Add(10 * time.Minute)) {
		t.Fatal("deadlineExpired returned true for a future deadline")
	}
}

// buildComponentsForNode without a `current` map (re-drive path) emits all
// release components with full artifact metadata — not expected-version-only
// stubs that would lose ArtifactUrl/Checksum and break `drained`'s
// SendDesiredStateUpdate payload.
func TestBuildComponentsForNodeRedriveIncludesAllArtifacts(t *testing.T) {
	// The node already runs the target Helmsman, so every component goes out.
	mock := installMockDB(t)
	mock.ExpectQuery(`FROM foghorn\.node_components`).WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"component", "current_version"}).AddRow("helmsman", "v0.4.5"))

	components := map[string]releaseComponent{
		"mist": {
			Version: "v1.2.3",
			Artifacts: map[string]releaseArtifact{
				"linux/amd64": {ArtifactURL: "https://example.test/mist.tgz", Checksum: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			},
		},
		"helmsman": {
			Version: "v0.4.5",
			Artifacts: map[string]releaseArtifact{
				"linux/amd64": {ArtifactURL: "https://example.test/helmsman.tgz", Checksum: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			},
		},
		"config_schema": {Version: "4"},
	}
	node := &state.NodeState{NodeID: "node-1", OS: "linux", Arch: "amd64"}

	got, ok, err := buildComponentsForNode(context.Background(), components, nil, node, "stable:v1.2.3", updateProgress{})
	if err != nil {
		t.Fatalf("buildComponentsForNode: %v", err)
	}
	if !ok {
		t.Fatal("expected non-empty components for re-drive")
	}
	if len(got) != 2 {
		t.Fatalf("got %d components, want 2 (config_schema must be excluded)", len(got))
	}
	for _, c := range got {
		if c.GetArtifactUrl() == "" || c.GetChecksum() == "" {
			t.Fatalf("component %s missing artifact metadata: %+v", c.GetComponent(), c)
		}
		if c.GetDrainRequired() {
			t.Fatalf("component %s unexpectedly requires a drain token", c.GetComponent())
		}
	}
}

// With a `current` map matching desired versions (fresh path, post-upgrade),
// no components are emitted — preserves the existing no-op behavior.
func TestBuildComponentsForNodeFreshPathSkipsCurrent(t *testing.T) {
	t.Parallel()

	components := map[string]releaseComponent{
		"mist": {
			Version: "v1.2.3",
			Artifacts: map[string]releaseArtifact{
				"linux/amd64": {ArtifactURL: "https://example.test/mist.tgz", Checksum: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			},
		},
	}
	node := &state.NodeState{NodeID: "node-1", OS: "linux", Arch: "amd64"}
	current := map[string]string{"mist": "v1.2.3"}

	got, ok, err := buildComponentsForNode(context.Background(), components, current, node, "stable:v1.2.3", updateProgress{})
	if err != nil {
		t.Fatalf("buildComponentsForNode: %v", err)
	}
	if ok || len(got) != 0 {
		t.Fatalf("expected no components when current matches desired, got %d", len(got))
	}
}

// A node whose Helmsman is behind gets only the Helmsman update: the Mist swap
// waits for the new Helmsman, which recovers a controller that does not come
// back from the rolling reload. The old one would record Mist as updated with
// a wedged controller.
func TestBuildComponentsForNodeUpdatesHelmsmanBeforeMist(t *testing.T) {
	mock := installMockDB(t)
	mock.ExpectQuery(`FROM foghorn\.node_components`).WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"component", "current_version"}).
			AddRow("helmsman", "v0.4.4").AddRow("mist", "v1.2.2"))

	components := map[string]releaseComponent{
		"mist": {Version: "v1.2.3", Artifacts: map[string]releaseArtifact{
			"linux/amd64": {ArtifactURL: "https://example.test/mist.tgz", Checksum: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		}},
		"helmsman": {Version: "v0.4.5", Artifacts: map[string]releaseArtifact{
			"linux/amd64": {ArtifactURL: "https://example.test/helmsman.tgz", Checksum: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		}},
	}
	node := &state.NodeState{NodeID: "node-1", OS: "linux", Arch: "amd64"}

	// Re-drive (no reported versions passed in): reads them itself.
	got, ok, err := buildComponentsForNode(context.Background(), components, nil, node, "stable:v1.2.3", updateProgress{})
	if err != nil || !ok {
		t.Fatalf("buildComponentsForNode: ok=%v err=%v", ok, err)
	}
	if len(got) != 1 || got[0].GetComponent() != "helmsman" {
		t.Fatalf("components = %v, want only helmsman", got)
	}

	// Fresh pass with the reported versions: same rule.
	current := map[string]string{"helmsman": "v0.4.4", "mist": "v1.2.2"}
	got, _, err = buildComponentsForNode(context.Background(), components, current, node, "stable:v1.2.3", updateProgress{})
	if err != nil || len(got) != 1 || got[0].GetComponent() != "helmsman" {
		t.Fatalf("fresh components = %v (%v), want only helmsman", got, err)
	}

	// Once the node reports the target Helmsman, Mist follows.
	current["helmsman"] = "v0.4.5"
	got, _, err = buildComponentsForNode(context.Background(), components, current, node, "stable:v1.2.3", updateProgress{})
	if err != nil || len(got) != 1 || got[0].GetComponent() != "mist" {
		t.Fatalf("after helmsman components = %v (%v), want mist", got, err)
	}
}

// A node that started a drain for MistServer and then reconnected with an old
// Helmsman goes back to service instead of staying drained.
func TestRedriveReturnsHeldNodeToService(t *testing.T) {
	for _, phase := range []string{"cordoning", "draining", "drained"} {
		t.Run(phase, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
			if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, control.UpdateOrchestratorModeSetter); err != nil {
				t.Fatal(err)
			}
			r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: phase, deadline: time.Now().Add(time.Hour)})
			r.hold["edge-1"] = errHoldUndecidedOrch
			r.expectPass()
			if row := r.db.row("edge-1"); row.phase != phase || r.sm.GetNodeOperationalMode("edge-1") != state.NodeModeDraining {
				t.Fatalf("undecided replica changed the drain: %+v", row)
			}

			r.hold["edge-1"] = errHoldMissingOrch
			r.expectPass()
			if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeNormal {
				t.Errorf("node mode = %q, want normal", mode)
			}
			if row := r.db.row("edge-1"); row.phase != "idle" || !strings.Contains(row.lastError, missingLoginReasonOrch) {
				t.Errorf("recorded state = %+v, want idle with the reason", row)
			}
		})
	}
}

// Nothing is sent in these phases, so a hold must not stop their deadline.
func TestRedriveExpiresInFlightUpdateWhileMistIsHeld(t *testing.T) {
	for _, phase := range []string{"updating", "updating_restore"} {
		t.Run(phase, func(t *testing.T) {
			r := newRolloutOrch(t, manifestOrch("mist=v2"), "edge-1")
			r.hold["edge-1"] = errHoldMissingOrch
			r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: phase, deadline: time.Now().Add(-time.Minute)})
			r.expectPass()
			if row := r.db.row("edge-1"); row.phase != "failed" || row.lastError != "update apply result deadline reached" {
				t.Fatalf("recorded state = %+v, want the expired update failed", row)
			}
		})
	}
}

func drainRequiredMist() []*ipcpb.DesiredComponent {
	components := sampleComponents()
	components[0].DrainRequired = true
	return components
}

// Each apply helper can send or start a drain on its own, whatever the caller
// checked before.
func TestApplyHelpersHoldMistBeforeDrainOrSend(t *testing.T) {
	for _, phase := range []string{"", "idle", "failed", "cordoning", "draining", "drained"} {
		t.Run("drain from "+phase, func(t *testing.T) {
			r := newRolloutOrch(t, "{}", "edge-1")
			r.hold["edge-1"] = errHoldMissingOrch
			if phase != "" {
				r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: phase})
			}
			if err := applyReleaseUpdate(context.Background(), "edge-1", "cluster-a", "stable:v1.2.3", drainRequiredMist(), rolloutPlan{}); err != nil {
				t.Errorf("applyReleaseUpdate: %v", err)
			}
			if len(r.sent) != 0 {
				t.Errorf("delivered updates = %q, want none", r.sent)
			}
			if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeNormal {
				t.Errorf("node mode = %q, want normal", mode)
			}
			wantPhase := "idle"
			if phase == "failed" {
				wantPhase = "failed"
			}
			if row := r.db.row("edge-1"); row.phase != wantPhase {
				t.Errorf("recorded state = %+v, want %s", row, wantPhase)
			}
		})
	}
	t.Run("direct", func(t *testing.T) {
		r := newRolloutOrch(t, "{}", "edge-1")
		r.hold["edge-1"] = errHoldMissingOrch
		if err := applyReleaseUpdate(context.Background(), "edge-1", "cluster-a", "stable:v1.2.3", sampleComponents(), rolloutPlan{}); err != nil {
			t.Errorf("applyReleaseUpdate: %v", err)
		}
		if len(r.sent) != 0 || r.db.row("edge-1").phase != "idle" {
			t.Errorf("delivered updates = %q state = %+v, want none and idle", r.sent, r.db.row("edge-1"))
		}
	})
}

// The connection can change after the checks above; the refused send must
// leave the node retryable.
func TestRefusedMistSendKeepsNodeRetryable(t *testing.T) {
	for _, tc := range []struct {
		name       string
		components []*ipcpb.DesiredComponent
		phase      string
	}{
		{"direct", sampleComponents(), "idle"},
		{"drained", drainRequiredMist(), "drained"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRolloutOrch(t, "{}", "edge-1")
			if tc.phase == "drained" {
				if err := r.sm.SetNodeOperationalMode(context.Background(), "edge-1", state.NodeModeDraining, control.UpdateOrchestratorModeSetter); err != nil {
					t.Fatal(err)
				}
			}
			r.db.setRow("edge-1", rolloutRowOrch{target: "stable:v1.2.3", phase: tc.phase})
			r.sendErr = errHoldMissingOrch
			if err := applyReleaseUpdate(context.Background(), "edge-1", "cluster-a", "stable:v1.2.3", tc.components, rolloutPlan{}); err != nil {
				t.Errorf("applyReleaseUpdate: %v", err)
			}
			if row := r.db.row("edge-1"); row.phase != "idle" || !strings.Contains(row.lastError, missingLoginReasonOrch) {
				t.Errorf("recorded state = %+v, want idle with the reason", row)
			}
			if mode := r.sm.GetNodeOperationalMode("edge-1"); mode != state.NodeModeNormal {
				t.Errorf("node mode = %q, want normal", mode)
			}
		})
	}
}

// Another replica can have an update in flight that this one did not see.
func TestHoldKeepsAnInFlightUpdate(t *testing.T) {
	r := newRolloutOrch(t, "{}", "edge-1")
	r.hold["edge-1"] = errHoldMissingOrch
	inFlight := rolloutRowOrch{target: "stable:v1.2.3", phase: "updating_restore"}
	r.db.setRow("edge-1", inFlight)
	if err := ApplyDirectUpdate(context.Background(), DirectUpdateRequest{
		NodeID: "edge-1", ClusterID: "cluster-a", TargetRelease: "stable:v1.2.3", Components: sampleComponents(),
	}); err != nil {
		t.Fatalf("ApplyDirectUpdate: %v", err)
	}
	if row := r.db.row("edge-1"); row != inFlight || len(r.sent) != 0 {
		t.Fatalf("recorded state = %+v delivered updates = %q, want the in-flight update kept", row, r.sent)
	}
}
