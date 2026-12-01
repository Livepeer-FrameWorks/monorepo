package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	fwcfg "frameworks/cli/internal/config"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients"
	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// unpauseNoOtherClusters confirms that no other cluster can be on the release.
	unpauseNoOtherClusters = "none"

	releaseTargetUnpauseWarning = "Foghorn can start updates in this cluster as soon as it reads the unpaused target. " +
		"The edge check and your confirmation do not prove that another cluster's update has ended, and an update can start between the check and the save. " +
		"Only the targets of this manifest are protected, and only from other 'target unpause' commands: 'target set', older CLIs and direct database changes can still unpause a cluster. " +
		"Do not run other target changes at the same time."
)

// releaseTargetUnpauseQM has the only Quartermaster calls that `target unpause`
// makes besides the edge check's reads.
type releaseTargetUnpauseQM interface {
	GetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.GetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error)
	SetClusterReleaseTarget(ctx context.Context, req *quartermasterpb.SetClusterReleaseTargetRequest) (*quartermasterpb.ClusterReleaseTargetResponse, error)
}

type releaseTargetUnpause struct {
	ClusterID string `json:"cluster_id"`
	// Result is unpaused, refused, not_confirmed, changed or unconfirmed.
	Result       string   `json:"result"`
	EdgeCheck    string   `json:"edge_check"`
	UpdateCheck  string   `json:"update_check,omitempty"`
	UnclearEdges []string `json:"unclear_edges,omitempty"`
	SkippedEdges []string `json:"skipped_edges,omitempty"`
	// ConfirmedChecked names the other clusters that the operator said they
	// checked.
	ConfirmedChecked []string `json:"confirmed_checked_clusters"`
	// Read is every manifest target that the save was based on. Now is every
	// one that the last read found, nil when that read failed.
	Read    []releaseTargetListEntry `json:"read,omitempty"`
	Now     []releaseTargetListEntry `json:"now,omitempty"`
	Changes []string                 `json:"changes,omitempty"`
	Warning string                   `json:"warning"`
}

