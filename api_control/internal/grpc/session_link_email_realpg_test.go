//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	emailpkg "github.com/Livepeer-FrameWorks/monorepo/pkg/email"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLinkEmailPreservesCurrentSession_RealPG(t *testing.T) {
	testLinkEmailPreservesCurrentSession(t, startCommodoreRealPG(t))
}

func TestLinkEmailPreservesCurrentSession_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "commodore_link_email", "commodore")
	if !ok {
		t.Skip("requires the shared Yugabyte contract fixture")
	}
	testLinkEmailPreservesCurrentSession(t, db)
}

func testLinkEmailPreservesCurrentSession(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, failure := range []string{"", "domain_event_outbox", "account_email_outbox"} {
		t.Run("rollback_"+failure, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			user, tenant, foreignUser := uuid.NewString(), uuid.NewString(), uuid.NewString()
			for _, owner := range []string{user, foreignUser} {
				if _, err := db.ExecContext(ctx, `INSERT INTO commodore.users(id,tenant_id,is_active,verified,reset_token,reset_token_expires)
VALUES($1,$2,true,false,'outstanding-reset',NOW()+INTERVAL '1 hour')`, owner, tenant); err != nil {
					t.Fatal(err)
				}
				walletAddress := "0x" + strings.ReplaceAll(owner, "-", "") + "00000000"
				if _, err := db.ExecContext(ctx, `INSERT INTO commodore.wallet_identities(user_id,tenant_id,wallet_address,chain_type) VALUES($1,$2,$3,'ethereum')`, owner, tenant, walletAddress); err != nil {
					t.Fatal(err)
				}
			}
			s := &CommodoreServer{db: db, logger: logrus.New(), tokenHasher: testTokenHasher(t), accountEmailKickFn: func() {}}
			s.runtimeSettings = func() RuntimeSettings {
				settings := refreshTokenTestSettings()
				settings.Branding.WebAppURL = "https://app.example.test"
				return settings
			}
			issue := func(owner string) *commodorepb.AuthResponse {
				t.Helper()
				var response *commodorepb.AuthResponse
				err := s.withEventTx(ctx, func(tx *sql.Tx) error {
					var err error
					response, err = s.issueUserSessionTx(ctx, tx, owner, tenant, SessionContext{AuthMethod: "wallet", walletAddress: "0x" + strings.ReplaceAll(owner, "-", "") + "00000000", ClientID: "web", DeviceLabel: "Wallet browser"})
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				return response
			}
			current, other, foreign := issue(user), issue(user), issue(foreignUser)
			claims, err := auth.ValidateInteractiveJWT(current.Token, s.settings().JWTSecret)
			if err != nil {
				t.Fatal(err)
			}
			caller := context.WithValue(ctxAs(user, tenant, "owner"), ctxkeys.KeyAuthType, "jwt")
			caller = context.WithValue(caller, ctxkeys.KeySessionID, claims.SessionID)
			legacy := "link-email-legacy-" + uuid.NewString()
			if _, err = db.ExecContext(ctx, `INSERT INTO commodore.refresh_tokens(id,tenant_id,user_id,token_hash,expires_at)
VALUES($1,$2,$3,$4,NOW()+INTERVAL '1 hour')`, uuid.NewString(), tenant, user, hashToken(legacy)); err != nil {
				t.Fatal(err)
			}
			if _, err = db.ExecContext(ctx, `UPDATE commodore.refresh_tokens SET revoked=true,rotated_at=NOW(),replaced_by=
(SELECT id FROM commodore.refresh_tokens WHERE tenant_id=$1 AND user_id=$2 AND token_hash=$3)
WHERE tenant_id=$1 AND user_id=$2 AND token_hash=$4`, tenant, user, hashToken(legacy), hashToken(current.RefreshToken)); err != nil {
				t.Fatal(err)
			}
			current.RefreshToken = legacy
			if failure != "" {
				if _, err = db.ExecContext(ctx, `ALTER TABLE commodore.`+failure+` RENAME TO link_email_unavailable_outbox`); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, restoreErr := db.ExecContext(ctx, `ALTER TABLE commodore.link_email_unavailable_outbox RENAME TO `+failure); restoreErr != nil {
						t.Errorf("restore %s: %v", failure, restoreErr)
					}
				}()
			}
			email := user + "@example.test"
			confirm := func() error {
				token := ""
				s.securityEmailSendFn = func(_ context.Context, message emailpkg.Message) error {
					if message.To != email {
						t.Errorf("confirmation sent to %q, want %q", message.To, email)
					}
					_, rest, _ := strings.Cut(message.TextBody, "/verify-email#token=")
					token = strings.Fields(rest)[0]
					return nil
				}
				if deliverErr := s.deliverEmailLink(ctx, accountEmailOutboxRow{userID: user, tenantID: tenant}); deliverErr != nil {
					t.Fatal(deliverErr)
				}
				return s.withEventTx(ctx, func(tx *sql.Tx) error { return s.applyEmailLinkTx(ctx, tx, user, tenant, hashToken(token)) })
			}
			link := func(address string) error {
				_, linkErr := s.LinkEmail(caller, &commodorepb.LinkEmailRequest{Email: address, Password: "new-password"})
				return linkErr
			}
			if failure == "account_email_outbox" {
				if err = link(email); status.Code(err) != codes.Unavailable {
					t.Fatalf("acknowledged a link request without its mail: %v", err)
				}
			} else {
				for _, address := range []string{user + ".first@example.test", email} {
					if err = link(address); err != nil {
						t.Fatal(err)
					}
				}
				var pending sql.NullString
				if err = db.QueryRowContext(ctx, `SELECT email FROM commodore.users WHERE id=$1`, user).Scan(&pending); err != nil || pending.Valid {
					t.Fatalf("an unconfirmed address is on the account: %v %v", pending, err)
				}
				if err = confirm(); (err != nil) != (failure != "") {
					t.Fatalf("confirm = %v", err)
				}
			}
			for _, entry := range []struct {
				name, token string
				valid       bool
			}{
				{"current", current.Token, true}, {"other", other.Token, failure != ""}, {"foreign owner", foreign.Token, true},
			} {
				state, validationErr := s.ValidateSession(ctx, &commodorepb.ValidateSessionRequest{Token: entry.token})
				if validationErr != nil || state.GetValid() != entry.valid {
					t.Fatalf("%s access valid=%v want=%t err=%v", entry.name, state.GetValid(), entry.valid, validationErr)
				}
			}
			var savedEmail, savedHash, reset sql.NullString
			if err = db.QueryRowContext(ctx, `SELECT email,password_hash,reset_token FROM commodore.users WHERE tenant_id=$1 AND id=$2`, tenant, user).Scan(&savedEmail, &savedHash, &reset); err != nil {
				t.Fatal(err)
			}
			if failure != "" {
				if savedEmail.Valid || savedHash.Valid || !reset.Valid {
					t.Fatal("credentials committed without revocation and email obligations")
				}
				return
			}
			if savedEmail.String != email || !auth.CheckPassword("new-password", savedHash.String) || reset.Valid {
				t.Fatal("email/password/reset state did not commit together")
			}
			if _, err = s.RefreshToken(ctx, &commodorepb.RefreshTokenRequest{RefreshToken: other.RefreshToken}); status.Code(err) != codes.Unauthenticated {
				t.Fatalf("other device refreshed after LinkEmail: %v", err)
			}
			if _, err = s.RefreshToken(ctx, &commodorepb.RefreshTokenRequest{RefreshToken: current.RefreshToken}); err != nil {
				t.Fatalf("current legacy successor could not refresh: %v", err)
			}
			if err = link(user + ".third@example.test"); status.Code(err) != codes.AlreadyExists {
				t.Fatalf("second address = %v, want AlreadyExists", err)
			}
			if err = confirm(); err == nil {
				t.Fatal("a completed request was confirmed again")
			}
		})
	}
}

