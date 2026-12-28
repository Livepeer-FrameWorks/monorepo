package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	qmclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

type releaseComponent struct {
	Version     string                     `json:"version"`
	ArtifactURL string                     `json:"artifact_url"`
	Checksum    string                     `json:"checksum"`
	Artifacts   map[string]releaseArtifact `json:"artifacts"`
	Variants    map[string]releaseVariant  `json:"variants,omitempty"`
	ONNXProfile string                     `json:"onnx_profile,omitempty"`
	// Set from the artifact of the node's platform.
	DebugArtifactURL string `json:"-"`
	DebugChecksum    string `json:"-"`
}

type releaseVariant struct {
	Artifacts map[string]releaseArtifact `json:"artifacts"`
}

type releaseArtifact struct {
	ArtifactURL      string `json:"artifact_url"`
	Checksum         string `json:"checksum"`
	DebugArtifactURL string `json:"debug_artifact_url,omitempty"`
	DebugChecksum    string `json:"debug_checksum,omitempty"`
}

type rolloutPlan struct {
	Canary               bool   `json:"canary"`
	CanaryCount          int    `json:"canary_count"`
	BatchSize            int    `json:"batch_size"`
	CapacityFloor        int    `json:"capacity_floor"`
	CapacityFloorPercent int    `json:"capacity_floor_percent"`
	MaxFailed            int    `json:"max_failed"`
	ErrorAbort           bool   `json:"error_abort"`
	DrainDeadline        string `json:"drain_deadline"`
	Force                bool   `json:"force"`
}