func newClusterReleaseTargetUnpauseCmd() *cobra.Command {
	var clusterID, confirmed string
	cmd := &cobra.Command{
		Use:   "unpause --cluster-id <cluster>",
		Short: "Unpause one manifest cluster's pinned edge release target",
		Long: `Unpause the edge release target of one manifest cluster. Nothing else in the
target changes. The command needs a platform context for the manifest, and a
Quartermaster that supports unpause. An older one refuses the request and saves
nothing.

Every manifest cluster must have a target, and the target to unpause must be
paused and pinned to a version. You must name exactly the other manifest clusters
that are unpaused and pinned to that version or following a channel, after you
have checked them. Type the names, or pass them to --confirm-checked-clusters.
Use "` + unpauseNoOtherClusters + `" when there are none.

The command then checks the edges of every manifest cluster and refuses if an
update can be running or its state is not known. Nothing skips that check. It
reads every target again and sends one request. Quartermaster unpauses the
target only if no manifest target has changed since the first read.

The command never retries. If the reply is unclear, the target can be unpaused
or not. Read every target, check the clusters again, and confirm again.

` + releaseTargetUnpauseWarning,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clusterID = strings.TrimSpace(clusterID)
			if clusterID == "" {
				return fmt.Errorf("--cluster-id is required")
			}
			// Manifest and context notices must not mix with the result.
			out := cmd.OutOrStdout()
			cmd.SetOut(cmd.ErrOrStderr())
			defer cmd.SetOut(out)
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			if rc.Cleanup != nil {
				defer rc.Cleanup()
			}
			clusterIDs := rc.Manifest.AllClusterIDs()
			if !slices.Contains(clusterIDs, clusterID) {
				return fmt.Errorf("cluster %s is not in the selected manifest", clusterID)
			}
			qm, ctxCfg, cleanup, err := clusterNodesQMClient(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			// A selected manifest also selects its own control plane.
			if !clusterManifestSelected(cmd) && !contextTargetsManifest(ctxCfg, rc.Manifest) {
				return fmt.Errorf("the active context's cluster %q is not in the selected manifest", ctxCfg.ClusterID)
			}
			check := func() (findings, skipped []string) {
				var statuses func(context.Context, string) ([]*foghorncontrolpb.NodeUpdateStatus, error)
				fhCtx, resolver, fhCleanup, accessErr := clusterLifecycleAccess(cmd)
				if accessErr != nil {
					statuses = func(context.Context, string) ([]*foghorncontrolpb.NodeUpdateStatus, error) { return nil, accessErr }
				} else {
					defer fhCleanup()
					src := &liveEdgeRolloutSource{fhCtx: fhCtx, resolver: resolver, foghorns: map[string]*fhclient.GRPCClient{}}
					defer src.Close()
					statuses = src.NodeStatuses
				}
				for _, id := range clusterIDs {
					unclear, removed := unclearEdgeUpdates(cmd.Context(), qm, ctxCfg, statuses, id)
					for _, finding := range unclear {
						findings = append(findings, fmt.Sprintf("cluster %s: %s", id, finding))
					}
					for _, edge := range removed {
						skipped = append(skipped, fmt.Sprintf("cluster %s: %s", id, edge))
					}
				}
				return findings, skipped
			}
			names := func(targets []releaseTargetListEntry) (string, error) {
				if cmd.Flags().Changed("confirm-checked-clusters") {
					return confirmed, nil
				}
				return askCheckedClusters(cmd, clusterID, targets)
			}
			result, unpauseErr := unpauseReleaseTarget(cmd.Context(), qm, ctxCfg, clusterID, clusterIDs, names, check)
			return errors.Join(unpauseErr, printReleaseTargetUnpause(out, result, output == "json"))
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "cluster ID to unpause (required)")
	cmd.Flags().StringVar(&confirmed, "confirm-checked-clusters", "", "comma-separated IDs of exactly the other clusters that can be on this release and that you have checked, or \""+unpauseNoOtherClusters+"\"; asks when not set")
	return cmd
}

// askCheckedClusters shows every target on stderr, but does not choose the
// clusters for the operator.
func askCheckedClusters(cmd *cobra.Command, clusterID string, targets []releaseTargetListEntry) (string, error) {
	w := cmd.ErrOrStderr()
	for _, target := range targets {
		_, _ = fmt.Fprintln(w, target.line())
	}
	_, _ = fmt.Fprintf(w, "%s\nTo unpause %s, type the IDs, separated by commas, of the other clusters that are unpaused and pinned to its version or following a channel, after you have checked them (or \"%s\"): ",
		releaseTargetUnpauseWarning, clusterID, unpauseNoOtherClusters)
	typed, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read the confirmation: %w", err)
	}
	return strings.TrimRight(typed, "\r\n"), nil
}

// sameCheckedClusters reports whether names is exactly want, in any order.
func sameCheckedClusters(names string, want []string) bool {
	if len(want) == 0 {
		return strings.TrimSpace(names) == unpauseNoOtherClusters
	}
	got := strings.Split(names, ",")
	for i := range got {
		got[i] = strings.TrimSpace(got[i])
	}
	slices.Sort(got)
	return slices.Equal(got, want)
}