// One account can have a limited number of addresses mailed per day, and a
// request for an address reserves nothing: its owner can still register it.
func TestEmailLinkRequestLimits_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := t.Context()
	queries := commodoredb.New(db)
	user, tenant := uuid.NewString(), uuid.NewString()
	save := func() int64 {
		t.Helper()
		saved, err := queries.SaveEmailLinkRequest(ctx, commodoredb.SaveEmailLinkRequestParams{
			UserID: user, TenantID: tenant, SessionID: uuid.NewString(), Email: "owner@example.test", PasswordHash: "hash", DailyLimit: emailLinksPerDay,
		})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	for i := range emailLinksPerDay {
		if save() != 1 {
			t.Fatalf("request %d was refused", i+1)
		}
	}
	if save() != 0 {
		t.Fatal("a request past the daily limit was saved")
	}
	if _, err := db.ExecContext(ctx, `UPDATE commodore.email_link_requests SET window_started_at = NOW() - INTERVAL '25 hours'`); err != nil {
		t.Fatal(err)
	}
	if save() != 1 {
		t.Fatal("the limit did not end with its day")
	}
	s := &CommodoreServer{db: db, logger: logrus.New(), tokenHasher: testTokenHasher(t), accountEmailKickFn: func() {}}
	if resp, err := s.Register(ctx, registerRequest("owner@example.test")); err != nil || !resp.GetSuccess() {
		t.Fatalf("Register = %v, %v", resp, err)
	}
	var registered int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM commodore.users WHERE email = 'owner@example.test'`).Scan(&registered); err != nil || registered != 1 {
		t.Fatalf("the owner of a requested address has %d accounts, %v; want 1", registered, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE commodore.email_link_requests SET expires_at = NOW() - INTERVAL '1 second'`); err != nil {
		t.Fatal(err)
	}
	if deleted, err := queries.DeleteExpiredEmailLinkRequests(ctx); err != nil || deleted != 1 {
		t.Fatalf("expired requests removed = %d, %v", deleted, err)
	}
}

