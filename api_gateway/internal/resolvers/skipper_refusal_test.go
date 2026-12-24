package resolvers

import (
	"context"
	"io"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients"
	gatewayerrors "frameworks/api_gateway/internal/errors"
	"frameworks/api_gateway/internal/middleware"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	skipperpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/skipper"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type scriptedSkipper struct {
	skipper.Interface
	events []*skipperpb.SkipperChatEvent
	end    error
}

type scriptedChat struct {
	grpc.ServerStreamingClient[skipperpb.SkipperChatEvent]
	events []*skipperpb.SkipperChatEvent
	end    error
}

func (s scriptedSkipper) Chat(context.Context, *skipperpb.SkipperChatRequest) (grpc.ServerStreamingClient[skipperpb.SkipperChatEvent], error) {
	return &scriptedChat{events: s.events, end: s.end}, nil
}

func (c *scriptedChat) Recv() (*skipperpb.SkipperChatEvent, error) {
	if len(c.events) == 0 {
		return nil, c.end
	}
	next := c.events[0]
	c.events = c.events[1:]
	return next, nil
}

func skipperCaller() context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyUser, &middleware.UserContext{UserID: "u1", TenantID: "tenant-a", Role: "owner"})
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, "owner")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "u1")
	return context.WithValue(ctx, ctxkeys.KeyTenantID, "tenant-a")
}

func tokenEvent(text string) *skipperpb.SkipperChatEvent {
	return &skipperpb.SkipperChatEvent{Event: &skipperpb.SkipperChatEvent_Token{Token: &skipperpb.SkipperTokenChunk{Content: text}}}
}

// The caller learns why a chat was refused. The context has no WebSocket state,
// as for a subscription sent as an ordinary HTTP request.
func TestSkipperChatReturnsARefusalToTheCaller(t *testing.T) {
	refusal := grpcutil.UsageRefusalError(grpcutil.AssistantStandingRequired, 0)
	text := status.Convert(refusal).Message()
	r := &Resolver{Clients: &clients.ServiceClients{Skipper: scriptedSkipper{end: refusal}}, Logger: logging.NewLogger()}
	events, err := r.DoSkipperChat(skipperCaller(), model.SkipperChatInput{Message: "hello"})
	if err == nil || events != nil {
		t.Fatalf("refused chat = %v, %v; want an error", events, err)
	}
	if got := gatewayerrors.ErrorPresenter(logging.NewLogger())(context.Background(), err).Message; got != text {
		t.Fatalf("caller sees %q, want %q", got, text)
	}
}

func TestSkipperChatRelaysEveryEventAndSurvivesALateFailure(t *testing.T) {
	for name, end := range map[string]error{"finished": io.EOF, "broken": status.Error(codes.Internal, "lost")} {
		t.Run(name, func(t *testing.T) {
			r := &Resolver{Clients: &clients.ServiceClients{Skipper: scriptedSkipper{events: []*skipperpb.SkipperChatEvent{tokenEvent("a"), tokenEvent("b")}, end: end}}, Logger: logging.NewLogger()}
			events, err := r.DoSkipperChat(skipperCaller(), model.SkipperChatInput{Message: "hello"})
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for range events {
				count++
			}
			if count != 2 {
				t.Fatalf("%d events relayed, want 2", count)
			}
		})
	}
}
