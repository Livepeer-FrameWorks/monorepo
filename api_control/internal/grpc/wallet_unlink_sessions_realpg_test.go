//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestUnlinkWalletEndsOtherSessions_RealPG(t *testing.T) {
	testUnlinkWalletEndsOtherSessions(t, startCommodoreRealPG(t))
}

// Unlinking a wallet is how an account holder cuts off a compromised wallet
// key. A session the key already opened must end with it; otherwise the key's
// holder keeps a refreshable session after the wallet is gone.
func testUnlinkWalletEndsOtherSessions(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	userID, tenantID := uuid.NewString(), uuid.NewString()
	hash, err := auth.HashPassword("account-password", 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO commodore.users(id,tenant_id,email,password_hash,is_active,verified)
VALUES($1,$2,$3,$4,true,true)`, userID, tenantID, userID+"@example.test", hash); err != nil {
		t.Fatal(err)
	}
	var walletID string
	if err = db.QueryRowContext(ctx, `INSERT INTO commodore.wallet_identities(user_id,tenant_id,wallet_address,chain_type)
VALUES($1,$2,$3,'ethereum') RETURNING id`, userID, tenantID, "0x1111111111111111111111111111111111111111").Scan(&walletID); err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{db: db, logger: logrus.New(), tokenHasher: testTokenHasher(t), runtimeSettings: refreshTokenTestSettings}
	const walletAddress = "0x1111111111111111111111111111111111111111"
	issue := func(method string) *commodorepb.AuthResponse {
		t.Helper()
		var result *commodorepb.AuthResponse
		err = s.withEventTx(ctx, func(tx *sql.Tx) error {
			var issueErr error
			result, issueErr = s.issueUserSessionTx(ctx, tx, userID, tenantID,
				SessionContext{AuthMethod: method, ClientID: "web", DeviceLabel: "Browser", passwordHash: hash, walletAddress: walletAddress})
			return issueErr
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	owner, walletHolder := issue("password"), issue("wallet")
	claims, err := auth.ValidateInteractiveJWT(owner.Token, s.settings().JWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	caller := context.WithValue(ctxAs(userID, tenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	caller = context.WithValue(caller, ctxkeys.KeySessionID, claims.SessionID)

	if _, err = s.UnlinkWallet(caller, &commodorepb.UnlinkWalletRequest{WalletId: walletID}); err != nil {
		t.Fatalf("unlink wallet: %v", err)
	}
	for _, entry := range []struct {
		name  string
		token string
		valid bool
	}{{"unlinking session", owner.Token, true}, {"session opened by the unlinked wallet", walletHolder.Token, false}} {
		response, validateErr := s.ValidateSession(ctx, &commodorepb.ValidateSessionRequest{Token: entry.token})
		if validateErr != nil || response.GetValid() != entry.valid {
			t.Fatalf("%s: valid=%v err=%v, want valid=%v", entry.name, response.GetValid(), validateErr, entry.valid)
		}
	}
	if _, err = s.RefreshToken(ctx, &commodorepb.RefreshTokenRequest{RefreshToken: walletHolder.RefreshToken}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("session opened by the unlinked wallet refreshed: %v", err)
	}
	if _, err = s.RefreshToken(ctx, &commodorepb.RefreshTokenRequest{RefreshToken: owner.RefreshToken}); err != nil {
		t.Fatalf("unlinking session could not refresh: %v", err)
	}
}
