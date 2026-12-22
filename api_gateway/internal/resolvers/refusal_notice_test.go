package resolvers

import (
	"context"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients/clientstest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
)

// A blocked wallet or mailbox reads the notice; the mutation keeps its code.
func TestRefusedSignInMutationsShowTheNotice(t *testing.T) {
	refused := grpcutil.SanitizeError(grpcutil.SignupRefusedError())
	r := commoB3(&clientstest.FakeCommodore{
		WalletLoginFn: func(context.Context, string, string, string, *commonpb.SignupAttribution) (*commodorepb.AuthResponse, error) {
			return nil, refused
		},
		LinkWalletFn: func(context.Context, string, string, string) (*commodorepb.WalletIdentity, error) {
			return nil, refused
		},
		LinkEmailFn: func(context.Context, string, string) (*commodorepb.LinkEmailResponse, error) { return nil, refused },
	})
	ctx := context.WithValue(clientstest.AuthedCtx("t1"), ctxkeys.KeyUserID, "u1")
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeySessionID, "session-1")
	wallet := model.WalletLoginInput{Address: "0x1", Message: "m", Signature: "s"}
	login, _ := r.DoWalletLogin(ctx, wallet)
	link, _ := r.DoLinkWallet(ctx, wallet)
	email, _ := r.DoLinkEmail(ctx, model.LinkEmailInput{Email: "a@example.com", Password: "long-enough"})
	for code, result := range map[string]any{"WALLET_AUTH_FAILED": login, "LINK_WALLET_FAILED": link, "EMAIL_LINK_FAILED": email} {
		got, ok := result.(*model.ValidationError)
		if !ok || got.Code == nil || *got.Code != code || got.Message != refusal.Signup().Message {
			t.Errorf("%s = %#v, want the notice", code, result)
		}
	}
}
