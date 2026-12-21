//go:build schema_verify

package grpc

import (
	"testing"

	"github.com/google/uuid"

	"frameworks/api_control/internal/database/commodoredb"
)

// Each fact that ends a Mist admin session is read from the row that holds it,
// for the session's own user and credential only.
func TestGetMistAdminPrincipal_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	const live, ended = "live", "ended"
	type fixture struct{ tenant, user, session, token, wallet string }
	newFixture := func(t *testing.T) fixture {
		f := fixture{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), "0x" + uuid.NewString()}
		for _, insert := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO commodore.users(id,tenant_id,email,role,is_active,verified) VALUES($1,$2,$3,'owner',true,true)`, []any{f.user, f.tenant, f.user + "@mist.test"}},
			{`INSERT INTO commodore.auth_sessions(id,tenant_id,user_id,auth_method,client_id,idle_expires_at,absolute_expires_at) VALUES($1,$2,$3,'password','web',NOW()+INTERVAL '1 hour',NOW()+INTERVAL '1 day')`, []any{f.session, f.tenant, f.user}},
			{`INSERT INTO commodore.api_tokens(id,tenant_id,user_id,token_value,token_name) VALUES($1,$2,$3,$4,'automation')`, []any{f.token, f.tenant, f.user, f.token}},
			{`INSERT INTO commodore.wallet_identities(user_id,tenant_id,wallet_address,chain_type) VALUES($1,$2,$3,'ethereum')`, []any{f.user, f.tenant, f.wallet}},
		} {
			if _, err := db.ExecContext(t.Context(), insert.query, insert.args...); err != nil {
				t.Fatal(err)
			}
		}
		return f
	}
	for _, tc := range []struct {
		name, change        string
		arg                 func(fixture) string
		account, credential string
	}{
		{name: "unchanged", account: live, credential: live},
		{"deactivated user", `UPDATE commodore.users SET is_active=false WHERE id=$1::uuid`, func(f fixture) string { return f.user }, ended, live},
		{"suspended tenant", `UPDATE commodore.tenant_account_states SET suspended_at=NOW() WHERE tenant_id=$1::uuid`, func(f fixture) string { return f.tenant }, ended, live},
		{"closed tenant", `UPDATE commodore.tenant_account_states SET closed_at=NOW() WHERE tenant_id=$1::uuid`, func(f fixture) string { return f.tenant }, ended, live},
		{"blocked wallet", `INSERT INTO commodore.platform_blocklist(entry_type,value,reason,created_by) VALUES('wallet_address',$1,'test','test')`, func(f fixture) string { return f.wallet }, ended, live},
		{"revoked login session", `UPDATE commodore.auth_sessions SET revoked_at=NOW(), revoke_reason='user' WHERE id=$1::uuid`, func(f fixture) string { return f.session }, live, ended},
		{"idle login session", `UPDATE commodore.auth_sessions SET idle_expires_at=NOW()-INTERVAL '1 second' WHERE id=$1::uuid`, func(f fixture) string { return f.session }, live, ended},
		{"revoked API token", `UPDATE commodore.api_tokens SET is_active=false WHERE id=$1::uuid`, func(f fixture) string { return f.token }, live, ended},
		{"expired API token", `UPDATE commodore.api_tokens SET expires_at=NOW()-INTERVAL '1 second' WHERE id=$1::uuid`, func(f fixture) string { return f.token }, live, ended},
		{"unlinked wallet", `DELETE FROM commodore.wallet_identities WHERE wallet_address=$1`, func(f fixture) string { return f.wallet }, live, ended},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.change != "" {
				if _, err := db.ExecContext(t.Context(), tc.change, tc.arg(f)); err != nil {
					t.Fatal(err)
				}
			}
			row, err := commodoredb.New(db).GetMistAdminPrincipal(t.Context(), commodoredb.GetMistAdminPrincipalParams{
				UserID: f.user, TenantID: f.tenant, SessionID: f.session, ApiTokenID: f.token, WalletAddress: f.wallet,
			})
			if err != nil {
				t.Fatal(err)
			}
			if row.AccountActive != (tc.account == live) || row.CredentialActive != (tc.credential == live) {
				t.Fatalf("account active = %v, credential active = %v, want %s, %s", row.AccountActive, row.CredentialActive, tc.account, tc.credential)
			}
		})
	}
	t.Run("another user's credentials", func(t *testing.T) {
		f, other := newFixture(t), newFixture(t)
		row, err := commodoredb.New(db).GetMistAdminPrincipal(t.Context(), commodoredb.GetMistAdminPrincipalParams{UserID: f.user, TenantID: f.tenant, SessionID: other.session})
		if err != nil || row.CredentialActive {
			t.Fatalf("credential active = %v, %v, want ended", row.CredentialActive, err)
		}
	})
	t.Run("no credential recorded", func(t *testing.T) {
		f := newFixture(t)
		row, err := commodoredb.New(db).GetMistAdminPrincipal(t.Context(), commodoredb.GetMistAdminPrincipalParams{UserID: f.user, TenantID: f.tenant})
		if err != nil || !row.AccountActive || !row.CredentialActive || row.SessionsRevokedAt.Valid {
			t.Fatalf("principal without a credential = %+v, %v", row, err)
		}
	})
}
