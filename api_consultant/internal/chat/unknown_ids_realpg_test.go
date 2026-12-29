//go:build schema_verify

package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_consultant/internal/skipper"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	skipperpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSkipperMalformedIDsStayOutOfPostgres_RealPG(t *testing.T) {
	rejected := &methodaccess.RejectedValues{}
	db := rejected.Open(t, "skipper")
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(
		middleware.GRPCAuthInterceptor(middleware.GRPCAuthConfig{
			ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(), ValidateSession: methodaccess.ValidateSession,
		}),
		middleware.TenantIDFormatInterceptor(), methodaccess.Recover))
	skipperpb.RegisterSkipperChatServiceServer(server, NewGRPCServer(GRPCServerConfig{
		Conversations: NewConversationStore(db), Logger: logging.NewLogger(),
	}))
	methodaccess.RunMalformedIDs(t, methodaccess.MalformedIDs{Server: server, Rejected: rejected})
}

// A caller learns the same about an ID that PostgreSQL cannot read as about one that names nothing.
func TestSkipperMalformedIDsAnswerLikeUnknownOnes_RealPG(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := new(methodaccess.RejectedValues).Open(t, "skipper")
	conversations := NewConversationStore(db)
	server := NewGRPCServer(GRPCServerConfig{Conversations: conversations, Logger: logging.NewLogger()})
	handler := &ChatHandler{Conversations: conversations, Logger: logging.NewLogger()}
	tenant, user := uuid.NewString(), uuid.NewString()

	overHTTP := func(method, body string, handle gin.HandlerFunc) func(context.Context, string) int {
		return func(ctx context.Context, id string) int {
			router := gin.New()
			router.Handle(method, "/conversations/:id", handle)
			recorder := httptest.NewRecorder()
			ctx = skipper.WithAuthType(skipper.WithUserID(skipper.WithTenantID(ctx, tenant), user), "jwt")
			router.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, method, "/conversations/"+id, strings.NewReader(body)))
			return recorder.Code
		}
	}
	for call, do := range map[string]func(ctx context.Context, id string) int{
		"GetConversation": func(ctx context.Context, id string) int {
			_, err := server.GetConversation(ctx, &skipperpb.GetSkipperConversationRequest{Id: id})
			return int(status.Code(err))
		},
		"UpdateConversationTitle": func(ctx context.Context, id string) int {
			_, err := server.UpdateConversationTitle(ctx, &skipperpb.UpdateSkipperConversationTitleRequest{Id: id, Title: "title"})
			return int(status.Code(err))
		},
		"DeleteConversation": func(ctx context.Context, id string) int {
			_, err := server.DeleteConversation(ctx, &skipperpb.DeleteSkipperConversationRequest{Id: id})
			return int(status.Code(err))
		},
		"HTTP get":    overHTTP(http.MethodGet, "", handler.HandleGetConversation),
		"HTTP update": overHTTP(http.MethodPatch, `{"title":"title"}`, handler.HandleUpdateConversation),
		"HTTP delete": overHTTP(http.MethodDelete, "", handler.HandleDeleteConversation),
	} {
		t.Run(call, func(t *testing.T) {
			want := int(codes.NotFound)
			if strings.HasPrefix(call, "HTTP") {
				want = http.StatusNotFound
			}
			ctx := context.WithValue(t.Context(), ctxkeys.KeyTenantID, tenant)
			ctx = context.WithValue(ctx, ctxkeys.KeyUserID, user)
			ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
			for _, id := range []string{uuid.NewString(), "bogus", "urn:uuid:" + uuid.NewString()} {
				if got := do(ctx, id); got != want {
					t.Errorf("%q answered %d, want %d", id, got, want)
				}
			}
		})
	}
}
