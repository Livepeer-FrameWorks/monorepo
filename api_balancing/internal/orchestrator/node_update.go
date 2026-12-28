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
	"frameworks/api_balancing/internal/mediaauthority"
	"frameworks/api_balancing/internal/state"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const desiredStateApplyTimeout = 15 * time.Minute

var (
	mistUpdateHold            = control.MistUpdateHold
	sendDesiredStateUpdate    = control.SendDesiredStateUpdate
	sendInstalledPackages     = control.SendInstalledPackages
	pushOperationalMode       = control.PushOperationalMode
	nodeConnectedHere         = control.NodeConnectedHere
	requestHelmsmanRestart    = control.RequestHelmsmanRestart
	nodeUpdateResultsUnusable = control.NodeUpdateResultsUnusable
)

// errNoResultQueue holds an update for a node whose Helmsman cannot keep its
// result.
var errNoResultQueue = errors.New("the node's Helmsman registered without a usable result queue and could lose the update's result; no update starts until it registers with one")

// newUpdateAttempt is the attempt a start saves and sends, with its own ID.
// Only the replica that holds the node's connection starts one.
func newUpdateAttempt(nodeID, clusterID, targetRelease string, components []*ipcpb.DesiredComponent) (control.UpdateAttempt, error) {
	attempt := control.UpdateAttempt{ClusterID: clusterID}
	for _, component := range components {
		if component != nil && control.IsMistComponent(component.GetComponent()) {
			attempt.IncludesMist = sql.NullBool{Bool: true, Valid: true}
			attempt.MistPackage = mistPackageIdentity(component)
			attempt.MistVersion = strings.TrimSpace(component.GetVersion())
		}
	}
	attempt.IncludesMist.Valid = true
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return control.UpdateAttempt{}, fmt.Errorf("new update attempt ID for %s at %s: %w", nodeID, targetRelease, err)
	}
	attempt.ID = hex.EncodeToString(b[:])
	return attempt, nil
}

// mistPackageIdentity is what Helmsman installs a Mist package under: its
// checksum, or its artifact URL when the release names no checksum.
func mistPackageIdentity(component *ipcpb.DesiredComponent) string {
	if checksum := strings.TrimSpace(component.GetChecksum()); checksum != "" {
		return checksum
	}
	return strings.TrimSpace(component.GetArtifactUrl())
}

// startsWait reports whether new updates wait because a live replica is below
// the update feature level. Such a replica saves updates without attempt IDs
// and acknowledges results without saving them. Updates already sent still
// end. A replica that cannot read the replica ledger starts nothing.
func startsWait(ctx context.Context, nodeID, targetRelease string) (bool, error) {
	db := control.GetDB()
	if db == nil {
		return false, nil
	}
	older, err := foghorndb.New(db).CountLiveReplicasBelowUpdateFeatureLevel(ctx, foghorndb.CountLiveReplicasBelowUpdateFeatureLevelParams{
		LivenessSeconds: int32(mediaauthority.ReplicaLivenessWindow / time.Second),
		Level:           mediaauthority.ReplicaUpdateFeatureLevel,
	})
	if err != nil {
		return true, fmt.Errorf("read the update feature level of the live replicas: %w", err)
	}
	if older == 0 {
		return false, nil
	}
	control.LogNodeUpdateHold(nodeID, targetRelease, fmt.Errorf("%d live Foghorn replica(s) below update feature level %d; new updates wait for them",
		older, mediaauthority.ReplicaUpdateFeatureLevel))
	return true, nil
}

