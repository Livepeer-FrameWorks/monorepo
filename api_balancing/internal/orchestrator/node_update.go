package orchestrator

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const desiredStateApplyTimeout = 15 * time.Minute

var (
	mistUpdateHold         = control.MistUpdateHold
	sendDesiredStateUpdate = control.SendDesiredStateUpdate
	pushOperationalMode    = control.PushOperationalMode
)

type MistUpdateRequest struct {
	NodeID        string
	ClusterID     string
	TargetRelease string
	Components    []*ipcpb.DesiredComponent
	DrainDeadline time.Duration
	Force         bool
}

type DirectUpdateRequest struct {
	NodeID        string
	ClusterID     string
	TargetRelease string
	Components    []*ipcpb.DesiredComponent

	// Decided is the saved state that led to this update. Nothing is sent
	// once it has changed. Without it, ApplyDirectUpdate reads the state.
	Decided *updateProgress
}

func ApplyDirectUpdate(ctx context.Context, req DirectUpdateRequest) error {
	if req.NodeID == "" {
		return fmt.Errorf("node_id required")
	}
	if len(req.Components) == 0 {
		return fmt.Errorf("components required")
	}
	progress, err := loadProgress(ctx, req.NodeID)
	if err != nil {
		return err
	}
	if progress.TargetRelease == req.TargetRelease && (progress.Phase == "updating" || progress.Phase == "warming") {
		if progress.Deadline.IsZero() {
			return persistPhase(ctx, req.NodeID, req.TargetRelease, progress.Phase, "", time.Now().Add(desiredStateApplyTimeout))
		}
		if deadlineExpired(progress.Deadline) {
			return persistPhase(ctx, req.NodeID, req.TargetRelease, "failed", "update apply result deadline reached", progress.Deadline)
		}
		return nil
	}
	if req.Decided != nil && !progress.same(*req.Decided) {
		return nil
	}
	if _, hold := withoutHeldMist(req.NodeID, req.Components); hold != nil {
		return recordHold(ctx, req.NodeID, req.TargetRelease, progress, hold)
	}
	// Before the send, so that only a result for exactly these components can
	// end this update. Only one replica can save its start, and only that one
	// sends. After an error, it is not known whether the start was saved, so
	// nothing is sent and a saved one is undone.
	expected, err := sentComponentVersions(req.Components)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(desiredStateApplyTimeout).Truncate(time.Microsecond)
	started := updateProgress{TargetRelease: req.TargetRelease, Phase: "updating", Deadline: deadline, ExpectedComponents: expected}
	if saved, err := control.SaveNodeUpdateStateIfUnchanged(ctx, req.NodeID, progress.saved(), started.saved()); err != nil {
		return errors.Join(err, undoUnconfirmedStart(ctx, req.NodeID, progress, started))
	} else if !saved {
		return nil
	}
	if err := sendDesiredStateUpdate(req.NodeID, &ipcpb.DesiredStateUpdate{
		ClusterId:     req.ClusterID,
		NodeId:        req.NodeID,
		TargetRelease: req.TargetRelease,
		Components:    req.Components,
	}); errors.Is(err, control.ErrMistUpdateHeld) {
		return returnHeldNodeToIdle(ctx, req.NodeID, req.TargetRelease, progress, started, err)
	} else if err != nil {
		return persistFailure(ctx, req.NodeID, req.TargetRelease, err, deadline)
	}
	return nil
}