// unpauseReleaseTarget unpauses clusterID with one request that contains every
// manifest target as it was first read. The operator confirms before the edge
// check, so the check does not age while the command waits for them.
func unpauseReleaseTarget(ctx context.Context, qm releaseTargetUnpauseQM, ctxCfg fwcfg.Context, clusterID string, clusterIDs []string,
	names func([]releaseTargetListEntry) (string, error), check func() (findings, skipped []string)) (releaseTargetUnpause, error) {
	result := releaseTargetUnpause{ClusterID: clusterID, Result: "refused", EdgeCheck: edgeCheckNotDone,
		ConfirmedChecked: []string{}, Warning: releaseTargetUnpauseWarning}
	// read needs the target of every manifest cluster.
	read := func(ctx context.Context) ([]*quartermasterpb.ClusterReleaseTarget, []releaseTargetListEntry, error) {
		var targets []*quartermasterpb.ClusterReleaseTarget
		var entries []releaseTargetListEntry
		for _, id := range clusterIDs {
			cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
			resp, err := qm.GetClusterReleaseTarget(cctx, &quartermasterpb.GetClusterReleaseTargetRequest{ClusterId: id})
			cancel()
			if status.Code(err) == codes.NotFound {
				return nil, nil, fmt.Errorf("manifest cluster %s has no target", id)
			}
			if err != nil {
				return nil, nil, fmt.Errorf("read the target of cluster %s: %w", id, err)
			}
			entry, err := newReleaseTargetListEntry(resp.GetTarget())
			if err != nil {
				return nil, nil, err
			}
			if resp.GetTarget().GetClusterId() != id {
				return nil, nil, fmt.Errorf("quartermaster returned the target of cluster %q for cluster %s", resp.GetTarget().GetClusterId(), id)
			}
			targets, entries = append(targets, resp.GetTarget()), append(entries, entry)
		}
		return targets, entries, nil
	}

	first, entries, err := read(ctx)
	if err != nil {
		return result, err
	}
	result.Read, result.Now = entries, entries
	own := first[slices.Index(clusterIDs, clusterID)]
	if !own.GetPaused() {
		return result, fmt.Errorf("the target of cluster %s is not paused", clusterID)
	}
	if own.GetTargetVersion() == "" {
		return result, fmt.Errorf("the target of cluster %s follows its channel; only a target pinned to a version can be unpaused", clusterID)
	}
	var checked []string
	for _, target := range first {
		if target != own && !target.GetPaused() && (target.GetTargetVersion() == "" || target.GetTargetVersion() == own.GetTargetVersion()) {
			checked = append(checked, target.GetClusterId())
		}
	}
	given, err := names(entries)
	if err == nil && !sameCheckedClusters(given, checked) {
		err = fmt.Errorf("the names %q are not exactly the other manifest clusters that are unpaused and pinned to %s or following a channel", given, own.GetTargetVersion())
	}
	if err != nil {
		result.Result = "not_confirmed"
		return result, fmt.Errorf("the unpause of cluster %s was not confirmed: %w", clusterID, err)
	}
	result.ConfirmedChecked = append(result.ConfirmedChecked, checked...)

	result.UnclearEdges, result.SkippedEdges = check()
	if len(result.UnclearEdges) > 0 {
		result.EdgeCheck, result.UpdateCheck = edgeCheckUnclear, "An update can be running, or its state is not known."
		return result, fmt.Errorf("cluster %s was not unpaused, because an update can be running or its state is not known:\n  %s",
			clusterID, strings.Join(result.UnclearEdges, "\n  "))
	}
	result.EdgeCheck, result.UpdateCheck = edgeCheckClear, edgeUpdateNoneFound

	last, entries, err := read(ctx)
	if err != nil {
		result.Result, result.Now = "changed", nil
		return result, fmt.Errorf("the targets could not all be read again, so nothing was sent; read the targets again: %w", err)
	}
	result.Now, result.Changes = entries, unpauseChanges(first, last, true)
	if len(result.Changes) > 0 {
		result.Result = "changed"
		return result, fmt.Errorf("the targets changed, so nothing was sent (%s); read the targets again", strings.Join(result.Changes, "; "))
	}

	saved, saveErr := func() (*quartermasterpb.ClusterReleaseTarget, error) {
		cctx, cancel := clusterNodesRPCContext(ctx, ctxCfg, edgeReleaseSyncRPCTimeout)
		defer cancel()
		// Only this field is set. A Quartermaster without it finds no target and
		// refuses the request.
		resp, rpcErr := qm.SetClusterReleaseTarget(clients.WithSingleAttempt(cctx), &quartermasterpb.SetClusterReleaseTargetRequest{
			Unpause: &quartermasterpb.UnpauseClusterReleaseTarget{ClusterId: clusterID, Expected: first, CheckedClusterIds: checked},
		})
		return resp.GetTarget(), rpcErr
	}()
	if status.Code(saveErr) == codes.InvalidArgument && status.Convert(saveErr).Message() == "cluster target required" {
		return result, fmt.Errorf("this Quartermaster does not support unpause and saved nothing; upgrade every replica first: %w", saveErr)
	}

	// Reads the targets even when the request ended because ctx was canceled.
	now, entries, readErr := read(context.WithoutCancel(ctx))
	result.Now = entries
	if saveErr != nil {
		result.Result = "unconfirmed"
		if readErr == nil {
			result.Changes = unpauseChanges(first, now, true)
		}
		return result, fmt.Errorf("the unpause of cluster %s returned an error and can still be saved after this read; read every target again, check the clusters again and confirm again before another attempt: %w",
			clusterID, errors.Join(saveErr, readErr))
	}
	if readErr != nil {
		result.Result = "unconfirmed"
		return result, fmt.Errorf("the unpause of cluster %s succeeded, but the targets could not all be read afterwards; read every target again: %w", clusterID, readErr)
	}
	want := slices.Clone(first)
	want[slices.Index(clusterIDs, clusterID)] = saved
	if result.Changes = unpauseChanges(want, now, true); len(result.Changes) > 0 || saved.GetPaused() || saved.GetClusterId() != clusterID ||
		len(unpauseChanges([]*quartermasterpb.ClusterReleaseTarget{own}, []*quartermasterpb.ClusterReleaseTarget{saved}, false)) != 1 {
		result.Result = "changed"
		return result, fmt.Errorf("cluster %s was unpaused, but the targets are not what was expected (%s); nothing was put back, so read every target again", clusterID, strings.Join(result.Changes, "; "))
	}
	result.Result = "unpaused"
	return result, nil
}

