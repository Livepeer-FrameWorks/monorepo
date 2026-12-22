package tools

import (
	"context"
	"testing"

	"frameworks/api_gateway/internal/clients/clientstest"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/refusal"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRefusedLinkToolsShowTheNotice(t *testing.T) {
	refused := grpcutil.SanitizeError(grpcutil.SignupRefusedError())
	sc := clientstest.Clients(clientstest.WithCommodore(&clientstest.FakeCommodore{
		LinkWalletFn: func(context.Context, string, string, string) (*commodorepb.WalletIdentity, error) {
			return nil, refused
		},
		LinkEmailFn: func(context.Context, string, string) (*commodorepb.LinkEmailResponse, error) { return nil, refused },
	}))
	wallet, _, _ := handleLinkWallet(walletToolsCtx(), LinkWalletInput{Address: "0x1", Message: "m", Signature: "s"}, sc, clientstest.DiscardLogger())
	email, _, _ := handleLinkEmail(walletToolsCtx(), LinkEmailInput{Email: "a@example.com", Password: "long-enough"}, sc, clientstest.DiscardLogger())
	for name, result := range map[string]*mcp.CallToolResult{"link_wallet": wallet, "link_email": email} {
		details, ok := result.StructuredContent.(map[string]any)
		if !ok || !result.IsError || details["code"] != "SIGNUP_REFUSED" || details["message"] != refusal.Signup().Message {
			t.Errorf("%s = %+v, want the notice", name, result.StructuredContent)
		}
	}
}
