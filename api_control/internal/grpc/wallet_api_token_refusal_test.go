package grpc

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"

	"google.golang.org/grpc/codes"
)

// A linked wallet signs in with its user's full role, so an API token that
// could link one would obtain more than its own scopes. The refusal comes
// before the signature and the database are read.
func TestWalletIdentityChangesRefuseAPITokens(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	ctx := context.WithValue(walletUserContext(), ctxkeys.KeyAuthType, "api_token")
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, []string{"security:write", "mcp:high-risk"})

	_, err := s.LinkWallet(ctx, &commodorepb.LinkWalletRequest{WalletAddress: "0x1", Message: "m", Signature: "s"})
	wantCode(t, err, codes.PermissionDenied)
	_, err = s.UnlinkWallet(ctx, &commodorepb.UnlinkWalletRequest{WalletId: "wallet-1"})
	wantCode(t, err, codes.PermissionDenied)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
