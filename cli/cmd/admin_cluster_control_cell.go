package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"frameworks/cli/internal/ux"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// adminControlCellClient is the Quartermaster surface of the control-cell
// reassignment commands.
// openEdgeUpdatesFunc lists the edge updates the cluster's current control
// cell has open, as "node phase".
type openEdgeUpdatesFunc func(ctx context.Context, clusterID string) ([]string, error)

type adminControlCellClient interface {
	ReassignClusterControlCell(ctx context.Context, req *quartermasterpb.ReassignClusterControlCellRequest) (*quartermasterpb.ClusterControlCellReassignment, error)
	GetClusterControlCellReassignment(ctx context.Context, clusterID string) (*quartermasterpb.ClusterControlCellReassignment, error)
}

func newAdminClustersReassignControlCellCmd() *cobra.Command {
	var target string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "reassign-control-cell <cluster-id>",
		Short: "Move a tenant-private cluster to another Foghorn control cell",
		Long: `Move a tenant-private cluster to another platform control cell.

The previous cell releases the cluster's edges and they reconnect to the new
cell. The reassignment completes when no live edge is still observed by another
cell and fails if edges have not moved by the timeout. Reassigning back to the
previous cell is the rollback. Follow progress with "control-cell <cluster-id>".

A cluster whose current cell has an edge update open is not moved; while the
move runs, no cell starts an edge update for the cluster.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			return runClusterReassignControlCell(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, args[0], target, timeout, output == "json", openEdgeUpdatesOf(cmd))
		},
	}
	cmd.Flags().StringVar(&target, "to", "", "Target platform control cell ID")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "Time edges have to move before the reassignment fails")
	return cmd
}

// openEdgeUpdatesOf asks the cluster's current control cell, through its
// done proof, which edges have an update open: every edge its Foghorn tracks
// or has a saved update for.
func openEdgeUpdatesOf(cmd *cobra.Command) openEdgeUpdatesFunc {
	return func(ctx context.Context, clusterID string) ([]string, error) {
		fh, fhCtx, cleanup, err := clusterNodesFoghornClientFor(cmd, clusterID)
		if err != nil {
			return nil, fmt.Errorf("reach the cluster's control cell: %w", err)
		}
		defer cleanup()
		defer func() { _ = fh.Close() }()
		cctx, cancel := clusterNodesRPCContext(ctx, fhCtx, edgeRolloutRPCTimeout)
		defer cancel()
		statuses, err := fh.ListNodeUpdateStatus(cctx, clusterID)
		if err != nil {
			return nil, fmt.Errorf("list the cluster's edges: %w", err)
		}
		nodeIDs := make([]string, 0, len(statuses.GetNodes()))
		for _, node := range statuses.GetNodes() {
			nodeIDs = append(nodeIDs, node.GetNodeId())
		}
		if len(nodeIDs) == 0 {
			return nil, nil
		}
		resp, err := fh.GetClusterUpdateCompletion(cctx, &foghorncontrolpb.GetClusterUpdateCompletionRequest{ClusterId: clusterID, NodeIds: nodeIDs})
		if err != nil {
			return nil, err
		}
		var open []string
		for _, node := range resp.GetNodes() {
			if node.GetState() == "open" {
				open = append(open, node.GetNodeId()+" "+node.GetPhase())
			}
		}
		return open, nil
	}
}

func newAdminClustersControlCellCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "control-cell <cluster-id>",
		Short: "Show a tenant-private cluster's control cell and reassignment progress",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			qm, ctxCfg, cleanup, err := qmGRPCClientFromContext(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer func() { _ = qm.Close() }()
			return runClusterControlCellStatus(cmd.Context(), cmd.OutOrStdout(), qm, ctxCfg.Auth.JWT, args[0], output == "json")
		},
	}
}

func runClusterReassignControlCell(ctx context.Context, w io.Writer, qm adminControlCellClient, jwt, clusterID, target string, timeout time.Duration, outputJSON bool, openUpdates openEdgeUpdatesFunc) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return fmt.Errorf("--to is required")
	}
	if timeout < time.Minute {
		return fmt.Errorf("--timeout must be at least 1m")
	}
	// The new cell has none of the current cell's saved edge updates and
	// would start its own beside one that still runs, so a cluster with an
	// open update is not moved.
	open, err := openUpdates(ctx, strings.TrimSpace(clusterID))
	switch {
	case status.Code(err) == codes.Unimplemented:
		ux.Warn(w, "The cluster's current control cell runs a Foghorn before v0.3.18 and cannot say whether an edge update is open; moving anyway")
	case err != nil:
		return fmt.Errorf("check the cluster's open edge updates before the move: %w", err)
	case len(open) > 0:
		return fmt.Errorf("cluster %s has open edge updates (%s); move it once they end, see `%s`",
			strings.TrimSpace(clusterID), strings.Join(open, ", "), edgeRolloutStatusCommand)
	}
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.ReassignClusterControlCell(cctx, &quartermasterpb.ReassignClusterControlCellRequest{
		ClusterId:           strings.TrimSpace(clusterID),
		TargetControlCellId: target,
		TimeoutSeconds:      int64(timeout / time.Second),
	})
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Success(w, fmt.Sprintf("Cluster %s is moving from control cell %s to %s", resp.GetClusterId(), resp.GetPreviousControlCellId(), resp.GetControlCellId()))
	printControlCellReassignment(w, resp)
	return nil
}

func runClusterControlCellStatus(ctx context.Context, w io.Writer, qm adminControlCellClient, jwt, clusterID string, outputJSON bool) error {
	cctx, cancel := adminRPCContext(ctx, jwt)
	defer cancel()
	resp, err := qm.GetClusterControlCellReassignment(cctx, strings.TrimSpace(clusterID))
	if err != nil {
		return err
	}
	if outputJSON {
		return writeProtoJSON(w, resp)
	}
	ux.Heading(w, fmt.Sprintf("Cluster %s", resp.GetClusterId()))
	printControlCellReassignment(w, resp)
	return nil
}

func printControlCellReassignment(w io.Writer, r *quartermasterpb.ClusterControlCellReassignment) {
	state := r.GetState()
	if state == "" {
		state = "idle"
	}
	_, _ = fmt.Fprintf(w, "  control cell:  %s\n", r.GetControlCellId())
	if previous := r.GetPreviousControlCellId(); previous != "" {
		_, _ = fmt.Fprintf(w, "  previous cell: %s\n", previous)
	}
	_, _ = fmt.Fprintf(w, "  state:         %s\n", state)
	if r.GetState() != "" && r.GetDeadlineAt() != nil {
		_, _ = fmt.Fprintf(w, "  deadline:      %s\n", r.GetDeadlineAt().AsTime().UTC().Format(time.RFC3339))
	}
	if reason := r.GetError(); reason != "" {
		_, _ = fmt.Fprintf(w, "  error:         %s\n", reason)
	}
	if pending := r.GetPendingNodeIds(); len(pending) > 0 {
		_, _ = fmt.Fprintf(w, "  pending edges: %s\n", strings.Join(pending, ", "))
	}
}