func ApplyMistUpdate(ctx context.Context, req MistUpdateRequest) error {
	if req.NodeID == "" {
		return fmt.Errorf("node_id required")
	}
	if len(req.Components) == 0 {
		return fmt.Errorf("components required")
	}
	if req.DrainDeadline <= 0 {
		req.DrainDeadline = 4 * time.Hour
	}
	progress, err := loadProgress(ctx, req.NodeID)
	if err != nil {
		return err
	}
	if progress.TargetRelease != "" && progress.TargetRelease != req.TargetRelease && progress.Phase != "idle" && progress.Phase != "failed" {
		return nil
	}
	if updatePhaseCanDrainOrSend(progress.Phase) {
		if _, hold := withoutHeldMist(req.NodeID, req.Components); hold != nil {
			return recordHold(ctx, req.NodeID, req.TargetRelease, progress, hold)
		}
	}

	switch progress.Phase {
	case "", "idle", "failed":
		deadline := time.Now().Add(req.DrainDeadline)
		if err := persistPhase(ctx, req.NodeID, req.TargetRelease, "cordoning", "", deadline); err != nil {
			return err
		}
		if err := cordonNodeForUpdate(ctx, req.NodeID); err != nil {
			return persistFailure(ctx, req.NodeID, req.TargetRelease, err, time.Time{})
		}
		return persistPhase(ctx, req.NodeID, req.TargetRelease, "draining", "", deadline)
	case "cordoning":
		deadline := progress.Deadline
		if deadline.IsZero() {
			deadline = time.Now().Add(req.DrainDeadline)
		}
		if err := cordonNodeForUpdate(ctx, req.NodeID); err != nil {
			return persistFailure(ctx, req.NodeID, req.TargetRelease, err, deadline)
		}
		return persistPhase(ctx, req.NodeID, req.TargetRelease, "draining", "", deadline)
	case "draining":
		deadline := progress.Deadline
		if deadline.IsZero() {
			deadline = time.Now().Add(req.DrainDeadline)
		}
		if state.DefaultManager().GetNodeActiveStreams(req.NodeID) > 0 && time.Now().Before(deadline) {
			return nil
		}
		if state.DefaultManager().GetNodeActiveStreams(req.NodeID) > 0 && !req.Force {
			return persistPhase(ctx, req.NodeID, req.TargetRelease, "failed", "drain deadline reached", deadline)
		}
		if err := persistPhase(ctx, req.NodeID, req.TargetRelease, "drained", "", deadline); err != nil {
			return err
		}
		fallthrough
	case "drained":
		token, err := newCordonToken()
		if err != nil {
			return err
		}
		expected, err := sentComponentVersions(req.Components)
		if err != nil {
			return err
		}
		applyDeadline := time.Now().Add(desiredStateApplyTimeout).Truncate(time.Microsecond)
		if err := persistPhaseWithExpected(ctx, req.NodeID, req.TargetRelease, "updating_restore", "", applyDeadline, expected); err != nil {
			return err
		}
		if err := sendDesiredStateUpdate(req.NodeID, &ipcpb.DesiredStateUpdate{
			ClusterId:            req.ClusterID,
			NodeId:               req.NodeID,
			TargetRelease:        req.TargetRelease,
			Components:           req.Components,
			CordonToken:          token,
			CordonTokenExpiresAt: timestamppb.New(applyDeadline),
		}); errors.Is(err, control.ErrMistUpdateHeld) {
			started := updateProgress{TargetRelease: req.TargetRelease, Phase: "updating_restore", Deadline: applyDeadline, ExpectedComponents: expected}
			return returnHeldNodeToIdle(ctx, req.NodeID, req.TargetRelease, progress, started, err)
		} else if err != nil {
			return persistFailure(ctx, req.NodeID, req.TargetRelease, err, applyDeadline)
		}
		return nil
	case "updating", "updating_restore":
		if progress.Deadline.IsZero() {
			return persistPhase(ctx, req.NodeID, req.TargetRelease, progress.Phase, "", time.Now().Add(desiredStateApplyTimeout))
		}
		if deadlineExpired(progress.Deadline) {
			return persistPhase(ctx, req.NodeID, req.TargetRelease, "failed", "update apply result deadline reached", progress.Deadline)
		}
		return nil
	case "warming", "warming_restore":
		if progress.Deadline.IsZero() {
			return persistPhase(ctx, req.NodeID, req.TargetRelease, progress.Phase, "", time.Now().Add(90*time.Second))
		}
		expected := progress.ExpectedComponents
		if len(expected) == 0 {
			return persistPhase(ctx, req.NodeID, req.TargetRelease, "failed", "warmup expected components missing", progress.Deadline)
		}
		ready, _, err := control.CompleteUpdateWarmupIfReady(ctx, req.NodeID, req.TargetRelease, expected, progress.UpdatedAt, nil)
		if err != nil {
			if fenceErr := fenceNodeAfterUpdateFailure(ctx, req.NodeID); fenceErr != nil {
				err = errors.Join(err, fmt.Errorf("post-warmup fence: %w", fenceErr))
			}
			return persistFailure(ctx, req.NodeID, req.TargetRelease, err, progress.Deadline)
		}
		if ready {
			return nil
		}
		if deadlineExpired(progress.Deadline) {
			if err := fenceNodeAfterUpdateFailure(ctx, req.NodeID); err != nil {
				return persistFailure(ctx, req.NodeID, req.TargetRelease, err, progress.Deadline)
			}
			return persistPhase(ctx, req.NodeID, req.TargetRelease, "failed", "warmup deadline reached", progress.Deadline)
		}
		return nil
	default:
		return persistPhase(ctx, req.NodeID, req.TargetRelease, "failed", fmt.Sprintf("unknown update phase %q", progress.Phase), progress.Deadline)
	}
}

