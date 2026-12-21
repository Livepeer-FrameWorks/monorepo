package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"frameworks/cli/internal/ux"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const nodeDrainPollInterval = 15 * time.Second

// errNodeNotConnected means Foghorn answered and holds no connection or state
// for the node. A Foghorn that cannot be reached is a different error.
var errNodeNotConnected = errors.New("the node is not connected to Foghorn")

var errClusterNodeNotFound = errors.New("not found in cluster")

// nodeFence takes one node out of service. Every step can be repeated, so a
// rerun finishes a run that stopped part way.
type nodeFence struct {
	action        string
	currentStatus string
	wait, poll    time.Duration
	setMode       func(mode string) error
	health        func() (*foghorncontrolpb.GetNodeHealthResponse, error)
	setStatus     func(status string) error
}

// run sets the registry status before maintenance mode: the registry decides
// whether the node may return, and it can be written when the node or its
// Foghorn cannot be reached.
func (f nodeFence) run(ctx context.Context, w io.Writer) error {
	target := terminalNodeStatus(f.action)
	if f.action == "remove" {
		if quartermasterpb.NodeStatusIsTerminal(f.currentStatus) {
			// Removing an evicted node must not relabel it.
			target = f.currentStatus
			printSkippedStep(w, "drain", "the node is already "+f.currentStatus)
		} else if err := f.drain(ctx, w); err != nil {
			return err
		}
	}
	if err := f.setStatus(target); err != nil {
		return fmt.Errorf("set registry status %s: %w", target, err)
	}
	err := f.setMode("maintenance")
	if errors.Is(err, errNodeNotConnected) {
		printSkippedStep(w, "maintenance", err.Error()+"; the registry refuses its return")
		return nil
	}
	if err != nil {
		return fmt.Errorf("the registry status is %s, but maintenance mode was not set; run the command again: %w", target, err)
	}
	return nil
}

// drain stops new placement on the node and waits for its streams to end. A
// node that is not connected has nothing that can be drained.
func (f nodeFence) drain(ctx context.Context, w io.Writer) error {
	if f.wait <= 0 {
		return errors.New("remove requires a positive --wait deadline; use cluster nodes evict for immediate fencing")
	}
	err := f.setMode("draining")
	if err == nil {
		err = f.waitForStreams(ctx, w)
	}
	if errors.Is(err, errNodeNotConnected) {
		printSkippedStep(w, "drain", err.Error())
		return nil
	}
	return err
}

func (f nodeFence) waitForStreams(ctx context.Context, w io.Writer) error {
	deadline := time.Now().Add(f.wait)
	disconnected := false
	for {
		resp, err := f.health()
		if err != nil {
			return err
		}
		// Foghorn clears the heartbeat when a node disconnects. A node that has
		// just reconnected looks the same until its first heartbeat, so one
		// reading is not enough.
		wasDisconnected := disconnected
		disconnected = !resp.GetIsHealthy() && resp.GetLastHeartbeat() == ""
		switch {
		case disconnected && wasDisconnected:
			return errNodeNotConnected
		case !disconnected && resp.GetActiveStreams() == 0:
			ux.Result(w, []ux.ResultField{{Key: "drain", OK: true, Detail: "active streams reached zero"}})
			return nil
		case time.Now().After(deadline):
			return fmt.Errorf("drain deadline reached with %d active streams", resp.GetActiveStreams())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.poll):
		}
	}
}

func printSkippedStep(w io.Writer, step, reason string) {
	ux.Result(w, []ux.ResultField{{Key: step, OK: true, Detail: "skipped: " + reason}})
}

// clusterNodeReader is the Quartermaster surface findClusterNode needs.
type clusterNodeReader interface {
	ListNodes(ctx context.Context, clusterID, nodeType, region string, pagination *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error)
	GetNode(ctx context.Context, nodeID string) (*quartermasterpb.NodeResponse, error)
}

func listClusterEdges(ctx context.Context, qm clusterNodeReader, clusterID string) ([]*quartermasterpb.InfrastructureNode, error) {
	var nodes []*quartermasterpb.InfrastructureNode
	request := &commonpb.CursorPaginationRequest{First: 200}
	for {
		resp, err := qm.ListNodes(ctx, clusterID, "edge", "", request)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, resp.GetNodes()...)
		page := resp.GetPagination()
		if !page.GetHasNextPage() || page.GetEndCursor() == "" {
			return nodes, nil
		}
		cursor := page.GetEndCursor()
		request = &commonpb.CursorPaginationRequest{First: 200, After: &cursor}
	}
}

// findClusterNode resolves a selector to an edge of clusterID. The list leaves
// out the nodes of a disabled cluster, which are read by node ID instead.
func findClusterNode(ctx context.Context, qm clusterNodeReader, clusterID, selector string) (*quartermasterpb.InfrastructureNode, error) {
	nodes, err := listClusterEdges(ctx, qm, clusterID)
	if err != nil {
		return nil, err
	}
	matched, matchErr := matchClusterNode(nodes, selector, clusterID)
	if matchErr == nil || !errors.Is(matchErr, errClusterNodeNotFound) {
		return matched, matchErr
	}
	resp, err := qm.GetNode(ctx, selector)
	if status.Code(err) == codes.NotFound {
		return nil, matchErr
	}
	if err != nil {
		return nil, fmt.Errorf("read node %q: %w", selector, err)
	}
	if node := resp.GetNode(); node.GetClusterId() == clusterID && node.GetNodeType() == "edge" {
		return node, nil
	}
	return nil, matchErr
}

// refuseTerminalNodeMode keeps an evicted or retired node in maintenance mode.
// Routing modes do not change the registry, so resuming the node would only
// look like a return to service.
func refuseTerminalNodeMode(node *quartermasterpb.InfrastructureNode, action string) error {
	if !quartermasterpb.NodeStatusIsTerminal(node.GetStatus()) {
		return nil
	}
	return fmt.Errorf("cannot %s node %s: its registry status is %s", action, nodeDisplayName(node), node.GetStatus())
}
