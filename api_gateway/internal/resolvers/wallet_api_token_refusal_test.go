package resolvers

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/middleware"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

func TestWalletLinkingRefusesAPITokens(t *testing.T) {
	commodore := &clientstest.FakeCommodore{
		LinkWalletFn: func(context.Context, string, string, string) (*commodorepb.WalletIdentity, error) {
			return &commodorepb.WalletIdentity{Id: "w1"}, nil
		},
		UnlinkWalletFn: func(context.Context, string) (*commodorepb.UnlinkWalletResponse, error) {
			return &commodorepb.UnlinkWalletResponse{Success: true}, nil
		},
	}
	r := commoB3(commodore)
	ctx := context.WithValue(clientstest.AuthedCtx("t1"), ctxkeys.KeyUserID, "u1")
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "api_token")
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, []string{"security:write"})

	if result, err := r.DoLinkWallet(ctx, model.WalletLoginInput{Address: "0x1", Message: "m", Signature: "s"}); !errors.Is(err, middleware.ErrForbidden) {
		t.Fatalf("link = (%#v, %v), want a forbidden refusal", result, err)
	}
	if result, err := r.DoUnlinkWallet(ctx, "w1"); !errors.Is(err, middleware.ErrForbidden) {
		t.Fatalf("unlink = (%#v, %v), want a forbidden refusal", result, err)
	}
	if commodore.Calls != 0 {
		t.Fatalf("Commodore was called %d times", commodore.Calls)
	}
}