type MistUpdateRequest struct {
	NodeID        string
	ClusterID     string
	TargetRelease string
	Components    []*ipcpb.DesiredComponent
	DrainDeadline time.Duration
	Force         bool

	// Decided is the saved state that led to this request. Nothing is done
	// once it has changed. Without it, ApplyMistUpdate reads the state.
	Decided *updateProgress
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
	if req.Decided != nil && !progress.same(*req.Decided) {
		return nil
	}
	if progress.TargetRelease == req.TargetRelease && (progress.Phase == "updating" || progress.Phase == "warming") {
		return expireSentUpdate(ctx, req.NodeID, progress)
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
	// Updates are never relayed: the replica that holds the connection starts
	// this one.
	if !nodeConnectedHere(req.NodeID) {
		return nil
	}
	if nodeUpdateResultsUnusable(req.NodeID) {
		control.LogNodeUpdateHold(req.NodeID, req.TargetRelease, errNoResultQueue)
		return nil
	}
	if wait, waitErr := startsWait(ctx, req.NodeID, req.TargetRelease); wait || waitErr != nil {
		return waitErr
	}
	attempt, err := newUpdateAttempt(req.NodeID, req.ClusterID, req.TargetRelease, req.Components)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(desiredStateApplyTimeout).Truncate(time.Microsecond)
	start := control.SavedNodeUpdate{
		TargetRelease: req.TargetRelease, Phase: "updating", Deadline: deadline, ExpectedComponents: expected, Attempt: &attempt,
	}
	started := progress.after(start)
	if saved, err := control.SaveNodeUpdateStateIfUnchanged(ctx, req.NodeID, progress.saved(), start); err != nil {
		return errors.Join(err, undoUnconfirmedStart(ctx, req.NodeID, progress, started))
	} else if !saved {
		return nil
	}
	if err := sendDesiredStateUpdate(req.NodeID, attempt.ID, &ipcpb.DesiredStateUpdate{
		ClusterId:     req.ClusterID,
		NodeId:        req.NodeID,
		TargetRelease: req.TargetRelease,
		Components:    req.Components,
	}); errors.Is(err, control.ErrMistUpdateHeld) {
		return returnHeldNodeToIdle(ctx, req.NodeID, req.TargetRelease, progress, started, err)
	} else if err != nil {
		return persistFailure(ctx, req.NodeID, req.TargetRelease, started, err, deadline)
	}
	return nil
}

// expireSentUpdate gives a sent update without a deadline its deadline, and
// fails one whose deadline passed. Both save only over progress.
func expireSentUpdate(ctx context.Context, nodeID string, progress updateProgress) error {
	next := control.SavedNodeUpdate{TargetRelease: progress.TargetRelease, Phase: progress.Phase}
	switch {
	case progress.Deadline.IsZero():
		next.Deadline = time.Now().Add(desiredStateApplyTimeout)
	case deadlineExpired(progress.Deadline):
		next.Phase, next.LastError = "failed", "update apply result deadline reached"
	default:
		return nil
	}
	_, _, err := savePhase(ctx, nodeID, progress, next)
	return err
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
	if req.Decided != nil && !progress.same(*req.Decided) {
		return nil
	}
	if progress.TargetRelease != "" && progress.TargetRelease != req.TargetRelease && progress.Phase != "idle" && progress.Phase != "failed" {
		return nil
	}
	if updatePhaseCanDrainOrSend(progress.Phase) {
		if _, hold := withoutHeldMist(req.NodeID, req.Components); hold != nil {
			return recordHold(ctx, req.NodeID, req.TargetRelease, progress, hold)
		}
	}

	// Every phase below is saved only over the state it was decided on, and
	// each save of a step is decided on the one before it.
	phase := func(name string, deadline time.Time) control.SavedNodeUpdate {
		return control.SavedNodeUpdate{TargetRelease: req.TargetRelease, Phase: name, Deadline: deadline}
	}
	failed := func(reason string, deadline time.Time) control.SavedNodeUpdate {
		return control.SavedNodeUpdate{TargetRelease: req.TargetRelease, Phase: "failed", LastError: reason, Deadline: deadline}
	}
	save := func(from updateProgress, next control.SavedNodeUpdate) error {
		_, _, err := savePhase(ctx, req.NodeID, from, next)
		return err
	}
	// Without a result queue the update's result could be lost, and the
	// attempt would end unknown and keep Mist from the node until an operator
	// retry. Nothing starts, and a drain under way ends before its send: the
	// node returns to service, idle with the reason.
	if updatePhaseCanDrainOrSend(progress.Phase) && nodeUpdateResultsUnusable(req.NodeID) {
		if progress.Phase == "" || progress.Phase == "idle" || progress.Phase == "failed" {
			control.LogNodeUpdateHold(req.NodeID, req.TargetRelease, errNoResultQueue)
			return nil
		}
		return returnHeldNodeToIdle(ctx, req.NodeID, req.TargetRelease, progress, progress, errNoResultQueue)
	}
	switch progress.Phase {
	case "", "idle", "failed":
		deadline := time.Now().Add(req.DrainDeadline)
		cordoning, saved, err := savePhase(ctx, req.NodeID, progress, phase("cordoning", deadline))
		if err != nil || !saved {
			return err
		}
		if err := cordonNodeForUpdate(ctx, req.NodeID); err != nil {
			return persistFailure(ctx, req.NodeID, req.TargetRelease, cordoning, err, time.Time{})
		}
		return save(cordoning, phase("draining", deadline))
	case "cordoning":
		deadline := progress.Deadline
		if deadline.IsZero() {
			deadline = time.Now().Add(req.DrainDeadline)
		}
		if err := cordonNodeForUpdate(ctx, req.NodeID); err != nil {
			return persistFailure(ctx, req.NodeID, req.TargetRelease, progress, err, deadline)
		}
		return save(progress, phase("draining", deadline))
	case "draining":
		deadline := progress.Deadline
		if deadline.IsZero() {
			deadline = time.Now().Add(req.DrainDeadline)
		}
		if state.DefaultManager().GetNodeActiveStreams(req.NodeID) > 0 && time.Now().Before(deadline) {
			return nil
		}
		if state.DefaultManager().GetNodeActiveStreams(req.NodeID) > 0 && !req.Force {
			return save(progress, failed("drain deadline reached", deadline))
		}
		drained, saved, err := savePhase(ctx, req.NodeID, progress, phase("drained", deadline))
		if err != nil || !saved {
			return err
		}
		progress = drained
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
		if !nodeConnectedHere(req.NodeID) {
			return nil
		}
		if wait, waitErr := startsWait(ctx, req.NodeID, req.TargetRelease); wait || waitErr != nil {
			return waitErr
		}
		attempt, err := newUpdateAttempt(req.NodeID, req.ClusterID, req.TargetRelease, req.Components)
		if err != nil {
			return err
		}
		applyDeadline := time.Now().Add(desiredStateApplyTimeout).Truncate(time.Microsecond)
		sending := phase("updating_restore", applyDeadline)
		sending.ExpectedComponents = expected
		sending.Attempt = &attempt
		started, saved, err := savePhase(ctx, req.NodeID, progress, sending)
		if err != nil || !saved {
			return err
		}
		if err := sendDesiredStateUpdate(req.NodeID, attempt.ID, &ipcpb.DesiredStateUpdate{
			ClusterId:            req.ClusterID,
			NodeId:               req.NodeID,
			TargetRelease:        req.TargetRelease,
			Components:           req.Components,
			CordonToken:          token,
			CordonTokenExpiresAt: timestamppb.New(applyDeadline),
		}); errors.Is(err, control.ErrMistUpdateHeld) {
			return returnHeldNodeToIdle(ctx, req.NodeID, req.TargetRelease, progress, started, err)
		} else if err != nil {
			return persistFailure(ctx, req.NodeID, req.TargetRelease, started, err, applyDeadline)
		}
		return nil
	case "updating", "updating_restore":
		if progress.Deadline.IsZero() {
			return save(progress, phase(progress.Phase, time.Now().Add(desiredStateApplyTimeout)))
		}
		if deadlineExpired(progress.Deadline) {
			return save(progress, failed("update apply result deadline reached", progress.Deadline))
		}
		return nil
	case "warming", "warming_restore":
		return followWarmup(ctx, req.NodeID, req.TargetRelease, progress)
	default:
		return save(progress, failed(fmt.Sprintf("unknown update phase %q", progress.Phase), progress.Deadline))
	}
}

// failWarmup saves the failure of the warm-up in progress and then fences the
// node. A warm-up that another save replaced is left alone, and so is the mode.
// cause, when given, is returned after the failure is handled.
func failWarmup(ctx context.Context, nodeID string, progress updateProgress, failure control.SavedNodeUpdate, cause error) error {
	_, saved, err := savePhase(ctx, nodeID, progress, failure)
	if err != nil {
		return errors.Join(cause, fmt.Errorf("save warm-up failure: %w", err))
	}
	if saved {
		if fenceErr := fenceNodeAfterUpdateFailure(ctx, nodeID); fenceErr != nil {
			return errors.Join(cause, fmt.Errorf("post-warmup fence: %w", fenceErr))
		}
	}
	return cause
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
	// The attempt of the earlier update decides what may follow it.
	before.Attempt = &control.UpdateAttempt{ID: progress.AttemptID, IncludesMist: progress.AttemptIncludesMist, ClusterID: progress.ClusterID}
	if _, err := control.SaveNodeUpdateStateIfUnchanged(undoCtx, nodeID, started.saved(), before); err != nil {
		return fmt.Errorf("undo the unconfirmed start: %w", err)
	}
	return nil
}

// errNodeModeTaken is the cordon's failure when another mode was saved since
// the node's mode was read: an operator's, or a newer one.
var errNodeModeTaken = errors.New("node mode changed since it was read; the update flow does not replace it")

func cordonNodeForUpdate(ctx context.Context, nodeID string) error {
	applied, err := state.DefaultManager().SetNodeOperationalModeForUpdateFlow(ctx, nodeID, state.NodeModeDraining, control.UpdateOrchestratorModeSetter)
	if err != nil {
		return err
	}
	if !applied {
		return errNodeModeTaken
	}
	return pushOperationalMode(nodeID, ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_DRAINING)
}

func fenceNodeAfterUpdateFailure(ctx context.Context, nodeID string) error {
	return control.FenceNodeAfterUpdateFailure(ctx, nodeID, nil)
}

// restoreNodeRouting returns the node to normal mode unless another mode was
// saved since it was read, which stays.
func restoreNodeRouting(ctx context.Context, nodeID string) error {
	applied, err := state.DefaultManager().SetNodeOperationalModeForUpdateFlow(ctx, nodeID, state.NodeModeNormal, control.UpdateOrchestratorModeSetter)
	if err != nil || !applied {
		return err
	}
	return pushOperationalMode(nodeID, ipcpb.NodeOperationalMode_NODE_OPERATIONAL_MODE_NORMAL)
}

// persistFailure saves cause as the failure of the update saved as from, and
// returns cause.
func persistFailure(ctx context.Context, nodeID, targetRelease string, from updateProgress, cause error, deadline time.Time) error {
	if _, _, err := savePhase(ctx, nodeID, from, control.SavedNodeUpdate{
		TargetRelease: targetRelease, Phase: "failed", LastError: cause.Error(), Deadline: deadline,
	}); err != nil {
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
	// The saved attempt. AttemptIncludesMist is invalid for an attempt a
	// replica below update feature level 1 started.
	AttemptID           string
	AttemptIncludesMist sql.NullBool
	ClusterID           string
	// RowVersion is valid when it is known: read, or counted from a save.
	RowVersion sql.NullInt64
}

func (p updateProgress) saved() control.SavedNodeUpdate {
	return control.SavedNodeUpdate{
		TargetRelease: p.TargetRelease, Phase: p.Phase, Deadline: p.Deadline,
		UpdatedAt: p.UpdatedAt, ExpectedComponents: p.ExpectedComponents, RowVersion: p.RowVersion,
	}
}

func (p updateProgress) same(other updateProgress) bool {
	return p.TargetRelease == other.TargetRelease && p.Phase == other.Phase && p.Deadline.Equal(other.Deadline) &&
		p.UpdatedAt.Equal(other.UpdatedAt) && maps.Equal(p.ExpectedComponents, other.ExpectedComponents) &&
		p.AttemptID == other.AttemptID && p.RowVersion == other.RowVersion
}

func loadProgress(ctx context.Context, nodeID string) (updateProgress, error) {
	db := control.GetDB()
	if db == nil {
		return updateProgress{}, nil
	}
	row, err := foghorndb.New(db).GetNodeUpdateProgress(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return updateProgress{}, nil
	}
	if err != nil {
		return updateProgress{}, err
	}
	return decodeProgress(nodeID, savedProgressRow(row))
}

// savedProgressRow is a saved update state as the queries return it.
type savedProgressRow foghorndb.GetNodeUpdateProgressRow

func openProgressRow(row foghorndb.ListOpenNodeUpdatesRow) savedProgressRow {
	return savedProgressRow{
		TargetRelease: row.TargetRelease, Phase: row.Phase, Deadline: row.Deadline, UpdatedAt: row.UpdatedAt,
		ExpectedComponents: row.ExpectedComponents, AttemptID: row.AttemptID, AttemptIncludesMist: row.AttemptIncludesMist,
		ClusterID: row.ClusterID, RowVersion: row.RowVersion,
	}
}

func decodeProgress(nodeID string, row savedProgressRow) (updateProgress, error) {
	progress := updateProgress{
		TargetRelease: row.TargetRelease, Phase: row.Phase, UpdatedAt: row.UpdatedAt,
		AttemptID: row.AttemptID, AttemptIncludesMist: row.AttemptIncludesMist, ClusterID: row.ClusterID,
		RowVersion: sql.NullInt64{Int64: row.RowVersion, Valid: true},
	}
	if row.Deadline.Valid {
		progress.Deadline = row.Deadline.Time
	}
	if row.ExpectedComponents != "" {
		if err := json.Unmarshal([]byte(row.ExpectedComponents), &progress.ExpectedComponents); err != nil {
			return updateProgress{}, fmt.Errorf("parse expected components for %s: %w", nodeID, err)
		}
	}
	return progress, nil
}

// savePhase saves next only over from, the state it was decided on, and
// returns the state saved then. It saves nothing and returns false once
// another replica or a result has changed that state. The returned state has
// no update time, so a next save over it compares the rest.
func savePhase(ctx context.Context, nodeID string, from updateProgress, next control.SavedNodeUpdate) (updateProgress, bool, error) {
	next.Deadline = next.Deadline.Truncate(time.Microsecond)
	saved, err := control.SaveNodeUpdateStateIfUnchanged(ctx, nodeID, from.saved(), next)
	if err != nil || !saved {
		return from, false, err
	}
	return from.after(next), true, nil
}

// after is the state that saving next over p leaves. A save keeps the deadline
// and components that next lacks, and the attempt unless next has one. Every
// save of a state raises its row version; a new state starts at 0.
func (p updateProgress) after(next control.SavedNodeUpdate) updateProgress {
	out := updateProgress{
		TargetRelease: next.TargetRelease, Phase: next.Phase, Deadline: p.Deadline, ExpectedComponents: p.ExpectedComponents,
		AttemptID: p.AttemptID, AttemptIncludesMist: p.AttemptIncludesMist, ClusterID: p.ClusterID,
	}
	if !next.Deadline.IsZero() {
		out.Deadline = next.Deadline
	}
	if len(next.ExpectedComponents) > 0 {
		out.ExpectedComponents = next.ExpectedComponents
	}
	if next.Attempt != nil {
		out.AttemptID, out.AttemptIncludesMist, out.ClusterID = next.Attempt.ID, next.Attempt.IncludesMist, next.Attempt.ClusterID
	}
	switch {
	case p.Phase == "":
		out.RowVersion = sql.NullInt64{Valid: true}
	case p.RowVersion.Valid:
		out.RowVersion = sql.NullInt64{Int64: p.RowVersion.Int64 + 1, Valid: true}
	}
	return out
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
