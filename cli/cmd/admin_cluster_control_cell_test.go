package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeControlCellClient struct {
	reassign      *quartermasterpb.ReassignClusterControlCellRequest
	statusCluster string
	resp          *quartermasterpb.ClusterControlCellReassignment
	// calls records "hold", "release", "check" and "reassign" in order.
	calls                            []string
	holdErr, releaseErr, reassignErr error
}

func (f *fakeControlCellClient) ReassignClusterControlCell(_ context.Context, req *quartermasterpb.ReassignClusterControlCellRequest) (*quartermasterpb.ClusterControlCellReassignment, error) {
	f.calls = append(f.calls, "reassign")
	if f.reassignErr != nil {
		return nil, f.reassignErr
	}
	f.reassign = req
	return f.resp, nil
}

func (f *fakeControlCellClient) HoldClusterEdgeUpdates(_ context.Context, req *quartermasterpb.HoldClusterEdgeUpdatesRequest) (*quartermasterpb.HoldClusterEdgeUpdatesResponse, error) {
	if req.GetHold() {
		f.calls = append(f.calls, "hold")
		return &quartermasterpb.HoldClusterEdgeUpdatesResponse{HoldUntil: timestamppb.Now()}, f.holdErr
	}
	f.calls = append(f.calls, "release")
	return &quartermasterpb.HoldClusterEdgeUpdatesResponse{}, f.releaseErr
}

// checked is the current cell's answer, recorded in the client's call order.
func (f *fakeControlCellClient) checked(open []string, err error) openEdgeUpdatesFunc {
	return func(context.Context, string) ([]string, error) {
		f.calls = append(f.calls, "check")
		return open, err
	}
}

func (f *fakeControlCellClient) GetClusterControlCellReassignment(_ context.Context, clusterID string) (*quartermasterpb.ClusterControlCellReassignment, error) {
	f.statusCluster = clusterID
	return f.resp, nil
}

func TestRunClusterReassignControlCellSendsTargetAndTimeout(t *testing.T) {
	client := &fakeControlCellClient{resp: &quartermasterpb.ClusterControlCellReassignment{
		ClusterId: "private-eu", ControlCellId: "cell-us", PreviousControlCellId: "cell-eu", State: "switching",
		DeadlineAt: timestamppb.New(time.Date(2026, 9, 15, 12, 30, 0, 0, time.UTC)),
	}}
	var out bytes.Buffer
	if err := runClusterReassignControlCell(context.Background(), &out, client, "jwt", " private-eu ", " cell-us ", 45*time.Minute, false, noOpenEdgeUpdates); err != nil {
		t.Fatal(err)
	}
	if client.reassign.GetClusterId() != "private-eu" || client.reassign.GetTargetControlCellId() != "cell-us" || client.reassign.GetTimeoutSeconds() != 2700 {
		t.Fatalf("request = %+v", client.reassign)
	}
	for _, want := range []string{"moving from control cell cell-eu to cell-us", "state:         switching", "deadline:      2026-09-15T12:30:00Z"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, out.String())
		}
	}
}

// noOpenEdgeUpdates is the current cell's answer when no edge update is open.
func noOpenEdgeUpdates(context.Context, string) ([]string, error) { return nil, nil }

// A cluster whose current cell has an edge update open is not moved: the new
// cell would start its own update beside it. A cell without the done proof
// cannot answer, and the move goes ahead with a warning.
func TestControlCellMoveRefusedWithOpenUpdate(t *testing.T) {
	client := &fakeControlCellClient{resp: &quartermasterpb.ClusterControlCellReassignment{ClusterId: "private-eu", ControlCellId: "cell-us"}}
	open := func(context.Context, string) ([]string, error) { return []string{"edge-2 warming"}, nil }
	err := runClusterReassignControlCell(context.Background(), &bytes.Buffer{}, client, "jwt", "private-eu", "cell-us", 45*time.Minute, false, open)
	if err == nil || !strings.Contains(err.Error(), "edge-2 warming") {
		t.Fatalf("err = %v, want a refusal that names the open update", err)
	}
	if client.reassign != nil {
		t.Fatal("a cluster with an open edge update reached Quartermaster")
	}

	older := func(context.Context, string) ([]string, error) {
		return nil, status.Error(codes.Unimplemented, "unknown method")
	}
	var out bytes.Buffer
	if err := runClusterReassignControlCell(context.Background(), &out, client, "jwt", "private-eu", "cell-us", 45*time.Minute, false, older); err != nil {
		t.Fatal(err)
	}
	if client.reassign == nil || !strings.Contains(out.String(), "cannot say") {
		t.Fatalf("an older cell: reassigned %t, output:\n%s", client.reassign != nil, out.String())
	}

	client.reassign = nil
	unreadable := func(context.Context, string) ([]string, error) { return nil, errors.New("connection refused") }
	if err := runClusterReassignControlCell(context.Background(), &bytes.Buffer{}, client, "jwt", "private-eu", "cell-us", 45*time.Minute, false, unreadable); err == nil || client.reassign != nil {
		t.Fatalf("err = %v, reassigned %t; want a refusal when the current cell cannot be read", err, client.reassign != nil)
	}
}

