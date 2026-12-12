//go:build schema_verify

package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	"github.com/lib/pq"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestAPITokenRepository_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	server := &CommodoreServer{db: db, logger: logrus.New(), tokenHasher: testTokenHasher(t)}
	ctx := context.Background()
	const (
		tenantID = "10000000-0000-4000-8000-000000000031"
		otherID  = "10000000-0000-4000-8000-000000000032"
		userID   = "20000000-0000-4000-8000-000000000031"
		memberID = "20000000-0000-4000-8000-000000000032"
	)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO commodore.users (id, tenant_id, email, role, platform_operator)
		VALUES ($1::uuid, $2::uuid, 'api-token@example.com', 'admin', true),
		       ($3::uuid, $2::uuid, 'api-token-member@example.com', 'member', false)
	`, userID, tenantID, memberID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	var defaultPermissions pq.StringArray
	if err := db.QueryRowContext(ctx, `
		INSERT INTO commodore.api_tokens (tenant_id, user_id, token_value, token_name)
		VALUES ($1::uuid, $2::uuid, 'default-scope-token-hash', 'default-scope')
		RETURNING permissions
	`, tenantID, userID).Scan(&defaultPermissions); err != nil {
		t.Fatalf("insert token with database default: %v", err)
	}
	if len(defaultPermissions) != 1 || defaultPermissions[0] != "streams:read" {
		t.Fatalf("database API-token default = %#v, want [streams:read]", defaultPermissions)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM commodore.api_tokens WHERE token_value = 'default-scope-token-hash'`); err != nil {
		t.Fatalf("remove database-default fixture: %v", err)
	}
	userCtx := context.WithValue(context.Background(), ctxkeys.KeyUserID, userID)
	userCtx = context.WithValue(userCtx, ctxkeys.KeyTenantID, tenantID)
	otherCtx := context.WithValue(context.Background(), ctxkeys.KeyUserID, userID)
	otherCtx = context.WithValue(otherCtx, ctxkeys.KeyTenantID, otherID)
	memberCtx := context.WithValue(context.Background(), ctxkeys.KeyUserID, memberID)
	memberCtx = context.WithValue(memberCtx, ctxkeys.KeyTenantID, tenantID)
	memberCtx = context.WithValue(memberCtx, ctxkeys.KeyRole, "member")
	ownerCtx := context.WithValue(userCtx, ctxkeys.KeyRole, "owner")

	first, err := server.CreateAPIToken(userCtx, &commodorepb.CreateAPITokenRequest{
		TokenName: "first", Permissions: []string{"streams:read"},
	})
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	second, err := server.CreateAPIToken(userCtx, &commodorepb.CreateAPITokenRequest{
		TokenName: "second", Permissions: []string{"streams:read", "streams:write"},
	})
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if first.GetTokenValue() == "" || second.GetTokenValue() == "" || first.GetTokenValue() == second.GetTokenValue() {
		t.Fatalf("create responses do not contain distinct one-time tokens: first=%#v second=%#v", first, second)
	}
	var storedHash string
	if err := db.QueryRowContext(ctx, `SELECT token_value FROM commodore.api_tokens WHERE id = $1::uuid`, first.GetId()).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash != hashToken(first.GetTokenValue()) || storedHash == first.GetTokenValue() {
		t.Fatalf("stored token value is not the expected hash: %q", storedHash)
	}

	base := time.Now().UTC().Add(-4 * time.Hour).Truncate(time.Microsecond)
	if _, err := db.ExecContext(ctx, `
		UPDATE commodore.api_tokens
		SET created_at = CASE id WHEN $1::uuid THEN $3::timestamp WHEN $2::uuid THEN $4::timestamp END
		WHERE id IN ($1::uuid, $2::uuid)
	`, first.GetId(), second.GetId(), base, base.Add(time.Hour)); err != nil {
		t.Fatalf("order token fixtures: %v", err)
	}

	page1, err := server.ListAPITokens(userCtx, &commodorepb.ListAPITokensRequest{
		Pagination: &commonpb.CursorPaginationRequest{First: 1},
	})
	if err != nil || len(page1.GetTokens()) != 1 || page1.GetTokens()[0].GetId() != second.GetId() || !page1.GetPagination().GetHasNextPage() {
		t.Fatalf("forward page 1=%#v err=%v", page1, err)
	}
	after := page1.GetPagination().GetEndCursor()
	page2, err := server.ListAPITokens(userCtx, &commodorepb.ListAPITokensRequest{
		Pagination: &commonpb.CursorPaginationRequest{First: 1, After: &after},
	})
	if err != nil || len(page2.GetTokens()) != 1 || page2.GetTokens()[0].GetId() != first.GetId() {
		t.Fatalf("forward-after ids=%v want=[%s] cursor=%q err=%v", apiTokenIDs(page2), first.GetId(), after, err)
	}
	back1, err := server.ListAPITokens(userCtx, &commodorepb.ListAPITokensRequest{
		Pagination: &commonpb.CursorPaginationRequest{Last: 1},
	})
	if err != nil || len(back1.GetTokens()) != 1 || back1.GetTokens()[0].GetId() != first.GetId() || !back1.GetPagination().GetHasPreviousPage() {
		t.Fatalf("backward page 1=%#v err=%v", back1, err)
	}
	before := back1.GetPagination().GetStartCursor()
	back2, err := server.ListAPITokens(userCtx, &commodorepb.ListAPITokensRequest{
		Pagination: &commonpb.CursorPaginationRequest{Last: 1, Before: &before},
	})
	if err != nil || len(back2.GetTokens()) != 1 || back2.GetTokens()[0].GetId() != second.GetId() {
		t.Fatalf("backward-before page=%#v err=%v", back2, err)
	}

	valid, err := server.ValidateAPIToken(ctx, &commodorepb.ValidateAPITokenRequest{Token: first.GetTokenValue()})
	if err != nil || !valid.GetValid() || valid.GetUserId() != userID || valid.GetTenantId() != tenantID ||
		valid.GetEmail() != "api-token@example.com" || valid.GetRole() != "admin" || !valid.GetPlatformOperator() {
		t.Fatalf("validate response=%#v err=%v", valid, err)
	}
	var touched bool
	if err := db.QueryRowContext(ctx, `SELECT last_used_at IS NOT NULL FROM commodore.api_tokens WHERE id = $1::uuid`, first.GetId()).Scan(&touched); err != nil || !touched {
		t.Fatalf("last-used touch=%v err=%v", touched, err)
	}
	// Within the one-minute window a validation leaves last_used_at alone; once
	// it has passed, the next validation writes it again.
	lastUsed := func() time.Time {
		t.Helper()
		var at time.Time
		if err := db.QueryRowContext(ctx, `SELECT last_used_at FROM commodore.api_tokens WHERE id = $1::uuid AND tenant_id = $2::uuid`, first.GetId(), tenantID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	touchedAt := lastUsed()
	if again, err := server.ValidateAPIToken(ctx, &commodorepb.ValidateAPITokenRequest{Token: first.GetTokenValue()}); err != nil || !again.GetValid() {
		t.Fatalf("revalidate response=%#v err=%v", again, err)
	}
	if got := lastUsed(); !got.Equal(touchedAt) {
		t.Fatalf("validation within the window rewrote last_used_at from %v to %v", touchedAt, got)
	}
	if _, err := db.ExecContext(ctx, `UPDATE commodore.api_tokens SET last_used_at = NOW() - INTERVAL '2 minutes' WHERE id = $1::uuid AND tenant_id = $2::uuid`, first.GetId(), tenantID); err != nil {
		t.Fatal(err)
	}
	staleAt := lastUsed()
	if _, err := server.ValidateAPIToken(ctx, &commodorepb.ValidateAPITokenRequest{Token: first.GetTokenValue()}); err != nil {
		t.Fatal(err)
	}
	if got := lastUsed(); !got.After(staleAt) {
		t.Fatalf("validation after the window left last_used_at at %v", got)
	}
	// The owner must belong to the token's tenant: a token scoped to another
	// tenant than its user's is invalid.
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.api_tokens (tenant_id, user_id, token_value, token_name) VALUES ($1::uuid, $2::uuid, $3, 'cross-tenant')`, otherID, userID, hashToken("fw_cross_tenant")); err != nil {
		t.Fatal(err)
	}
	if crossed, err := server.ValidateAPIToken(ctx, &commodorepb.ValidateAPITokenRequest{Token: "fw_cross_tenant"}); err != nil || crossed.GetValid() || crossed.GetAccountDeactivated() {
		t.Fatalf("token scoped to a tenant its owner is not in = %#v err=%v, want invalid", crossed, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM commodore.api_tokens WHERE token_value = $1 AND tenant_id = $2::uuid`, hashToken("fw_cross_tenant"), otherID); err != nil {
		t.Fatal(err)
	}

	if _, err := server.RevokeAPIToken(otherCtx, &commodorepb.RevokeAPITokenRequest{TokenId: first.GetId()}); status.Code(err) != codes.NotFound {
		t.Fatalf("cross-tenant revoke code=%v err=%v", status.Code(err), err)
	}
	if _, err := server.RevokeAPIToken(userCtx, &commodorepb.RevokeAPITokenRequest{TokenId: first.GetId()}); err != nil {
		t.Fatalf("revoke own token: %v", err)
	}
	memberToken, err := server.CreateAPIToken(memberCtx, &commodorepb.CreateAPITokenRequest{
		TokenName: "member-token", Permissions: []string{"streams:read"},
	})
	if err != nil {
		t.Fatalf("create member token: %v", err)
	}
	memberList, err := server.ListAPITokens(memberCtx, &commodorepb.ListAPITokensRequest{})
	if err != nil || len(memberList.GetTokens()) != 1 || memberList.GetTokens()[0].GetId() != memberToken.GetId() {
		t.Fatalf("member list crossed creator boundary: ids=%v err=%v", apiTokenIDs(memberList), err)
	}
	ownerList, err := server.ListAPITokens(ownerCtx, &commodorepb.ListAPITokensRequest{})
	if err != nil {
		t.Fatalf("owner list tenant tokens: %v", err)
	}
	foundMemberToken := false
	for _, token := range ownerList.GetTokens() {
		if token.GetId() == memberToken.GetId() {
			foundMemberToken = true
			break
		}
	}
	if !foundMemberToken {
		t.Fatalf("tenant owner list omitted member token: ids=%v", apiTokenIDs(ownerList))
	}
	if _, err := server.RevokeAPIToken(ownerCtx, &commodorepb.RevokeAPITokenRequest{TokenId: memberToken.GetId()}); err != nil {
		t.Fatalf("tenant owner revoke member token: %v", err)
	}
	invalid, err := server.ValidateAPIToken(ctx, &commodorepb.ValidateAPITokenRequest{Token: first.GetTokenValue()})
	if err != nil || invalid.GetValid() {
		t.Fatalf("revoked token validation=%#v err=%v", invalid, err)
	}

	// CreateAPIToken refuses a past expiry, so the fixture is a valid token
	// whose expiry then passes.
	expired, err := server.CreateAPIToken(userCtx, &commodorepb.CreateAPITokenRequest{
		TokenName: "expired", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	})
	if err != nil {
		t.Fatalf("create expired fixture: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE commodore.api_tokens SET expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1::uuid AND tenant_id = $2::uuid`, expired.GetId(), tenantID); err != nil {
		t.Fatalf("expire fixture: %v", err)
	}
	expiredResult, err := server.ValidateAPIToken(ctx, &commodorepb.ValidateAPITokenRequest{Token: expired.GetTokenValue()})
	if err != nil || expiredResult.GetValid() {
		t.Fatalf("expired token validation=%#v err=%v", expiredResult, err)
	}
}

func apiTokenIDs(response *commodorepb.ListAPITokensResponse) []string {
	if response == nil {
		return nil
	}
	ids := make([]string, 0, len(response.GetTokens()))
	for _, token := range response.GetTokens() {
		ids = append(ids, token.GetId())
	}
	return ids
}
