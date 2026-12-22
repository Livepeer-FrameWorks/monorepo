package chat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"frameworks/api_consultant/internal/skipper"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	skipperpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/skipper"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate/tenantstatetest"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type chatStream struct {
	grpc.ServerStreamingServer[skipperpb.SkipperChatEvent]
	ctx context.Context
}

func (s chatStream) Context() context.Context { return s.ctx }

// A suspended tenant's message starts no conversation and no model run, over
// gRPC and HTTP and for a session as well as a service acting for the tenant.
// A tenant whose state cannot be read is asked to retry.
func TestChatRefusesASuspendedTenant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, authType := range []string{"jwt", "service"} {
		for _, tc := range []struct {
			name     string
			tenants  *tenantstatetest.Reader
			wantCode codes.Code
			wantHTTP int
		}{
			{"suspended", (&tenantstatetest.Reader{}).Suspend("tenant-a"), codes.PermissionDenied, http.StatusForbidden},
			{"unreadable", (&tenantstatetest.Reader{}).Fail(errors.New("unreachable")), codes.Unavailable, http.StatusServiceUnavailable},
		} {
			t.Run(authType+"/"+tc.name, func(t *testing.T) {
				db, _, err := sqlmock.New()
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				ctx := context.WithValue(tenantContext("tenant-a"), ctxkeys.KeyAuthType, authType)

				server := NewGRPCServer(GRPCServerConfig{Conversations: NewConversationStore(db), Orchestrator: stubOrchestrator(), Tenants: tc.tenants.Guard()})
				err = server.Chat(&skipperpb.SkipperChatRequest{Message: "hello"}, chatStream{ctx: ctx})
				if status.Code(err) != tc.wantCode || grpcutil.IsAccountSuspended(err) != (tc.name == "suspended") {
					t.Fatalf("gRPC chat = %v, want %s", err, tc.wantCode)
				}

				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequestWithContext(skipper.WithAuthType(bridgeAuthContext(ctx), authType), http.MethodPost, "/chat", strings.NewReader(`{"message":"hello"}`))
				handler := NewChatHandler(NewConversationStore(db), stubOrchestrator(), nil, nil)
				handler.Tenants = tc.tenants.Guard()
				handler.HandleChat(c)
				if tc.name == "suspended" && !strings.Contains(recorder.Body.String(), refusal.Suspended().Message) {
					t.Fatalf("HTTP chat body = %s, want the suspension notice", recorder.Body)
				}
				if recorder.Code != tc.wantHTTP || strings.Contains(recorder.Body.String(), grpcutil.AccountSuspendedReason) != (tc.name == "suspended") {
					t.Fatalf("HTTP chat = %d %s, want %d", recorder.Code, recorder.Body, tc.wantHTTP)
				}
			})
		}
	}
}
