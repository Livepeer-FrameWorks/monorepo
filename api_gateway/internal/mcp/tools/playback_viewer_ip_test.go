package tools

import (
	"context"
	"encoding/json"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

// Foghorn geo-routes on the viewer address and hands it to the content owner's
// playback-auth webhook. GraphQL takes it from the request; the MCP tool must
// not let a caller claim another address.
func TestResolvePlaybackRoutesOnTheCallersAddress(t *testing.T) {
	var routedIP string
	fake := &clientstest.FakeCommodore{
		ResolveViewerEndpointFn: func(_ context.Context, _, viewerIP, _ string) (*sharedpb.ViewerEndpointResponse, error) {
			routedIP = viewerIP
			return &sharedpb.ViewerEndpointResponse{Primary: &sharedpb.ViewerEndpoint{NodeId: "node", Url: "https://edge.example/pb-1", Protocol: "hls"}}, nil
		},
	}
	var args ResolvePlaybackInput
	if err := json.Unmarshal([]byte(`{"content_id":"pb-1","viewer_ip":"203.0.113.9"}`), &args); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), ctxkeys.KeyPlaybackContentID, "pb-1")
	ctx = context.WithValue(ctx, ctxkeys.KeyClientIP, "198.51.100.7")
	if _, _, err := handleResolvePlayback(ctx, args, svc(fake), clientstest.DiscardLogger()); err != nil {
		t.Fatal(err)
	}
	if routedIP != "198.51.100.7" {
		t.Fatalf("playback routed for viewer %q, want the caller's address 198.51.100.7", routedIP)
	}
}
