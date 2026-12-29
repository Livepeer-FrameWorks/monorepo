//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	"github.com/google/uuid"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A caller learns the same about an ID that PostgreSQL cannot read as about one that names nothing.
func TestCommodoreMalformedIDsAnswerLikeUnknownOnes_RealPG(t *testing.T) {
	db := new(methodaccess.RejectedValues).Open(t, "commodore")
	server := NewCommodoreServer(CommodoreServerConfig{
		DB: db, Logger: logging.NewLogger(),
		FieldEncryptionKey: []byte("0123456789abcdef0123456789abcdef"), FieldEncryptionKeyID: "test",
	})
	name := "renamed"
	for call, do := range map[string]func(ctx context.Context, id string) (proto.Message, error){
		"GetStream": func(ctx context.Context, id string) (proto.Message, error) {
			return server.GetStream(ctx, &commodorepb.GetStreamRequest{StreamId: id})
		},
		"GetStreamsBatch": func(ctx context.Context, id string) (proto.Message, error) {
			return server.GetStreamsBatch(ctx, &commodorepb.GetStreamsBatchRequest{StreamIds: []string{id}})
		},
		"UpdateStream": func(ctx context.Context, id string) (proto.Message, error) {
			return server.UpdateStream(ctx, &commodorepb.UpdateStreamRequest{StreamId: id, Name: &name})
		},
		"DeleteStream": func(ctx context.Context, id string) (proto.Message, error) {
			return server.DeleteStream(ctx, &commodorepb.DeleteStreamRequest{StreamId: id})
		},
		"CreateStreamKey": func(ctx context.Context, id string) (proto.Message, error) {
			return server.CreateStreamKey(ctx, &commodorepb.CreateStreamKeyRequest{StreamId: id, KeyName: "key"})
		},
		"ListStreamKeys": func(ctx context.Context, id string) (proto.Message, error) {
			return server.ListStreamKeys(ctx, &commodorepb.ListStreamKeysRequest{StreamId: id})
		},
		"DeactivateStreamKey": func(ctx context.Context, id string) (proto.Message, error) {
			return server.DeactivateStreamKey(ctx, &commodorepb.DeactivateStreamKeyRequest{StreamId: id, KeyId: "key"})
		},
		"RefreshStreamKey": func(ctx context.Context, id string) (proto.Message, error) {
			return server.RefreshStreamKey(ctx, &commodorepb.RefreshStreamKeyRequest{StreamId: id})
		},
		"ListPushTargets": func(ctx context.Context, id string) (proto.Message, error) {
			return server.ListPushTargets(ctx, &commodorepb.ListPushTargetsRequest{StreamId: id})
		},
		"UpdatePushTarget": func(ctx context.Context, id string) (proto.Message, error) {
			return server.UpdatePushTarget(ctx, &commodorepb.UpdatePushTargetRequest{Id: id, Name: &name})
		},
		"DeletePushTarget": func(ctx context.Context, id string) (proto.Message, error) {
			return server.DeletePushTarget(ctx, &commodorepb.DeletePushTargetRequest{Id: id})
		},
		"RevokeAPIToken": func(ctx context.Context, id string) (proto.Message, error) {
			return server.RevokeAPIToken(ctx, &commodorepb.RevokeAPITokenRequest{TokenId: id})
		},
		"GetSigningKey": func(ctx context.Context, id string) (proto.Message, error) {
			return server.GetSigningKey(ctx, &commodorepb.GetSigningKeyRequest{Id: id})
		},
		"RevokeSigningKey": func(ctx context.Context, id string) (proto.Message, error) {
			return server.RevokeSigningKey(ctx, &commodorepb.RevokeSigningKeyRequest{Id: id})
		},
		"ListPullSourceEvents": func(ctx context.Context, id string) (proto.Message, error) {
			return server.ListPullSourceEvents(ctx, &commodorepb.ListPullSourceEventsRequest{StreamId: id})
		},
		"SetPlaybackPolicy": func(ctx context.Context, id string) (proto.Message, error) {
			return server.SetPlaybackPolicy(ctx, &commodorepb.SetPlaybackPolicyRequest{StreamId: id, Type: "public"})
		},
	} {
		t.Run(call, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), ctxkeys.KeyTenantID, uuid.NewString())
			ctx = context.WithValue(ctx, ctxkeys.KeyUserID, uuid.NewString())
			ctx = context.WithValue(ctx, ctxkeys.KeyRole, "owner")
			ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
			answer := func(id string) string {
				resp, err := do(ctx, id)
				if err != nil {
					return status.Convert(err).String()
				}
				return "OK " + encoded(resp)
			}
			unknown := answer(uuid.NewString())
			t.Logf("unknown ID: %s", unknown)
			for _, id := range []string{"bogus", "urn:uuid:" + uuid.NewString()} {
				if got := answer(id); got != unknown {
					t.Errorf("%q answered %s, an unknown ID %s", id, got, unknown)
				}
			}
		})
	}
}

func encoded(message proto.Message) string {
	wire, _ := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	return string(wire)
}
