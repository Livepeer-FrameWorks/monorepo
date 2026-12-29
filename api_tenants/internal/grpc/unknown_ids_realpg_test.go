//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A caller learns the same about an ID that PostgreSQL cannot read as about one that names nothing.
func TestQuartermasterMalformedIDsAnswerLikeUnknownOnes_RealPG(t *testing.T) {
	db := new(methodaccess.RejectedValues).Open(t, "quartermaster")
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	owner := uuid.NewString()
	for _, call := range []struct {
		name string
		want codes.Code
		do   func(ctx context.Context, id string) error
	}{
		{"ApproveClusterSubscription subscription_id", codes.PermissionDenied, func(ctx context.Context, id string) error {
			_, err := server.ApproveClusterSubscription(ctx, &quartermasterpb.ApproveClusterSubscriptionRequest{SubscriptionId: id, OwnerTenantId: owner})
			return err
		}},
		{"RejectClusterSubscription subscription_id", codes.PermissionDenied, func(ctx context.Context, id string) error {
			_, err := server.RejectClusterSubscription(ctx, &quartermasterpb.RejectClusterSubscriptionRequest{SubscriptionId: id, OwnerTenantId: owner})
			return err
		}},
		{"RevokeClusterInvite invite_id", codes.PermissionDenied, func(ctx context.Context, id string) error {
			_, err := server.RevokeClusterInvite(ctx, &quartermasterpb.RevokeClusterInviteRequest{InviteId: id, OwnerTenantId: owner})
			return err
		}},
		{"RevokeBootstrapToken token_id", codes.NotFound, func(ctx context.Context, id string) error {
			_, err := server.RevokeBootstrapToken(ctx, &quartermasterpb.RevokeBootstrapTokenRequest{TokenId: id})
			return err
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service")
			unknown := status.Convert(call.do(ctx, uuid.NewString()))
			if unknown.Code() != call.want {
				t.Fatalf("unknown ID answered %s %q, want %s", unknown.Code(), unknown.Message(), call.want)
			}
			for _, id := range []string{"bogus", "urn:uuid:" + uuid.NewString()} {
				if got := status.Convert(call.do(ctx, id)); got.Code() != unknown.Code() || got.Message() != unknown.Message() {
					t.Errorf("%q answered %s %q, an unknown ID %s %q", id, got.Code(), got.Message(), unknown.Code(), unknown.Message())
				}
			}
		})
	}
}
