package grpc

import (
	"context"
	"os"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/playbackdiag"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// playbackPeerTimeout bounds the read of one peer replica.
const playbackPeerTimeout = 5 * time.Second

// Replaced in tests.
var (
	playbackRecorder  = playbackdiag.Default
	playbackPeers     = control.PlaybackPeers
	readPeerPlayback  = control.ReadPeerPlayback
	playbackReplicaID = func() string {
		if id := control.GetInstanceID(); id != "" {
			return id
		}
		host, _ := os.Hostname() //nolint:errcheck // an empty name only makes the replica unnamed in the diagnosis
		return host
	}
)

// DiagnosePlayback returns the viewer refusals, denials and use-grant
// answers this replica counted, and, unless local_only is set, those of every
// other replica that holds a node connection of this cell. A replica that
// cannot be read is named; the others' counts are still returned.
func (s *FoghornGRPCServer) DiagnosePlayback(ctx context.Context, req *foghornpb.DiagnosePlaybackRequest) (*foghornpb.DiagnosePlaybackResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
			return nil, err
		}
	}
	var since time.Time
	if req.GetSince() != nil {
		since = req.GetSince().AsTime()
	}
	replica := playbackReplicaID()
	resp := &foghornpb.DiagnosePlaybackResponse{
		Replicas:         []string{replica},
		RetentionSeconds: int64(playbackRecorder.Retention() / time.Second),
		Dropped:          playbackRecorder.Dropped(),
	}
	for _, row := range playbackRecorder.Read(req.GetStreamNames(), since) {
		resp.Counts = append(resp.Counts, &foghornpb.PlaybackOutcomeCount{
			Replica: replica, Stream: row.Stream, NodeId: row.Node, Kind: row.Kind, Reason: row.Reason, Kid: row.Kid,
			Count: row.Count, Last: timestamppb.New(row.Last),
		})
	}
	if !req.GetLocalOnly() {
		addPeerPlayback(ctx, req, resp)
	}
	return resp, nil
}

// addPeerPlayback adds the other replicas' counts to resp; a replica, or the
// list of replicas, that cannot be read is named in replica_errors.
func addPeerPlayback(ctx context.Context, req *foghornpb.DiagnosePlaybackRequest, resp *foghornpb.DiagnosePlaybackResponse) {
	peers, err := playbackPeers(ctx)
	if err != nil {
		resp.ReplicaErrors = append(resp.ReplicaErrors, &foghornpb.PlaybackReplicaError{Replica: "peers", Error: err.Error()})
		return
	}
	peerReq := &foghornpb.DiagnosePlaybackRequest{StreamNames: req.GetStreamNames(), Since: req.GetSince(), LocalOnly: true}
	for _, peer := range peers {
		peerCtx, cancel := context.WithTimeout(ctx, playbackPeerTimeout)
		answer, peerErr := readPeerPlayback(peerCtx, peer, peerReq)
		cancel()
		if peerErr != nil {
			resp.ReplicaErrors = append(resp.ReplicaErrors, &foghornpb.PlaybackReplicaError{Replica: peer.InstanceID, Error: peerErr.Error()})
			continue
		}
		resp.Replicas = append(resp.Replicas, answer.GetReplicas()...)
		resp.Counts = append(resp.Counts, answer.GetCounts()...)
		resp.Dropped += answer.GetDropped()
	}
}