func StartReleaseReconciler(ctx context.Context, qmProvider func() *qmclient.GRPCClient, interval time.Duration, logger logging.Logger) {
	if qmProvider == nil {
		return
	}
	if interval <= 0 {
		interval = time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if qm := qmProvider(); qm != nil {
				if err := ReconcileReleaseTargets(ctx, qm); err != nil && logger != nil {
					logger.WithError(err).Warn("Edge release target reconciliation failed")
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// ReconcileReleaseTargets runs in two steps. The first follows every update
// that was sent to its end, from the saved rows, whatever the targets say.
// The second starts what the unpaused targets still need.
func ReconcileReleaseTargets(ctx context.Context, qm *qmclient.GRPCClient) error {
	var errs []error
	if err := followSentUpdates(ctx); err != nil {
		errs = append(errs, err)
	}
	targets, err := qm.ListClusterReleaseTargets(ctx, &quartermasterpb.ListClusterReleaseTargetsRequest{})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, target := range targets.GetTargets() {
		// While the cluster's control moves to another cell, nothing starts:
		// the new cell does not have this cell's saved updates, and would start
		// its own beside one that still runs.
		if target == nil || target.GetPaused() || target.GetControlCellSwitching() {
			continue
		}
		if err := reconcileTarget(ctx, qm, target); err != nil {
			errs = append(errs, fmt.Errorf("cluster %s: %w", target.GetClusterId(), err))
		}
	}
	return errors.Join(errs...)
}

func reconcileTarget(ctx context.Context, qm *qmclient.GRPCClient, target *quartermasterpb.ClusterReleaseTarget) error {
	version := strings.TrimSpace(target.GetTargetVersion())
	releases, err := qm.ListEdgeReleases(ctx, &quartermasterpb.ListEdgeReleasesRequest{
		Channel: strings.TrimSpace(target.GetChannel()),
		Version: version,
	})
	if err != nil {
		return err
	}
	if len(releases.GetReleases()) == 0 {
		return nil
	}
	release := releases.GetReleases()[0]
	plan, err := parseRolloutPlan(target.GetRolloutPlanJson())
	if err != nil {
		return err
	}
	targetRelease := fmt.Sprintf("%s:%s", release.GetChannel(), release.GetVersion())
	_, snapshot := state.DefaultManager().GetClusterSnapshot()
	clusterNodes := nodesInCluster(snapshot, target.GetClusterId())
	if rolloutFailed(ctx, target.GetClusterId(), targetRelease, plan) {
		return nil
	}
	components, err := parseReleaseComponents(release.GetComponentsJson())
	if err != nil {
		return err
	}
	nodes, err := reconcileEligibleNodes(ctx, clusterNodes, target.GetClusterId())
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		return nil
	}
	if err := reconcileWarmups(ctx, target.GetClusterId(), targetRelease, nodes, plan); err != nil {
		return err
	}
	budget := rolloutBudget(ctx, target.GetClusterId(), clusterNodes, targetRelease, plan)
	// startUpdate sends what a node without an update in progress still needs,
	// if the budget allows it.
	startUpdate := func(node *state.NodeState, progress updateProgress) error {
		decided := progress
		fenced := control.NodeFencedByUpdateOrchestrator(node.NodeID)
		if budget <= 0 && !fenced {
			return nil
		}
		current, err := currentNodeComponents(ctx, node.NodeID)
		if err != nil {
			return err
		}
		direct, _, err := buildComponentsForNode(ctx, components, current, node, targetRelease, progress)
		if err != nil {
			return err
		}
		// An attempt at this target that included Mist and failed, or whose
		// result never came, may still run on the node, so Mist is never sent
		// there again by itself; only a target change or an operator retry
		// starts it. The exception is an attempt whose result proved that its
		// Mist update changed nothing: it is sent again after 1, 2, 4 and 8
		// minutes, and not after the fifth such failure at the target. An
		// attempt that sent no Mist ran no Mist update, and one a replica below
		// update feature level 1 started may have. Not every failure fences the
		// node, so the fence below does not cover this. This looks at all that
		// the node needs, before Mist can be held back: the success of the rest
		// would clear the failure, and Mist would be sent again.
		if progress.Phase == "failed" && progress.TargetRelease == targetRelease && desiredComponentsInclude(direct, "mist") &&
			(!progress.AttemptIncludesMist.Valid || progress.AttemptIncludesMist.Bool) {
			due, dueErr := mistRetryDue(ctx, node.NodeID, progress.AttemptID)
			if dueErr != nil || !due {
				return dueErr
			}
		}
		direct, hold := holdComponents(node.NodeID, components, current, direct)
		if len(direct) == 0 {
			if hold != nil {
				// buildComponentsForNode or another replica can have
				// changed the state since it was loaded.
				progress, err = loadProgress(ctx, node.NodeID)
				if err != nil {
					return err
				}
				return recordHold(ctx, node.NodeID, targetRelease, progress, hold)
			}
			sendInstalledPackages(node.NodeID, installedReleasePackages(components, current, node))
			if fenced {
				return restoreNodeRouting(ctx, node.NodeID)
			}
			return nil
		}
		if hold != nil {
			control.LogNodeUpdateHold(node.NodeID, targetRelease, hold)
		}
		// An attempt at this target already failed and fenced the node; do not
		// restart its media stack every reconcile tick.
		if fenced && progress.Phase == "failed" && progress.TargetRelease == targetRelease {
			return nil
		}
		if budget <= 0 {
			return nil
		}
		// A control-cell move holds the cluster's starts before it checks for
		// open updates; the target is read again here, so a hold that
		// committed after this pass read its targets still stops this start.
		if held, heldErr := clusterStartsHeld(ctx, qm, target.GetClusterId()); heldErr != nil || held {
			return heldErr
		}
		update := DirectUpdateRequest{
			NodeID: node.NodeID, ClusterID: target.GetClusterId(), TargetRelease: targetRelease, Components: direct,
		}
		// For a missing artifact, buildComponentsForNode has just saved a
		// failure itself. It does not stop the other components.
		if !releaseArtifactMissing(components, current, node) {
			update.Decided = &decided
		}
		if err := applyDecidedUpdate(ctx, update, plan); err != nil {
			return err
		}
		budget--
		return nil
	}
	var retries []updateRetry
	for _, node := range nodes {
		progress, err := loadProgress(ctx, node.NodeID)
		if err != nil {
			return err
		}
		// Non-terminal phase for the same target: re-drive through the
		// helper that owns that phase. Without this, a node whose apply
		// outcome was lost wedges in `updating` (or cordoning/draining/
		// drained/updating_restore) forever and consumes rollout budget.
		// The helpers gate internally on phase + deadline; calling them
		// is what advances or expires the state.
		if progress.Phase != "" && progress.Phase != "idle" && progress.Phase != "failed" {
			// Active rollout for a different release (e.g., operator changed
			// the cluster target). The phase still counts against rollout
			// budget via activeUpdateCount, so if its deadline has expired
			// we mark it failed here to free the slot. Otherwise leave it
			// alone and let the original target's helpers carry it.
			if progress.TargetRelease != targetRelease {
				if deadlineExpired(progress.Deadline) {
					if _, _, err = savePhase(ctx, node.NodeID, progress, control.SavedNodeUpdate{
						TargetRelease: progress.TargetRelease, Phase: "failed", Deadline: progress.Deadline,
						LastError: "abandoned: cluster target changed before previous update completed",
					}); err != nil {
						return err
					}
				}
				continue
			}
			if progress.Phase == "warming" || progress.Phase == "warming_restore" {
				continue
			}
			var (
				direct        []*ipcpb.DesiredComponent
				hasComponents bool
			)
			direct, hasComponents, err = buildComponentsForNode(ctx, components, nil, node, targetRelease, progress)
			if err != nil {
				return err
			}
			if !hasComponents {
				continue
			}
			// Only these phases lead to a send. Holding MistServer in the
			// others would stop their deadlines.
			if updatePhaseCanDrainOrSend(progress.Phase) {
				var hold error
				direct, hold = withoutHeldMist(node.NodeID, direct)
				if hold != nil && !holdIsDecided(hold) {
					control.LogNodeUpdateHold(node.NodeID, targetRelease, hold)
					continue
				}
			}
			if drainCanReturnToRollingApply(progress.Phase, direct) {
				current, currentErr := currentNodeComponents(ctx, node.NodeID)
				if currentErr != nil {
					return currentErr
				}
				pending, _, pendingErr := buildComponentsForNode(ctx, components, current, node, targetRelease, progress)
				if pendingErr != nil {
					return pendingErr
				}
				pending, hold := holdComponents(node.NodeID, components, current, pending)
				if hold != nil && !holdIsDecided(hold) {
					control.LogNodeUpdateHold(node.NodeID, targetRelease, hold)
					continue
				}
				if len(pending) == 0 && hold != nil {
					if err = returnHeldNodeToIdle(ctx, node.NodeID, targetRelease, progress, progress, hold); err != nil {
						return err
					}
					continue
				}
				if err = restoreNodeRouting(ctx, node.NodeID); err != nil {
					return err
				}
				if len(pending) == 0 {
					if _, _, err = savePhase(ctx, node.NodeID, progress, control.SavedNodeUpdate{TargetRelease: targetRelease, Phase: "idle"}); err != nil {
						return err
					}
					continue
				}
				if err = ApplyDirectUpdate(ctx, DirectUpdateRequest{
					NodeID:        node.NodeID,
					ClusterID:     target.GetClusterId(),
					TargetRelease: targetRelease,
					Components:    pending,
					Decided:       &progress,
				}); err != nil {
					return err
				}
				continue
			}
			switch progress.Phase {
			case "updating":
				if err = ApplyDirectUpdate(ctx, DirectUpdateRequest{
					NodeID:        node.NodeID,
					ClusterID:     target.GetClusterId(),
					TargetRelease: targetRelease,
					Components:    direct,
					Decided:       &progress,
				}); err != nil {
					return err
				}
			case "updating_restore", "cordoning", "draining", "drained":
				if err = ApplyMistUpdate(ctx, MistUpdateRequest{
					NodeID:        node.NodeID,
					ClusterID:     target.GetClusterId(),
					TargetRelease: targetRelease,
					Components:    direct,
					DrainDeadline: rolloutDrainDeadlineFromPlan(plan),
					Force:         plan.Force,
					Decided:       &progress,
				}); err != nil {
					return err
				}
			}
			continue
		}
		// This state is left by an attempt that changed nothing, and it is
		// retried on every pass. The other nodes go first, or a node that never
		// starts its update would use the whole budget each time.
		if progress.Phase == "idle" && progress.TargetRelease == "" {
			retries = append(retries, updateRetry{node: node, progress: progress})
			continue
		}
		if err := startUpdate(node, progress); err != nil {
			return err
		}
	}
	// The one that has waited longest goes first, so these nodes take turns.
	slices.SortStableFunc(retries, func(a, b updateRetry) int {
		return a.progress.UpdatedAt.Compare(b.progress.UpdatedAt)
	})
	for _, retry := range retries {
		if err := startUpdate(retry.node, retry.progress); err != nil {
			return err
		}
	}
	return nil
}

// clusterStartsHeld reads the cluster's release target again and reports
// whether its control is moving or a move holds its edge updates.
func clusterStartsHeld(ctx context.Context, qm *qmclient.GRPCClient, clusterID string) (bool, error) {
	targets, err := qm.ListClusterReleaseTargets(ctx, &quartermasterpb.ListClusterReleaseTargetsRequest{ClusterId: clusterID})
	if err != nil {
		return false, fmt.Errorf("read the release target of cluster %s again before a start: %w", clusterID, err)
	}
	for _, target := range targets.GetTargets() {
		if target.GetClusterId() == clusterID && target.GetControlCellSwitching() {
			return true, nil
		}
	}
	return false, nil
}

// mistRetryDue reports whether the failed attempt proved that its Mist update
// changed nothing and its bounded retry wait has passed. An attempt without an
// ID never is.
func mistRetryDue(ctx context.Context, nodeID, attemptID string) (bool, error) {
	db := control.GetDB()
	if db == nil || attemptID == "" {
		return false, nil
	}
	due, err := foghorndb.New(db).NodeMistRetryDue(ctx, foghorndb.NodeMistRetryDueParams{NodeID: nodeID, AttemptID: attemptID})
	if err != nil {
		return false, fmt.Errorf("read the Mist retry of %s: %w", nodeID, err)
	}
	return due, nil
}

// updateRetry is a node whose last attempt changed nothing.
type updateRetry struct {
	node     *state.NodeState
	progress updateProgress
}

// installedReleasePackages lists the release packages of the components that
// the node reports at the release's version, and whose install Helmsman records
// beside the files.
func installedReleasePackages(components map[string]releaseComponent, current map[string]string, node *state.NodeState) []*ipcpb.DesiredComponent {
	var installed []*ipcpb.DesiredComponent
	for _, name := range []string{"helmsman", "mist"} {
		desired := components[name]
		if desired.Version == "" || current[name] != desired.Version {
			continue
		}
		if selected, ok := releaseComponentForNode(name, desired, node); ok {
			installed = append(installed, desiredComponentMessage(name, selected))
		}
	}
	return installed
}

// releaseArtifactMissing reports whether the node needs a component that the
// release does not have for its platform.
func releaseArtifactMissing(components map[string]releaseComponent, current map[string]string, node *state.NodeState) bool {
	for component, desired := range components {
		if component == "config_schema" || desired.Version == "" || current[component] == desired.Version {
			continue
		}
		if _, ok := releaseComponentForNode(component, desired, node); !ok {
			return true
		}
	}
	return false
}

func applyDecidedUpdate(ctx context.Context, update DirectUpdateRequest, plan rolloutPlan) error {
	if desiredComponentsRequireDrain(update.Components) {
		return ApplyMistUpdate(ctx, MistUpdateRequest{
			NodeID:        update.NodeID,
			ClusterID:     update.ClusterID,
			TargetRelease: update.TargetRelease,
			Components:    update.Components,
			DrainDeadline: rolloutDrainDeadlineFromPlan(plan),
			Force:         plan.Force,
			Decided:       update.Decided,
		})
	}
	return ApplyDirectUpdate(ctx, update)
}

func applyReleaseUpdate(ctx context.Context, nodeID, clusterID, targetRelease string, components []*ipcpb.DesiredComponent, plan rolloutPlan) error {
	if desiredComponentsRequireDrain(components) {
		return ApplyMistUpdate(ctx, MistUpdateRequest{
			NodeID:        nodeID,
			ClusterID:     clusterID,
			TargetRelease: targetRelease,
			Components:    components,
			DrainDeadline: rolloutDrainDeadlineFromPlan(plan),
			Force:         plan.Force,
		})
	}
	return ApplyDirectUpdate(ctx, DirectUpdateRequest{
		NodeID:        nodeID,
		ClusterID:     clusterID,
		TargetRelease: targetRelease,
		Components:    components,
	})
}

func desiredComponentsInclude(components []*ipcpb.DesiredComponent, name string) bool {
	for _, component := range components {
		if component != nil && component.GetComponent() == name {
			return true
		}
	}
	return false
}

func desiredComponentsRequireDrain(components []*ipcpb.DesiredComponent) bool {
	for _, component := range components {
		if component != nil && component.GetDrainRequired() {
			return true
		}
	}
	return false
}

func drainCanReturnToRollingApply(phase string, components []*ipcpb.DesiredComponent) bool {
	switch phase {
	case "cordoning", "draining", "drained":
		return !desiredComponentsRequireDrain(components)
	default:
		return false
	}
}

// buildComponentsForNode resolves release components for a single node into
// per-platform DesiredComponent messages. When `current` is non-nil, components
// already at the desired version are skipped (no-op detection for fresh starts).
// Pass `current=nil` for re-drives, where the goal is to provide a valid payload
// for the in-flight rollout, not decide what to update. When platform artifact
// resolution fails for a component, the node is persisted as `failed` and that
// component is skipped, mirroring the prior fresh-path behavior. That failure
// is saved only over progress, the state the caller decided on.
func buildComponentsForNode(ctx context.Context, components map[string]releaseComponent, current map[string]string, node *state.NodeState, targetRelease string, progress updateProgress) ([]*ipcpb.DesiredComponent, bool, error) {
	var direct []*ipcpb.DesiredComponent
	for component, desired := range components {
		if component == "config_schema" {
			continue
		}
		if desired.Version == "" {
			continue
		}
		if current != nil && current[component] == desired.Version {
			continue
		}
		selected, ok := releaseComponentForNode(component, desired, node)
		if !ok {
			saved, _, err := savePhase(ctx, node.NodeID, progress, control.SavedNodeUpdate{
				TargetRelease: targetRelease, Phase: "failed", Deadline: time.Now(),
				LastError: fmt.Sprintf("release artifact for %s is not available for %s", component, nodePlatformKey(node)),
			})
			if err != nil {
				return nil, false, err
			}
			progress = saved
			continue
		}
		msg := desiredComponentMessage(component, selected)
		switch component {
		case "mist":
			msg.SwapStrategy = "replace-all-usr1"
		case "helmsman":
			msg.SwapStrategy = "alongside-then-exec"
		default:
			msg.SwapStrategy = "hot-reload"
		}
		direct = append(direct, msg)
	}
	if current != nil && helmsmanRollbackWaitsForMist(components, current) && !errors.Is(mistUpdateHold(node.NodeID), control.ErrMistRequestLoginMissing) {
		direct = slices.DeleteFunc(direct, func(component *ipcpb.DesiredComponent) bool {
			return component.GetComponent() == "helmsman"
		})
		return direct, len(direct) > 0, nil
	}
	direct, err := helmsmanFirst(ctx, node.NodeID, direct, current)
	if err != nil {
		return nil, false, err
	}
	return direct, len(direct) > 0, nil
}

// errHelmsmanRollbackHeld is the hold cause when only an older Helmsman is
// left to send and the node does not report the release's MistServer.
var errHelmsmanRollbackHeld = errors.New("rollback of Helmsman held: the node does not run this release's MistServer, and the older Helmsman may not be able to control the one it runs")

// helmsmanRollbackWaitsForMist reports whether the release moves Helmsman to an
// older version while the node does not report the release's MistServer. A
// Helmsman that logs in with every request controls either MistServer, so it
// applies the release's MistServer before it is replaced. This rule orders
// versions; whether a connection may receive MistServer never depends on them.
func helmsmanRollbackWaitsForMist(components map[string]releaseComponent, current map[string]string) bool {
	mist := components["mist"].Version
	return olderReleaseVersion(components["helmsman"].Version, current["helmsman"]) && (mist == "" || current["mist"] != mist)
}

var releaseVersionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-([A-Za-z]+)\.?(\d*))?$`)

// olderReleaseVersion reports whether a precedes b. It orders release tags such
// as v1.2.3 and v1.2.3-rc10 and returns false when either is anything else.
func olderReleaseVersion(a, b string) bool {
	left := releaseVersionPattern.FindStringSubmatch(strings.TrimSpace(a))
	right := releaseVersionPattern.FindStringSubmatch(strings.TrimSpace(b))
	if left == nil || right == nil {
		return false
	}
	for _, group := range []int{1, 2, 3} {
		if order := compareDigits(left[group], right[group]); order != 0 {
			return order < 0
		}
	}
	if left[4] != right[4] {
		return right[4] == "" || (left[4] != "" && left[4] < right[4])
	}
	return compareDigits(left[5], right[5]) < 0
}

func compareDigits(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
}

// holdComponents drops the components the node may not receive now. The hold
// says why MistServer was dropped, or why a Helmsman rollback is all that is left.
func holdComponents(nodeID string, components map[string]releaseComponent, current map[string]string, direct []*ipcpb.DesiredComponent) ([]*ipcpb.DesiredComponent, error) {
	direct, hold := withoutHeldMist(nodeID, direct)
	if hold != nil || len(direct) > 0 || !helmsmanRollbackWaitsForMist(components, current) {
		return direct, hold
	}
	return direct, cmp.Or(mistUpdateHold(nodeID), errHelmsmanRollbackHeld)
}

// helmsmanFirst sends only the Helmsman component while the node's Helmsman
// is not yet at its target: the other components wait for the next pass. The
// Helmsman that applies a Mist swap is the one that verifies the new controller
// serves and recovers it if not, so it must be the new one. A node never
// swaps Mist under a Helmsman that lacks that recovery.
func helmsmanFirst(ctx context.Context, nodeID string, components []*ipcpb.DesiredComponent, current map[string]string) ([]*ipcpb.DesiredComponent, error) {
	var helmsman *ipcpb.DesiredComponent
	for _, component := range components {
		if component.GetComponent() == "helmsman" {
			helmsman = component
		}
	}
	if helmsman == nil || len(components) == 1 {
		return components, nil
	}
	if current == nil {
		reported, err := currentNodeComponents(ctx, nodeID)
		if err != nil {
			return nil, err
		}
		current = reported
	}
	if current["helmsman"] == helmsman.GetVersion() {
		return components, nil
	}
	return []*ipcpb.DesiredComponent{helmsman}, nil
}

func reconcileWarmups(ctx context.Context, clusterID, targetRelease string, nodes []*state.NodeState, plan rolloutPlan) error {
	for _, node := range nodes {
		progress, err := loadProgress(ctx, node.NodeID)
		if err != nil {
			return err
		}
		if progress.TargetRelease != targetRelease || (progress.Phase != "warming" && progress.Phase != "warming_restore") {
			continue
		}
		warmupComponents := desiredComponentsFromExpected(progress.ExpectedComponents)
		if len(warmupComponents) == 0 {
			_, _, err := savePhase(ctx, node.NodeID, progress, control.SavedNodeUpdate{
				TargetRelease: targetRelease, Phase: "failed", LastError: "warmup expected components missing", Deadline: progress.Deadline,
			})
			return err
		}
		if err := ApplyMistUpdate(ctx, MistUpdateRequest{
			NodeID:        node.NodeID,
			ClusterID:     clusterID,
			TargetRelease: targetRelease,
			Components:    warmupComponents,
			DrainDeadline: rolloutDrainDeadlineFromPlan(plan),
			Force:         plan.Force,
			Decided:       &progress,
		}); err != nil {
			return err
		}
	}
	return nil
}

func desiredComponentsFromExpected(expected map[string]string) []*ipcpb.DesiredComponent {
	out := make([]*ipcpb.DesiredComponent, 0, len(expected))
	for component, version := range expected {
		component = strings.ToLower(strings.TrimSpace(component))
		version = strings.TrimSpace(version)
		if component == "" || version == "" {
			continue
		}
		out = append(out, &ipcpb.DesiredComponent{Component: component, Version: version})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetComponent() < out[j].GetComponent() })
	return out
}

func parseReleaseComponents(raw string) (map[string]releaseComponent, error) {
	var components map[string]releaseComponent
	if err := json.Unmarshal([]byte(raw), &components); err != nil {
		return nil, fmt.Errorf("parse release components: %w", err)
	}
	return components, nil
}

func desiredComponentsForWarmup(components map[string]releaseComponent) []*ipcpb.DesiredComponent {
	out := make([]*ipcpb.DesiredComponent, 0, len(components))
	for component, desired := range components {
		if component == "config_schema" || desired.Version == "" {
			continue
		}
		out = append(out, desiredComponentMessage(component, desired))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetComponent() < out[j].GetComponent() })
	return out
}

func desiredComponentMessage(component string, desired releaseComponent) *ipcpb.DesiredComponent {
	return &ipcpb.DesiredComponent{
		Component:        component,
		Version:          desired.Version,
		ArtifactUrl:      desired.ArtifactURL,
		Checksum:         desired.Checksum,
		OnnxProfile:      desired.ONNXProfile,
		DebugArtifactUrl: desired.DebugArtifactURL,
		DebugChecksum:    desired.DebugChecksum,
	}
}

func eligibleNodes(nodes []*state.NodeState, clusterID string) []*state.NodeState {
	out := make([]*state.NodeState, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.ClusterID != clusterID || !node.IsHealthy || node.IsStale || !nodeAllowsAutomaticReleaseUpdate(node) {
			continue
		}
		out = append(out, node)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out
}

func reconcileEligibleNodes(ctx context.Context, nodes []*state.NodeState, clusterID string) ([]*state.NodeState, error) {
	out := make([]*state.NodeState, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.ClusterID != clusterID || !node.IsHealthy || node.IsStale || !NodeSupportsAutomaticReleaseUpdate(node) {
			continue
		}
		mode := node.OperationalMode
		if mode == "" || mode == state.NodeModeNormal {
			out = append(out, node)
			continue
		}
		if node.OperationalModeSetBy != control.UpdateOrchestratorModeSetter {
			continue
		}
		// A failed warmup fences the node; the rollout owns that fence and must
		// either update the node again or lift it once the node runs the target.
		if mode == state.NodeModeMaintenance {
			out = append(out, node)
			continue
		}
		if mode != state.NodeModeDraining {
			continue
		}
		progress, err := loadProgress(ctx, node.NodeID)
		if err != nil {
			return nil, err
		}
		if updatePhaseInFlight(progress.Phase) {
			out = append(out, node)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out, nil
}

func nodesInCluster(nodes []*state.NodeState, clusterID string) []*state.NodeState {
	out := make([]*state.NodeState, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.ClusterID != clusterID {
			continue
		}
		out = append(out, node)
	}
	return out
}

func nodeAllowsAutomaticReleaseUpdate(node *state.NodeState) bool {
	if !NodeSupportsAutomaticReleaseUpdate(node) {
		return false
	}
	return node.OperationalMode == "" || node.OperationalMode == state.NodeModeNormal
}

// NodeSupportsAutomaticReleaseUpdate reports whether the release reconciler
// can update the node in place: a native or single-image container deploy
// with a known platform.
func NodeSupportsAutomaticReleaseUpdate(node *state.NodeState) bool {
	if node == nil {
		return false
	}
	// Single-image container edges apply in-place component updates exactly
	// like native nodes (s6-supervised swaps); only the legacy multi-container
	// "docker" mode required image rollouts and stays excluded.
	deployMode := strings.ToLower(strings.TrimSpace(node.DeployMode))
	if deployMode != "native" && deployMode != "container" {
		return false
	}
	if nodePlatformKey(node) == "" {
		return false
	}
	return true
}

func updatePhaseInFlight(phase string) bool {
	return phase != "" && phase != "idle" && phase != "failed"
}

func releaseComponentForNode(componentName string, component releaseComponent, node *state.NodeState) (releaseComponent, bool) {
	platform := nodePlatformKey(node)
	if platform == "" {
		return releaseComponent{}, false
	}
	profile := strings.ToLower(strings.TrimSpace(node.ONNXProfile))
	if profile == "" {
		profile = "cpu"
	}
	if profile != "cpu" && (componentName == "mist" || len(component.Variants) > 0) {
		variant, ok := component.Variants[profile]
		if !ok {
			return releaseComponent{}, false
		}
		for _, key := range platformAliases(platform) {
			if artifact, ok := variant.Artifacts[key]; ok {
				component.ArtifactURL = artifact.ArtifactURL
				component.Checksum = artifact.Checksum
				component.DebugArtifactURL = artifact.DebugArtifactURL
				component.DebugChecksum = artifact.DebugChecksum
				component.ONNXProfile = profile
				return component, true
			}
		}
		return releaseComponent{}, false
	}
	for _, key := range platformAliases(platform) {
		if artifact, ok := component.Artifacts[key]; ok {
			component.ArtifactURL = artifact.ArtifactURL
			component.Checksum = artifact.Checksum
			component.DebugArtifactURL = artifact.DebugArtifactURL
			component.DebugChecksum = artifact.DebugChecksum
			component.ONNXProfile = profile
			return component, true
		}
	}
	if component.ArtifactURL != "" || component.Checksum != "" {
		return component, platform == "linux/amd64"
	}
	return releaseComponent{}, false
}

func nodePlatformKey(node *state.NodeState) string {
	if node == nil {
		return ""
	}
	osName := strings.ToLower(strings.TrimSpace(node.OS))
	arch := strings.ToLower(strings.TrimSpace(node.Arch))
	if osName == "" || arch == "" {
		return ""
	}
	return osName + "/" + arch
}

func platformAliases(platform string) []string {
	parts := strings.Split(platform, "/")
	if len(parts) != 2 {
		return []string{platform}
	}
	return []string{platform, parts[0] + "-" + parts[1]}
}

func parseRolloutPlan(raw string) (rolloutPlan, error) {
	plan := rolloutPlan{BatchSize: 1, CanaryCount: 1}
	if strings.TrimSpace(raw) != "" {
		var parsed rolloutPlan
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&parsed); err != nil {
			return rolloutPlan{}, fmt.Errorf("parse rollout plan: %w", err)
		}
		plan = parsed
	}
	if plan.CapacityFloor != 0 || plan.CapacityFloorPercent != 0 {
		return rolloutPlan{}, fmt.Errorf("rollout plan capacity_floor fields are not supported for edge release targets")
	}
	if plan.BatchSize <= 0 {
		plan.BatchSize = 1
	}
	if plan.CanaryCount <= 0 {
		plan.CanaryCount = 1
	}
	if plan.ErrorAbort && plan.MaxFailed <= 0 {
		plan.MaxFailed = 1
	}
	if strings.TrimSpace(plan.DrainDeadline) != "" {
		if _, err := time.ParseDuration(plan.DrainDeadline); err != nil {
			return rolloutPlan{}, fmt.Errorf("parse rollout plan drain_deadline: %w", err)
		}
	}
	return plan, nil
}

func rolloutBudget(ctx context.Context, clusterID string, nodes []*state.NodeState, targetRelease string, plan rolloutPlan) int {
	limit := plan.BatchSize
	if plan.Canary && completedTargetCount(ctx, nodes, targetRelease) == 0 && limit > plan.CanaryCount {
		limit = plan.CanaryCount
	}
	active := activeUpdateCount(ctx, clusterID, nodes)
	if active >= limit {
		return 0
	}
	return limit - active
}

func rolloutFailed(ctx context.Context, clusterID, targetRelease string, plan rolloutPlan) bool {
	if !plan.ErrorAbort && plan.MaxFailed <= 0 {
		return false
	}
	_, snapshot := state.DefaultManager().GetClusterSnapshot()
	return failedTargetCount(ctx, nodesInCluster(snapshot, clusterID), targetRelease) >= plan.MaxFailed
}

func currentNodeComponents(ctx context.Context, nodeID string) (map[string]string, error) {
	out := map[string]string{}
	db := control.GetDB()
	if db == nil {
		return out, fmt.Errorf("component version database unavailable")
	}
	rows, err := foghorndb.New(db).ListNodeComponents(ctx, nodeID)
	if err != nil {
		return out, fmt.Errorf("load node component versions for %s: %w", nodeID, err)
	}
	for _, row := range rows {
		out[row.Component] = row.CurrentVersion
	}
	return out, nil
}

// activeUpdateCount counts the cluster's open updates from the saved rows, so
// a node that left this Foghorn's memory during its update keeps its slot. An
// update an older Foghorn saved has no cluster and counts for the cluster's
// nodes in memory. A read that fails counts every node in memory, so the
// rollout waits rather than starts more.
func activeUpdateCount(ctx context.Context, clusterID string, nodes []*state.NodeState) int {
	db := control.GetDB()
	if db == nil {
		return 0
	}
	nodeIDs := make([]string, 0, len(nodes))
	for _, node := range nodes {
		nodeIDs = append(nodeIDs, node.NodeID)
	}
	open, err := foghorndb.New(db).CountOpenNodeUpdatesInCluster(ctx, foghorndb.CountOpenNodeUpdatesInClusterParams{
		ClusterID: clusterID, NodeIds: nodeIDs,
	})
	if err != nil {
		return len(nodes)
	}
	return int(open)
}

func failedTargetCount(ctx context.Context, nodes []*state.NodeState, targetRelease string) int {
	db := control.GetDB()
	if db == nil {
		return 0
	}
	count := 0
	for _, node := range nodes {
		var phase string
		phase, err := foghorndb.New(db).GetNodeUpdatePhaseForRelease(ctx, foghorndb.GetNodeUpdatePhaseForReleaseParams{
			NodeID: node.NodeID, TargetRelease: targetRelease,
		})
		if err == nil && phase == "failed" {
			count++
		}
	}
	return count
}

func completedTargetCount(ctx context.Context, nodes []*state.NodeState, targetRelease string) int {
	db := control.GetDB()
	if db == nil {
		return 0
	}
	count := 0
	for _, node := range nodes {
		var phase string
		phase, err := foghorndb.New(db).GetNodeUpdatePhaseForRelease(ctx, foghorndb.GetNodeUpdatePhaseForReleaseParams{
			NodeID: node.NodeID, TargetRelease: targetRelease,
		})
		if err == nil && phase == "idle" {
			count++
		}
	}
	return count
}

func rolloutDrainDeadlineFromPlan(plan rolloutPlan) time.Duration {
	if plan.DrainDeadline != "" {
		if d, err := time.ParseDuration(plan.DrainDeadline); err == nil {
			return d
		}
	}
	return 4 * time.Hour
}