// The move holds the cluster's edge updates before it checks the current cell,
// so no update can start between the check and the move. Every way out leaves
// the cluster moved, or its hold lifted.
func TestControlCellMoveHoldsUpdatesBeforeTheCheck(t *testing.T) {
	resp := &quartermasterpb.ClusterControlCellReassignment{ClusterId: "private-eu", ControlCellId: "cell-us"}
	for name, tc := range map[string]struct {
		client    *fakeControlCellClient
		open      []string
		checkErr  error
		wantCalls string
		wantErr   string
	}{
		"moved":                  {&fakeControlCellClient{resp: resp}, nil, nil, "hold check reassign", ""},
		"an open update":         {&fakeControlCellClient{resp: resp}, []string{"edge-2 warming"}, nil, "hold check release", "edge-2 warming"},
		"the cell cannot answer": {&fakeControlCellClient{resp: resp}, nil, errors.New("connection refused"), "hold check release", "connection refused"},
		"the move fails":         {&fakeControlCellClient{resp: resp, reassignErr: errors.New("changed concurrently")}, nil, nil, "hold check reassign release", "changed concurrently"},
		"the hold fails":         {&fakeControlCellClient{resp: resp, holdErr: errors.New("database error")}, nil, nil, "hold", "database error"},
		"the lift fails too":     {&fakeControlCellClient{resp: resp, releaseErr: errors.New("timeout")}, []string{"edge-2 warming"}, nil, "hold check release", "ends by itself"},
		"an older Quartermaster": {&fakeControlCellClient{resp: resp, holdErr: status.Error(codes.Unimplemented, "unknown method")}, nil, nil, "hold check reassign", ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := runClusterReassignControlCell(context.Background(), &bytes.Buffer{}, tc.client, "jwt", "private-eu", "cell-us", 45*time.Minute, false, tc.client.checked(tc.open, tc.checkErr))
			if got := strings.Join(tc.client.calls, " "); got != tc.wantCalls {
				t.Errorf("calls = %q, want %q", got, tc.wantCalls)
			}
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestRunClusterReassignControlCellRejectsShortTimeout(t *testing.T) {
	client := &fakeControlCellClient{}
	err := runClusterReassignControlCell(context.Background(), &bytes.Buffer{}, client, "jwt", "private-eu", "cell-us", 30*time.Second, false, noOpenEdgeUpdates)
	if err == nil || !strings.Contains(err.Error(), "--timeout") {
		t.Fatalf("err = %v, want a --timeout error", err)
	}
	if client.reassign != nil {
		t.Fatal("short timeout reached Quartermaster")
	}
}

func TestRunClusterControlCellStatusPrintsFailureAndPendingEdges(t *testing.T) {
	client := &fakeControlCellClient{resp: &quartermasterpb.ClusterControlCellReassignment{
		ClusterId: "private-eu", ControlCellId: "cell-us", PreviousControlCellId: "cell-eu", State: "failed",
		Error: "1 edge node(s) still observed by another control cell at the deadline: edge-2", PendingNodeIds: []string{"edge-2"},
	}}
	var out bytes.Buffer
	if err := runClusterControlCellStatus(context.Background(), &out, client, "jwt", "private-eu", false); err != nil {
		t.Fatal(err)
	}
	if client.statusCluster != "private-eu" {
		t.Fatalf("status requested for %q", client.statusCluster)
	}
	for _, want := range []string{"state:         failed", "previous cell: cell-eu", "pending edges: edge-2", "at the deadline: edge-2"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestRunClusterControlCellStatusShowsIdleCluster(t *testing.T) {
	client := &fakeControlCellClient{resp: &quartermasterpb.ClusterControlCellReassignment{ClusterId: "private-eu", ControlCellId: "cell-eu"}}
	var out bytes.Buffer
	if err := runClusterControlCellStatus(context.Background(), &out, client, "jwt", "private-eu", false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "state:         idle") || strings.Contains(out.String(), "deadline") {
		t.Fatalf("idle output:\n%s", out.String())
	}
}