func updatePhaseCanDrainOrSend(phase string) bool {
	switch phase {
	case "", "idle", "failed", "cordoning", "draining", "drained":
		return true
	default:
		return false
	}
}

// withoutHeldMist drops MistServer from components when the node's current
// connection may not receive it, and returns why.
func withoutHeldMist(nodeID string, components []*ipcpb.DesiredComponent) ([]*ipcpb.DesiredComponent, error) {
	isMist := func(component *ipcpb.DesiredComponent) bool {
		return control.IsMistComponent(component.GetComponent())
	}
	if !slices.ContainsFunc(components, isMist) {
		return components, nil
	}
	hold := mistUpdateHold(nodeID)
	if hold == nil {
		return components, nil
	}
	return slices.DeleteFunc(slices.Clone(components), isMist), hold
}

// holdIsDecided reports whether this replica may record the hold. For any
// other cause, it must not change the node's shared update state.
func holdIsDecided(hold error) bool {
	return errors.Is(hold, control.ErrMistRequestLoginMissing) || errors.Is(hold, errHelmsmanRollbackHeld)
}

// recordHold records why nothing was sent. An earlier failure stays recorded,
// because it has its own cause and decides whether the node is retried. So does
// an update already sent to the node, possibly by another replica.
func recordHold(ctx context.Context, nodeID, targetRelease string, progress updateProgress, hold error) error {
	if !holdIsDecided(hold) || progress.Phase == "failed" || !updatePhaseCanDrainOrSend(progress.Phase) {
		control.LogNodeUpdateHold(nodeID, targetRelease, hold)
		return nil
	}
	return returnHeldNodeToIdle(ctx, nodeID, targetRelease, progress, progress, hold)
}

// returnHeldNodeToIdle leaves the node retryable and outside the rollout
// budget, and ends a drain this rollout started. progress is the state before
// this attempt. Its release is kept only if that update finished, so a held
// node does not count as completed for the release it waits for. It changes
// nothing, also not the node's mode, unless the saved state is still current:
// another replica can have started an update.
func returnHeldNodeToIdle(ctx context.Context, nodeID, targetRelease string, progress, current updateProgress, hold error) error {
	control.LogNodeUpdateHold(nodeID, targetRelease, hold)
	recordedRelease := ""
	if progress.Phase == "idle" {
		recordedRelease = progress.TargetRelease
	}
	saved, err := control.SaveNodeUpdateStateIfUnchanged(ctx, nodeID, current.saved(), control.SavedNodeUpdate{TargetRelease: recordedRelease, Phase: "idle", LastError: targetRelease + ": " + hold.Error()})
	if err != nil || !saved {
		return err
	}
	node := state.DefaultManager().GetNodeState(nodeID)
	if node != nil && node.OperationalMode == state.NodeModeDraining && node.OperationalModeSetBy == control.UpdateOrchestratorModeSetter {
		return restoreNodeRouting(ctx, nodeID)
	}
	return nil
}

// undoUnconfirmedStart puts back the state before a start whose save returned
// an error. The start may have been saved, and then no replica sends it: this
// one did not, and the others find a changed state. Only exactly this start is
// undone. If that fails, or the start is saved later, it ends at its deadline.
// The deadline and components of the start stay if there were none before:
// they have no meaning in the idle and failed phases.
func undoUnconfirmedStart(ctx context.Context, nodeID string, progress, started updateProgress) error {
	// The error can be the end of ctx.
	undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	before := progress.saved()
	if before.Phase == "" {
		before.Phase = "idle"
	}
	before.LastError = started.TargetRelease + ": the start of the update could not be confirmed, and nothing was sent"
	if _, err := control.SaveNodeUpdateStateIfUnchanged(undoCtx, nodeID, started.saved(), before); err != nil {
		return fmt.Errorf("undo the unconfirmed start: %w", err)
	}
	return nil
}

func cordonNodeForUpdate(ctx context.Context, nodeID string) error {
	if err := state.DefaultManager().SetNodeOperationalMode(ctx, nodeID, state.NodeModeDraining, "update-orchestrator"); err != nil {
		return err
	}
	return pushOperationalMode(nodeID, ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING)
}

func fenceNodeAfterUpdateFailure(ctx context.Context, nodeID string) error {
	return control.FenceNodeAfterUpdateFailure(ctx, nodeID, nil)
}

