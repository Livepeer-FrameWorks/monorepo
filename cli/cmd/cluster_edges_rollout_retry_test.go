package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
)

type fakeEdgeRetrier struct {
	statuses []*foghorncontrolpb.NodeUpdateStatus
	sent     []*foghorncontrolpb.RetryNodeUpdateRequest
}

func (f *fakeEdgeRetrier) NodeStatuses(context.Context, string) ([]*foghorncontrolpb.NodeUpdateStatus, error) {
	return f.statuses, nil
}

func (f *fakeEdgeRetrier) RetryNodeUpdate(_ context.Context, req *foghorncontrolpb.RetryNodeUpdateRequest) (*foghorncontrolpb.RetryNodeUpdateResponse, error) {
	f.sent = append(f.sent, req)
	return &foghorncontrolpb.RetryNodeUpdateResponse{RowVersion: req.GetRowVersion() + 1}, nil
}

// A retry names the failed attempt and row version the edge reports now, so
// Foghorn reopens exactly that attempt. An edge that is not failed, one that
// has no attempt ID, and a Foghorn that reports no attempts are refused
// before anything is sent.
func TestEdgeRolloutRetryNamesTheFailedAttempt(t *testing.T) {
	failed := edgeStatus("edge-1", "failed", "mist: reload failed", nil)
	failed.Attempt = &foghorncontrolpb.NodeUpdateAttemptStatus{AttemptId: "a1", RowVersion: 4}
	src := &fakeEdgeRetrier{statuses: []*foghorncontrolpb.NodeUpdateStatus{failed}}
	var out bytes.Buffer
	if err := runEdgeRolloutRetry(context.Background(), &out, src, "media-eu", "edge-1", "checked the edge"); err != nil {
		t.Fatal(err)
	}
	if len(src.sent) != 1 || src.sent[0].GetAttemptId() != "a1" || src.sent[0].GetRowVersion() != 4 ||
		src.sent[0].GetClusterId() != "media-eu" || src.sent[0].GetNodeId() != "edge-1" || src.sent[0].GetNote() != "checked the edge" {
		t.Fatalf("sent %+v, want the retry of attempt a1 at row version 4", src.sent)
	}
	if !strings.Contains(out.String(), "edge-1: attempt a1 returned to idle") {
		t.Fatalf("output:\n%s", out.String())
	}

	open := edgeStatus("edge-2", "updating", "", nil)
	open.Attempt = &foghorncontrolpb.NodeUpdateAttemptStatus{AttemptId: "a2", RowVersion: 1}
	noID := edgeStatus("edge-3", "failed", "", nil)
	noID.Attempt = &foghorncontrolpb.NodeUpdateAttemptStatus{RowVersion: 2}
	older := edgeStatus("edge-4", "failed", "", nil)
	for node, want := range map[string]string{
		"edge-2": "not failed",
		"edge-3": "no attempt ID",
		"edge-4": "before v0.3.18",
		"edge-9": "not reported",
	} {
		src := &fakeEdgeRetrier{statuses: []*foghorncontrolpb.NodeUpdateStatus{open, noID, older}}
		err := runEdgeRolloutRetry(context.Background(), &bytes.Buffer{}, src, "media-eu", node, "")
		if err == nil || !strings.Contains(err.Error(), want) || len(src.sent) != 0 {
			t.Errorf("%s: err = %v, sent %d; want a refusal naming %q and nothing sent", node, err, len(src.sent), want)
		}
	}
}
