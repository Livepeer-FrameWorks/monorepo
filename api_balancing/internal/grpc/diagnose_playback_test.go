package grpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/playbackdiag"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func stubPlaybackDiagnosis(t *testing.T, peers []control.PlaybackPeer, peer func(control.PlaybackPeer, *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error)) *playbackdiag.Recorder {
	t.Helper()
	recorder := playbackdiag.New(playbackdiag.Options{Retention: time.Hour, MaxSeries: 100})
	savedRecorder, savedPeers, savedRead, savedID := playbackRecorder, playbackPeers, readPeerPlayback, playbackReplicaID
	playbackRecorder = recorder
	playbackPeers = func(context.Context) ([]control.PlaybackPeer, error) { return peers, nil }
	readPeerPlayback = func(_ context.Context, p control.PlaybackPeer, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
		return peer(p, req)
	}
	playbackReplicaID = func() string { return "foghorn-a" }
	t.Cleanup(func() {
		playbackRecorder, playbackPeers, readPeerPlayback, playbackReplicaID = savedRecorder, savedPeers, savedRead, savedID
	})
	return recorder
}

// The playback diagnosis is service or operator only, answers this replica's
// counts for the asked stream, and adds every other replica's counts, naming
// the replicas it could not read.
func TestDiagnosePlaybackMergesReplicasForServiceAndOperatorOnly(t *testing.T) {
	var peerAsked []*foghornpb.DiagnosePlaybackRequest
	recorder := stubPlaybackDiagnosis(t, []control.PlaybackPeer{{InstanceID: "foghorn-b"}, {InstanceID: "foghorn-c"}},
		func(p control.PlaybackPeer, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
			peerAsked = append(peerAsked, req)
			if p.InstanceID == "foghorn-c" {
				return nil, errors.New("unreachable")
			}
			return &foghornpb.DiagnosePlaybackResponse{Replicas: []string{"foghorn-b"}, Counts: []*foghornpb.PlaybackOutcomeCount{
				{Replica: "foghorn-b", Stream: "live+abc", NodeId: "edge-2", Kind: "denial", Reason: "jwt-unknown-kid", Kid: "k9", Count: 18},
			}}, nil
		})
	recorder.Record(playbackdiag.Outcome{Stream: "pbabc", Node: "edge-1", Kind: playbackdiag.KindRefusal, Reason: "capacity", At: time.Now()})
	recorder.Record(playbackdiag.Outcome{Stream: "live+other", Node: "edge-1", Kind: playbackdiag.KindRefusal, Reason: "offline", At: time.Now()})
	srv := &FoghornGRPCServer{}
	req := &foghornpb.DiagnosePlaybackRequest{StreamNames: []string{"live+abc", "pbabc"}, Since: timestamppb.New(time.Now().Add(-time.Hour))}

	tenantCtx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, "tenant-a")
	if _, err := srv.DiagnosePlayback(tenantCtx, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant caller: %v, want PermissionDenied", err)
	}

	serviceCtx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	resp, err := srv.DiagnosePlayback(serviceCtx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetCounts()) != 2 {
		t.Fatalf("counts = %v, want this replica's refusal and foghorn-b's denials", resp.GetCounts())
	}
	for _, c := range resp.GetCounts() {
		if c.GetStream() == "live+other" {
			t.Fatalf("another stream's count leaked: %v", c)
		}
		if c.GetReplica() == "foghorn-a" && (c.GetReason() != "capacity" || c.GetNodeId() != "edge-1") {
			t.Fatalf("local count = %v", c)
		}
	}
	if got := resp.GetReplicas(); len(got) != 2 || got[0] != "foghorn-a" || got[1] != "foghorn-b" {
		t.Fatalf("replicas = %v", got)
	}
	if errs := resp.GetReplicaErrors(); len(errs) != 1 || errs[0].GetReplica() != "foghorn-c" {
		t.Fatalf("replica errors = %v", errs)
	}
	for _, asked := range peerAsked {
		if !asked.GetLocalOnly() || len(asked.GetStreamNames()) != 2 {
			t.Fatalf("peer asked %v, want local only for the same streams", asked)
		}
	}

	peerAsked = nil
	local, err := srv.DiagnosePlayback(serviceCtx, &foghornpb.DiagnosePlaybackRequest{LocalOnly: true})
	if err != nil || len(peerAsked) != 0 || len(local.GetReplicas()) != 1 {
		t.Fatalf("local-only read asked peers %v (%v, %v)", peerAsked, local, err)
	}
}
