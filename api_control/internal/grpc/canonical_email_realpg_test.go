//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/sirupsen/logrus"
)

// commodore.canonical_email is the duplicate-signup key: it folds the aliases a
// provider delivers to one mailbox and leaves every other address distinct.
func TestCanonicalEmail_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	for address, want := range map[string]string{
		"First.Last+promo@gmail.com":  "firstlast@gmail.com",
		"firstlast@googlemail.com":    "firstlast@gmail.com",
		" FIRSTLAST@GMAIL.COM ":       "firstlast@gmail.com",
		"someone+news@outlook.com":    "someone@outlook.com",
		"someone+x@proton.me":         "someone@proton.me",
		"first.last+tag@example.com":  "first.last+tag@example.com",
		"First.Last@Example.com":      "first.last@example.com",
		"first.last@outlook.com":      "first.last@outlook.com",
		"someone+a+b@icloud.com":      "someone@icloud.com",
		"someone@sub.gmail.com":       "someone@sub.gmail.com",
		"someone+tag@fastmail.com.au": "someone+tag@fastmail.com.au",
	} {
		var got string
		if err := db.QueryRowContext(context.Background(), `SELECT commodore.canonical_email($1)`, address).Scan(&got); err != nil {
			t.Fatalf("canonical_email(%q): %v", address, err)
		}
		if got != want {
			t.Errorf("canonical_email(%q) = %q, want %q", address, got, want)
		}
	}
	var missing *string
	if err := db.QueryRowContext(context.Background(), `SELECT commodore.canonical_email('no-domain')`).Scan(&missing); err != nil || missing != nil {
		t.Fatalf("canonical_email without a domain = %v, %v; want NULL", missing, err)
	}
}

// Register refuses an alias of an existing user's mailbox through the
// generated canonical lookup against the real schema.
func TestRegisterRefusesMailboxAlias_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	if _, err := db.ExecContext(context.Background(), `
		INSERT INTO commodore.users (id, tenant_id, email, role)
		VALUES ('20000000-0000-4000-8000-0000000000c1'::uuid, '10000000-0000-4000-8000-0000000000c1'::uuid, 'first.last@gmail.com', 'owner')
	`); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	server := &CommodoreServer{db: db, logger: logrus.New()}
	users, usersErr := server.AdminListTenantUsers(operatorJWTCtx(), &commodorepb.AdminListTenantUsersRequest{TenantId: "10000000-0000-4000-8000-0000000000c1"})
	if usersErr != nil || len(users.GetUsers()) != 1 || users.GetUsers()[0].GetCanonicalEmail() != "firstlast@gmail.com" {
		t.Fatalf("operator signup mailbox lookup: %v, %v", users, usersErr)
	}
	resp, err := server.Register(context.Background(), &commodorepb.RegisterRequest{
		Email: "FirstLast+signup@googlemail.com", Password: "long-enough-password", HumanCheck: "human", Behavior: goodBehavior(),
		TermsVersion: currentTermsVersion,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if resp.GetSuccess() || resp.GetMessage() != "user already exists" {
		t.Fatalf("alias Register = %+v, want the existing-user answer", resp)
	}
}

// Accounts and blocklist entries stored before names were normalized are found
// by the normalized address through the generated queries.
func TestOlderSpellingsAreFound_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO commodore.users (id, tenant_id, email, role) VALUES
		('20000000-0000-4000-8000-0000000000d1'::uuid, '10000000-0000-4000-8000-0000000000d1'::uuid, $1, 'owner'),
		('20000000-0000-4000-8000-0000000000d2'::uuid, '10000000-0000-4000-8000-0000000000d2'::uuid, $2, 'owner')
	`, "user@m\u00fcnchen.example", "user@open\u3002example"); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO commodore.platform_blocklist (entry_type, value, reason, created_by) VALUES ('email_domain', $1, 'test', 'test'), ('email_domain', 'listed.example', 'test', 'test')
	`, "\uff42locked\u3002example"); err != nil {
		t.Fatalf("seed blocklist: %v", err)
	}
	server := &CommodoreServer{db: db, logger: logrus.New()}
	for _, address := range []string{"user@xn--mnchen-3ya.example", "user@open.example"} {
		resp, err := server.Register(ctx, registerRequest(address))
		if err != nil || resp.GetSuccess() || resp.GetMessage() != "user already exists" {
			t.Errorf("Register(%q) = %v, %v; want the existing-user answer", address, resp, err)
		}
	}
	for address, blocked := range map[string]bool{"a@sub.blocked.example": true, "a@listed\u3002example": true, "a@other.example": false} {
		if err := server.refuseBlockedSignupEmail(ctx, address); (err != nil) != blocked {
			t.Errorf("refuseBlockedSignupEmail(%+q) = %v, want blocked %v", address, err, blocked)
		}
	}
}
