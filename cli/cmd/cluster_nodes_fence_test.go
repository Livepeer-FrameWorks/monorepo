package cmd

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fwcfg "frameworks/cli/internal/config"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNodeFence(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "foghorn down")
	busy := &foghorncontrolpb.GetNodeHealthResponse{IsHealthy: true, ActiveStreams: 2, LastHeartbeat: "2026-01-01T00:00:00Z"}
	idle := &foghorncontrolpb.GetNodeHealthResponse{IsHealthy: true, LastHeartbeat: "2026-01-01T00:00:00Z"}
	gone := &foghorncontrolpb.GetNodeHealthResponse{ActiveStreams: 2}

	for name, tc := range map[string]struct {
		action, current string
		modeErr         error
		health          []*foghorncontrolpb.GetNodeHealthResponse
		statusErr       error
		want            []string
		wantErr         string
		wantOutput      string
	}{
		"evict a connected node":    {action: "evict", want: []string{"registry evicted", "mode maintenance"}},
		"evict a disconnected node": {action: "evict", modeErr: errNodeNotConnected, want: []string{"registry evicted", "mode maintenance"}, wantOutput: "skipped: the node is not connected"},
		"evict without Foghorn":     {action: "evict", modeErr: unavailable, want: []string{"registry evicted", "mode maintenance"}, wantErr: "registry status is evicted"},
		"evict without registry":    {action: "evict", statusErr: unavailable, want: []string{"registry evicted"}, wantErr: "foghorn down"},
		"evict a retired node":      {action: "evict", current: "retired", want: []string{"registry evicted", "mode maintenance"}},

		"remove a connected node":           {action: "remove", health: []*foghorncontrolpb.GetNodeHealthResponse{busy, idle}, want: []string{"mode draining", "registry retired", "mode maintenance"}},
		"remove an unknown node":            {action: "remove", modeErr: errNodeNotConnected, want: []string{"mode draining", "registry retired", "mode maintenance"}, wantOutput: "skipped: the node is not connected"},
		"remove a disconnected node":        {action: "remove", health: []*foghorncontrolpb.GetNodeHealthResponse{gone}, want: []string{"mode draining", "registry retired", "mode maintenance"}, wantOutput: "skipped: the node is not connected"},
		"remove a node lost while draining": {action: "remove", health: []*foghorncontrolpb.GetNodeHealthResponse{busy, gone}, want: []string{"mode draining", "registry retired", "mode maintenance"}, wantOutput: "skipped: the node is not connected"},
		"remove without Foghorn":            {action: "remove", modeErr: unavailable, want: []string{"mode draining"}, wantErr: "foghorn down"},
		"remove a busy node":                {action: "remove", health: []*foghorncontrolpb.GetNodeHealthResponse{busy}, want: []string{"mode draining"}, wantErr: "2 active streams"},
		"remove again":                      {action: "remove", current: "retired", want: []string{"registry retired", "mode maintenance"}, wantOutput: "skipped: the node is already retired"},
		"remove an evicted node":            {action: "remove", current: "evicted", want: []string{"registry evicted", "mode maintenance"}, wantOutput: "skipped: the node is already evicted"},
	} {
		t.Run(name, func(t *testing.T) {
			var steps []string
			reads := 0
			fence := nodeFence{
				action: tc.action, currentStatus: tc.current, wait: 50 * time.Millisecond, poll: time.Millisecond,
				setMode: func(mode string) error {
					steps = append(steps, "mode "+mode)
					return tc.modeErr
				},
				health: func() (*foghorncontrolpb.GetNodeHealthResponse, error) {
					if len(tc.health) == 0 {
						return idle, nil
					}
					resp := tc.health[min(reads, len(tc.health)-1)]
					reads++
					return resp, nil
				},
				setStatus: func(next string) error {
					steps = append(steps, "registry "+next)
					return tc.statusErr
				},
			}
			var out bytes.Buffer
			err := fence.run(context.Background(), &out)
			if !slices.Equal(steps, tc.want) {
				t.Errorf("steps = %q, want %q", steps, tc.want)
			}
			if (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("error = %v, want %q", err, tc.wantErr)
			}
			if !strings.Contains(out.String(), tc.wantOutput) {
				t.Errorf("output = %q, want %q", out.String(), tc.wantOutput)
			}
		})
	}
}

func TestNodeFenceStopsWaitingWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fence := nodeFence{
		action: "remove", wait: time.Hour, poll: time.Hour,
		setMode: func(string) error { return nil },
		health: func() (*foghorncontrolpb.GetNodeHealthResponse, error) {
			return &foghorncontrolpb.GetNodeHealthResponse{IsHealthy: true, ActiveStreams: 1}, nil
		},
		setStatus: func(string) error { t.Error("registry changed after cancellation"); return nil },
	}
	if err := fence.run(ctx, &bytes.Buffer{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

type fakeClusterNodeReader struct {
	pages  [][]*quartermasterpb.InfrastructureNode
	byID   map[string]*quartermasterpb.InfrastructureNode
	getErr error
}

func (f fakeClusterNodeReader) ListNodes(_ context.Context, _, _, _ string, page *commonpb.CursorPaginationRequest) (*quartermasterpb.ListNodesResponse, error) {
	index := 0
	if page.GetAfter() != "" {
		index, _ = strconv.Atoi(page.GetAfter())
	}
	if index >= len(f.pages) {
		return &quartermasterpb.ListNodesResponse{}, nil
	}
	next := strconv.Itoa(index + 1)
	return &quartermasterpb.ListNodesResponse{
		Nodes:      f.pages[index],
		Pagination: &commonpb.CursorPaginationResponse{HasNextPage: index+1 < len(f.pages), EndCursor: &next},
	}, nil
}

func (f fakeClusterNodeReader) GetNode(_ context.Context, nodeID string) (*quartermasterpb.NodeResponse, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	node := f.byID[nodeID]
	if node == nil {
		return nil, status.Error(codes.NotFound, "node not found")
	}
	return &quartermasterpb.NodeResponse{Node: node}, nil
}

// The node list has pages and leaves out the nodes of a disabled cluster.
func TestFindClusterNode(t *testing.T) {
	edge := func(id, cluster, nodeType string) *quartermasterpb.InfrastructureNode {
		return &quartermasterpb.InfrastructureNode{NodeId: id, NodeName: "name-" + id, ClusterId: cluster, NodeType: nodeType}
	}
	qm := fakeClusterNodeReader{
		pages: [][]*quartermasterpb.InfrastructureNode{{edge("edge-1", "c-1", "edge")}, {edge("edge-2", "c-1", "edge")}},
		byID: map[string]*quartermasterpb.InfrastructureNode{
			"edge-disabled": edge("edge-disabled", "c-1", "edge"),
			"edge-other":    edge("edge-other", "c-2", "edge"),
			"core-1":        edge("core-1", "c-1", "core"),
		},
	}
	for selector, wantErr := range map[string]string{
		"name-edge-2":   "",
		"edge-disabled": "",
		"edge-other":    "not found in cluster c-1",
		"core-1":        "not found in cluster c-1",
		"ghost":         "not found in cluster c-1",
	} {
		node, err := findClusterNode(context.Background(), qm, "c-1", selector)
		if wantErr == "" {
			if err != nil || !strings.HasSuffix(selector, node.GetNodeId()) {
				t.Errorf("%s: node = %v, error = %v", selector, node, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: error = %v, want %q", selector, err, wantErr)
		}
	}
	qm.getErr = status.Error(codes.Unavailable, "registry down")
	if _, err := findClusterNode(context.Background(), qm, "c-1", "edge-disabled"); status.Code(err) != codes.Unavailable {
		t.Errorf("failed lookup: error = %v, want Unavailable", err)
	}
}

func TestTerminalNodeKeepsItsMode(t *testing.T) {
	for nodeStatus, refused := range map[string]bool{"active": false, "maintenance": false, "retired": true, "evicted": true} {
		err := refuseTerminalNodeMode(&quartermasterpb.InfrastructureNode{NodeId: "edge-1", Status: nodeStatus}, "resume")
		if (err != nil) != refused {
			t.Errorf("resume a node with status %s: %v", nodeStatus, err)
		}
	}
}

func TestDisconnectedNodeIsNotAFoghornFailure(t *testing.T) {
	for name, fake := range map[string]*fakeNodeModeClient{
		"error":  {err: status.Error(codes.NotFound, "node not found")},
		"status": {resp: &foghorncontrolpb.SetNodeModeResponse{Status: foghorncontrolpb.SetNodeModeStatus_SET_NODE_MODE_STATUS_NOT_FOUND}},
	} {
		var out bytes.Buffer
		if err := runSetNodeMode(context.Background(), &out, fake, fwcfg.Context{}, "n-1", "maintenance"); !errors.Is(err, errNodeNotConnected) || out.Len() != 0 {
			t.Errorf("%s: error = %v, output %q; want errNodeNotConnected and no output", name, err, out.String())
		}
	}
}
