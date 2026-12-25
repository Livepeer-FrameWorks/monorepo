package resolvers

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const publicErrorsRequestID = "3b1f0a52-6f0e-4a53-8d1e-0c6d5e4f3a2b"

func publicErrorsResolver(qm *clientstest.FakeQuartermaster) (*Resolver, *bytes.Buffer) {
	logs := &bytes.Buffer{}
	logger := logging.NewLogger()
	logger.SetOutput(logs)
	return &Resolver{Clients: &clients.ServiceClients{Quartermaster: qm}, Logger: logger}, logs
}

func TestBootstrapEdgeAnswersUnusableTokensAlike(t *testing.T) {
	for reason, want := range map[string]string{
		"not_found":             "Bootstrap token not accepted. Create a new enrollment token.",
		"already_used":          "Bootstrap token not accepted. Create a new enrollment token.",
		"usage_exceeded":        "Bootstrap token not accepted. Create a new enrollment token.",
		"expired":               "Bootstrap token not accepted. Create a new enrollment token.",
		"cluster_owner_changed": "Bootstrap token not accepted. Create a new enrollment token.",
		"ip_mismatch":           "Bootstrap token rejected: ip_mismatch",
		"tenant_suspended":      "Bootstrap token rejected: tenant_suspended",
	} {
		t.Run(reason, func(t *testing.T) {
			r, logs := publicErrorsResolver(&clientstest.FakeQuartermaster{
				ValidateBootstrapTokenFn: func(context.Context, string) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
					return &quartermasterpb.ValidateBootstrapTokenResponse{Reason: reason}, nil
				},
			})
			result, err := r.DoBootstrapEdge(t.Context(), model.BootstrapEdgeInput{Token: "token"})
			refusal, ok := result.(*model.ValidationError)
			if err != nil || !ok || refusal.Message != want {
				t.Fatalf("answer = %#v, %v, want %q", result, err, want)
			}
			if !strings.Contains(logs.String(), reason) {
				t.Fatalf("log does not give the reason: %s", logs)
			}
		})
	}
}

func TestTypedClusterErrorsReferencePlatformFaults(t *testing.T) {
	var failure error
	r, logs := publicErrorsResolver(&clientstest.FakeQuartermaster{
		RevokeClusterInviteFn: func(context.Context, *quartermasterpb.RevokeClusterInviteRequest) error { return failure },
	})
	ctx := context.WithValue(clientstest.AuthedCtx("t1"), ctxkeys.KeyUser, &middleware.UserContext{UserID: "u1", TenantID: "t1", Role: "owner"})
	ctx = context.WithValue(ctx, ctxkeys.KeyRequestID, publicErrorsRequestID)

	failure = status.Error(codes.Unavailable, "dial tcp 10.0.0.7:9001: connection refused")
	result, err := r.DoRevokeClusterInvite(ctx, "invite")
	typed, ok := result.(*model.NotFoundError)
	if err != nil || !ok || typed.Message != "Failed to revoke invite: service temporarily unavailable (reference: "+publicErrorsRequestID+")" {
		t.Fatalf("answer = %#v, %v", result, err)
	}
	if !strings.Contains(logs.String(), publicErrorsRequestID) || !strings.Contains(logs.String(), "10.0.0.7") {
		t.Fatalf("log does not link the reference to the cause: %s", logs)
	}

	failure = status.Error(codes.NotFound, "invite not found")
	result, err = r.DoRevokeClusterInvite(ctx, "invite")
	if typed, ok = result.(*model.NotFoundError); err != nil || !ok || typed.Message != "Failed to revoke invite: invite not found" {
		t.Fatalf("answer = %#v, %v", result, err)
	}
}