func restoreNodeRouting(ctx context.Context, nodeID string) error {
	if err := state.DefaultManager().SetNodeOperationalMode(ctx, nodeID, state.NodeModeNormal, "update-orchestrator"); err != nil {
		return err
	}
	return pushOperationalMode(nodeID, ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL)
}

func persistFailure(ctx context.Context, nodeID, targetRelease string, cause error, deadline time.Time) error {
	if err := persistPhase(ctx, nodeID, targetRelease, "failed", cause.Error(), deadline); err != nil {
		return fmt.Errorf("%w; failed to persist update failure: %w", cause, err)
	}
	return cause
}

func deadlineExpired(deadline time.Time) bool {
	return !deadline.IsZero() && !time.Now().Before(deadline)
}

type updateProgress struct {
	TargetRelease      string
	Phase              string
	Deadline           time.Time
	UpdatedAt          time.Time
	ExpectedComponents map[string]string
}

func (p updateProgress) saved() control.SavedNodeUpdate {
	return control.SavedNodeUpdate{
		TargetRelease: p.TargetRelease, Phase: p.Phase, Deadline: p.Deadline,
		UpdatedAt: p.UpdatedAt, ExpectedComponents: p.ExpectedComponents,
	}
}

func (p updateProgress) same(other updateProgress) bool {
	return p.TargetRelease == other.TargetRelease && p.Phase == other.Phase && p.Deadline.Equal(other.Deadline) &&
		p.UpdatedAt.Equal(other.UpdatedAt) && maps.Equal(p.ExpectedComponents, other.ExpectedComponents)
}

func loadProgress(ctx context.Context, nodeID string) (updateProgress, error) {
	db := control.GetDB()
	if db == nil {
		return updateProgress{}, nil
	}
	var progress updateProgress
	row, err := foghorndb.New(db).GetNodeUpdateProgress(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return updateProgress{}, nil
	}
	if err != nil {
		return updateProgress{}, err
	}
	progress.TargetRelease = row.TargetRelease
	progress.Phase = row.Phase
	if row.Deadline.Valid {
		progress.Deadline = row.Deadline.Time
	}
	progress.UpdatedAt = row.UpdatedAt
	if row.ExpectedComponents != "" {
		if err := json.Unmarshal([]byte(row.ExpectedComponents), &progress.ExpectedComponents); err != nil {
			return updateProgress{}, fmt.Errorf("parse expected components for %s: %w", nodeID, err)
		}
	}
	return progress, nil
}

func persistPhase(ctx context.Context, nodeID, targetRelease, phase, lastError string, deadline time.Time) error {
	return persistPhaseWithExpected(ctx, nodeID, targetRelease, phase, lastError, deadline, nil)
}

func persistPhaseWithExpected(ctx context.Context, nodeID, targetRelease, phase, lastError string, deadline time.Time, expected map[string]string) error {
	db := control.GetDB()
	if db == nil {
		return nil
	}
	deadlineArg := sql.NullTime{}
	if !deadline.IsZero() {
		deadlineArg = sql.NullTime{Time: deadline, Valid: true}
	}
	var expectedArg sql.NullString
	if len(expected) > 0 {
		encoded, err := json.Marshal(expected)
		if err != nil {
			return err
		}
		expectedArg = sql.NullString{String: string(encoded), Valid: true}
	}
	if err := foghorndb.New(db).UpsertNodeUpdateProgress(ctx, foghorndb.UpsertNodeUpdateProgressParams{
		NodeID: nodeID, TargetRelease: targetRelease, Phase: phase,
		Deadline: deadlineArg, ExpectedComponents: expectedArg, LastError: lastError,
	}); err != nil {
		return err
	}
	control.LogNodeUpdatePhase(nodeID, targetRelease, phase, lastError, deadline)
	return nil
}

func newCordonToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// sentComponentVersions returns the version of every component of an update.
// Its result must list exactly these names, so it fails if any is left out.
func sentComponentVersions(components []*ipcpb.DesiredComponent) (map[string]string, error) {
	expected := expectedComponentVersions(components)
	if len(expected) != len(components) {
		return nil, fmt.Errorf("update has a component without a name or version, or twice: %v", components)
	}
	return expected, nil
}

func expectedComponentVersions(components []*ipcpb.DesiredComponent) map[string]string {
	expected := make(map[string]string)
	for _, component := range components {
		if component == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(component.GetComponent()))
		version := strings.TrimSpace(component.GetVersion())
		if name != "" && version != "" {
			expected[name] = version
		}
	}
	return expected
}
