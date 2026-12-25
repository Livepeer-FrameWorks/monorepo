package tools

import (
	"context"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/resolvers"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A refused address is answered with the text the service wrote for the caller,
// and a platform fault without its cause.
func TestAddressToolsShowTheServiceMessage(t *testing.T) {
	uri := "rtmp://ingest.example/live/key"
	for _, failure := range []struct {
		err  error
		want string
	}{
		{status.Error(codes.AlreadyExists, "this address is already in use"), "this address is already in use"},
		{status.Error(codes.FailedPrecondition, "host is not a public destination"), "host is not a public destination"},
		{status.Error(codes.Internal, "dial tcp 10.0.0.7:5432: refused"), "internal error"},
	} {
		commodore := &clientstest.FakeCommodore{
			ImportVodAssetFn: func(context.Context, *sharedpb.ImportVodAssetRequest) (*sharedpb.ImportVodAssetResponse, error) {
				return nil, failure.err
			},
			CreatePushTargetFn: func(context.Context, *commodorepb.CreatePushTargetRequest) (*commodorepb.PushTarget, error) {
				return nil, failure.err
			},
			UpdatePushTargetFn: func(context.Context, *commodorepb.UpdatePushTargetRequest) (*commodorepb.PushTarget, error) {
				return nil, failure.err
			},
			SetPlaybackPolicyFn: func(context.Context, *commodorepb.SetPlaybackPolicyRequest) (*commodorepb.SetPlaybackPolicyResponse, error) {
				return nil, failure.err
			},
		}
		services, checker, ctx := streamToolSetup(commodore, clientstest.SolventPurser())
		ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
		log := clientstest.DiscardLogger()
		resolver := &resolvers.Resolver{Clients: services, Logger: log}
		for tool, call := range map[string]func() (*mcp.CallToolResult, any, error){
			"failed to import VOD asset": func() (*mcp.CallToolResult, any, error) {
				return handleImportVodAsset(ctx, ImportVodAssetInput{URL: "https://media.example/v.mp4"}, resolver, checker, log)
			},
			"create push target": func() (*mcp.CallToolResult, any, error) {
				return handleCreatePushTarget(ctx, CreatePushTargetInput{StreamID: "s", Platform: "custom", Name: "n", TargetURI: uri}, services, checker, log)
			},
			"update push target": func() (*mcp.CallToolResult, any, error) {
				return handleUpdatePushTarget(ctx, UpdatePushTargetInput{ID: "t", TargetURI: &uri}, services, checker, log)
			},
			"set playback policy": func() (*mcp.CallToolResult, any, error) {
				return handleSetPlaybackPolicy(ctx, SetPlaybackPolicyInput{StreamID: "s", Type: "webhook", WebhookURL: "https://hooks.example/x", Confirm: "SET PLAYBACK POLICY"}, services, log)
			},
		} {
			result, _, err := call()
			if err != nil || result == nil || !result.IsError {
				t.Errorf("%s: result %v, %v; want an error answer", tool, result, err)
				continue
			}
			if got, want := extractToolText(result), tool+": "+failure.want; got != want {
				t.Errorf("answer = %q, want %q", got, want)
			}
		}
	}
}
