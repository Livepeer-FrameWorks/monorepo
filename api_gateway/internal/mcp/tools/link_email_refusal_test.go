package tools

import (
	"context"
	"strings"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLinkEmailShowsWhatTheServiceWroteForTheCaller(t *testing.T) {
	for _, tc := range []struct {
		err        error
		want, hide string
	}{
		{err: status.Error(codes.ResourceExhausted, "too many email link requests; try again tomorrow"), want: "too many email link requests; try again tomorrow"},
		{err: status.Error(codes.InvalidArgument, "enter a valid email address"), want: "enter a valid email address"},
		{err: status.Error(codes.Internal, "pq: connection refused at 10.0.0.9"), want: "Failed to link email", hide: "10.0.0.9"},
	} {
		sc := clientstest.Clients(clientstest.WithCommodore(&clientstest.FakeCommodore{
			LinkEmailFn: func(context.Context, string, string) (*commodorepb.LinkEmailResponse, error) { return nil, tc.err },
		}))
		result, _, err := handleLinkEmail(walletToolsCtx(), LinkEmailInput{Email: "a@example.com", Password: "long-enough"}, sc, clientstest.DiscardLogger())
		if err != nil || result == nil || !result.IsError || len(result.Content) != 1 {
			t.Fatalf("link_email answered (%+v, %v) to %v, want one error text", result, err, tc.err)
		}
		text, _ := result.Content[0].(*mcp.TextContent)
		if text == nil || !strings.Contains(text.Text, tc.want) || tc.hide != "" && strings.Contains(text.Text, tc.hide) {
			t.Errorf("link_email answered %+v to %v, want %q", text, tc.err, tc.want)
		}
	}
}