// unpauseChanges names what differs between two reads of the same clusters.
func unpauseChanges(from, to []*quartermasterpb.ClusterReleaseTarget, withTime bool) []string {
	var changes []string
	for i, before := range from {
		differences := releaseTargetChanges(before, to[i])
		if withTime && !before.GetUpdatedAt().AsTime().Equal(to[i].GetUpdatedAt().AsTime()) {
			differences = append(differences, "update time")
		}
		if len(differences) > 0 {
			changes = append(changes, to[i].GetClusterId()+": "+strings.Join(differences, ", "))
		}
	}
	return changes
}

func printReleaseTargetUnpause(w io.Writer, result releaseTargetUnpause, outputJSON bool) error {
	if outputJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	_, _ = fmt.Fprintf(w, "cluster=%s result=%s\n", result.ClusterID, strings.ReplaceAll(result.Result, "_", " "))
	for _, target := range result.Now {
		_, _ = fmt.Fprintf(w, "now: %s\n", target.line())
	}
	for _, change := range result.Changes {
		_, _ = fmt.Fprintf(w, "changed: %s\n", change)
	}
	if len(result.ConfirmedChecked) > 0 {
		_, _ = fmt.Fprintf(w, "confirmed as checked by the operator: %s\n", strings.Join(result.ConfirmedChecked, ", "))
	}
	_, _ = fmt.Fprintf(w, "edge check: %s\n", edgeCheckText[result.EdgeCheck])
	for _, finding := range result.UnclearEdges {
		_, _ = fmt.Fprintf(w, "unclear: %s\n", finding)
	}
	for _, edge := range result.SkippedEdges {
		_, _ = fmt.Fprintf(w, "skipped: %s\n", edge)
	}
	if result.UpdateCheck != "" {
		_, _ = fmt.Fprintln(w, result.UpdateCheck)
	}
	_, err := fmt.Fprintln(w, result.Warning)
	return err
}
