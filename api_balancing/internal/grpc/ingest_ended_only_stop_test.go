package grpc

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Once Commodore released the publisher's claim, the stop names no claim and
// touches ended sessions only.
func TestStopWithoutAClaimReachesOnlyPublishersOfEndedSessions(t *testing.T) {
	server, mock, node := endedStopServer(t)
	service := context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service")
	request := &pb.TerminateStreamSessionsRequest{TenantId: endedStopTenant, StreamId: endedStopStream, StreamNames: []string{"stream"}, Reason: "requested", EndedPublishersOnly: true}
	expectRecentlyEndedPublisher(mock)
	if _, err := server.TerminateClaimedStreamSessions(service, request); err != nil {
		t.Fatal(err)
	}
	requireEndedPublisherDrained(t, mock, node)

	request.ClaimFences = map[string]string{"stream": "claim"}
	if _, err := server.TerminateClaimedStreamSessions(service, request); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a claim was accepted for a stop of ended publishers: %v", err)
	}
}
