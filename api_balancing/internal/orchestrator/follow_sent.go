package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
)

// followSentUpdates carries every sent update to its end from the saved rows
// alone: also while its cluster's target is paused or its release is missing,
// and also for a node this Foghorn no longer tracks. It only ends updates and
// warm-ups; it never sends anything. Every save is conditional on the row it
// read, so replicas that run it at the same time do each step once.
func followSentUpdates(ctx context.Context) error {
	db := control.GetDB()
	if db == nil {
		return nil
	}
	rows, err := foghorndb.New(db).ListOpenNodeUpdates(ctx)
	if err != nil {
		return fmt.Errorf("list sent node updates: %w", err)
	}
	var errs []error
	for _, row := range rows {
		progress, err := decodeProgress(row.NodeID, openProgressRow(row))
		if err == nil {
			err = followSentUpdate(ctx, row.NodeID, progress)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("node %s: %w", row.NodeID, err))
		}
	}
	return errors.Join(errs...)
}

func followSentUpdate(ctx context.Context, nodeID string, progress updateProgress) error {
	switch progress.Phase {
	case "updating", "updating_restore":
		return expireSentUpdate(ctx, nodeID, progress)
	case "warming", "warming_restore":
		node := state.DefaultManager().GetNodeState(nodeID)
		if node == nil || !node.IsHealthy || node.IsStale {
			return failDisconnectedWarmup(ctx, nodeID, progress)
		}
		return followWarmup(ctx, nodeID, progress.TargetRelease, progress)
	default:
		return nil
	}
}

// failDisconnectedWarmup records the failure of a warm-up whose node is not
// connected once its deadline passes. A Helmsman-only warm-up waits for the new
// Helmsman to connect, so its failure says that it never did.
func failDisconnectedWarmup(ctx context.Context, nodeID string, progress updateProgress) error {
	if !deadlineExpired(progress.Deadline) {
		return nil
	}
	reason := "node did not reconnect before the update warmup deadline"
	_, helmsman := progress.ExpectedComponents["helmsman"]
	_, mist := progress.ExpectedComponents["mist"]
	if helmsman && !mist {
		reason = control.HelmsmanReconnectFailure
	}
	_, _, err := savePhase(ctx, nodeID, progress, control.SavedNodeUpdate{
		TargetRelease: progress.TargetRelease, Phase: "failed", LastError: reason, Deadline: progress.Deadline,
	})
	return err
}

// followWarmup ends the warm-up saved as progress once the node runs and
// serves what it applied, and fails it at its deadline.
func followWarmup(ctx context.Context, nodeID, targetRelease string, progress updateProgress) error {
	failed := func(reason string) control.SavedNodeUpdate {
		return control.SavedNodeUpdate{TargetRelease: targetRelease, Phase: "failed", LastError: reason, Deadline: progress.Deadline}
	}
	if progress.Deadline.IsZero() {
		_, _, err := savePhase(ctx, nodeID, progress, control.SavedNodeUpdate{
			TargetRelease: targetRelease, Phase: progress.Phase, Deadline: time.Now().Add(90 * time.Second),
		})
		return err
	}
	expected := progress.ExpectedComponents
	if len(expected) == 0 {
		_, _, err := savePhase(ctx, nodeID, progress, failed("warmup expected components missing"))
		return err
	}
	ready, _, err := control.CompleteUpdateWarmupIfReady(ctx, nodeID, targetRelease, expected, progress.UpdatedAt, nil)
	if err != nil {
		return failWarmup(ctx, nodeID, progress, failed(err.Error()), err)
	}
	if ready {
		return nil
	}
	if !deadlineExpired(progress.Deadline) {
		// A Helmsman update waits for the new Helmsman. The process that
		// installed it may not have restarted, for example because its restart
		// waited for a result it could not send; it is asked to.
		if version, helmsman := expected["helmsman"]; helmsman {
			if _, err := requestHelmsmanRestart(nodeID, progress.AttemptID, targetRelease, version, progress.UpdatedAt); err != nil {
				control.LogNodeUpdateHold(nodeID, targetRelease, fmt.Errorf("ask Helmsman to restart into %s: %w", version, err))
			}
		}
		return nil
	}
	return failWarmup(ctx, nodeID, progress, failed("warmup deadline reached"), nil)
}