// Recovery requests for one address share a cooldown, survive a failed send and
// keep no copy of the address once settled.
func TestRecoveryRequestOutbox_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := t.Context()
	user, tenant := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.users(id,tenant_id,email,verified) VALUES($1,$2,'known@example.test',true)`, user, tenant); err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{db: db, logger: logrus.New(), accountEmailKickFn: func() {}}
	s.runtimeSettings = func() RuntimeSettings {
		var settings RuntimeSettings
		settings.Branding.WebAppURL = "https://app.example.test"
		return settings
	}
	fail := true
	var sent []string
	s.securityEmailSendFn = func(_ context.Context, message emailpkg.Message) error {
		if fail {
			return errors.New("relay down")
		}
		sent = append(sent, message.To)
		return nil
	}
	for _, address := range []string{"Known@Example.Test", "known@example.test", "unknown@example.test"} {
		if _, err := s.ForgotPassword(ctx, &commodorepb.ForgotPasswordRequest{Email: address}); err != nil {
			t.Fatal(err)
		}
	}
	drain := func() (rows, pending, addresses int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE commodore.account_email_outbox SET next_attempt_at = NOW() - INTERVAL '1 second'`); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			s.accountEmailOutboxWorker().ProcessBatch(ctx)
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'security_pending'), count(*) FILTER (WHERE payload ? 'email')
FROM commodore.account_email_outbox`).Scan(&rows, &pending, &addresses); err != nil {
			t.Fatal(err)
		}
		return rows, pending, addresses
	}
	if rows, pending, _ := drain(); rows != 2 || pending != 1 || len(sent) != 0 {
		t.Fatalf("after a failed send: rows=%d pending=%d sent=%v, want 2 rows with the known address still pending", rows, pending, sent)
	}
	fail = false
	if rows, pending, addresses := drain(); rows != 2 || pending != 0 || addresses != 0 || len(sent) != 1 || sent[0] != "known@example.test" {
		t.Fatalf("after delivery: rows=%d pending=%d addresses=%d sent=%v", rows, pending, addresses, sent)
	}
}
